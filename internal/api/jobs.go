package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	authapi "aura-mngr/internal/api/auth"
	"aura-mngr/internal/api/response"
	"aura-mngr/internal/gpu"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/job"
	"aura-mngr/pkg/placement"
	"github.com/go-chi/chi/v5"
)

type Jobs interface {
	Validate(job.CreateRequest, job.Actor) error
	Create(context.Context, job.CreateRequest, job.Actor) (repository.Job, error)
	List(context.Context) ([]repository.Job, error)
	Get(context.Context, string) (repository.Job, error)
	Stop(context.Context, string, *int64, job.Actor) error
	Delete(context.Context, string, job.Actor) error
	Logs(context.Context, string, int64, bool) (io.ReadCloser, error)
	Files(context.Context, string) ([]job.File, error)
}
type Codes interface {
	Exists(context.Context, string) error
	Upload(context.Context, io.Reader, string) (string, error)
}

func jobActor(r *http.Request) job.Actor {
	a := authapi.GetClaims(r.Context())
	return job.Actor{Username: a.Username, Admin: a.IsAdmin()}
}
func jobError(w http.ResponseWriter, op string, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, job.ErrTooLarge):
		status = http.StatusRequestEntityTooLarge
	case errors.Is(err, job.ErrInvalid), errors.Is(err, placement.ErrGPUWithoutNode):
		status = http.StatusBadRequest
	case errors.Is(err, job.ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, job.ErrNotFound), errors.Is(err, asset.ErrNotFound), errors.Is(err, placement.ErrNodeNotFound), errors.Is(err, placement.ErrGPUNotFound):
		status = http.StatusNotFound
	case errors.Is(err, job.ErrConflict), errors.Is(err, placement.ErrGPUFull), errors.Is(err, placement.ErrNodeFull), errors.Is(err, gpu.ErrNodeNotReady):
		status = http.StatusConflict
	case errors.Is(err, placement.ErrNoCapacity):
		status = http.StatusTooManyRequests
	}
	if status == http.StatusInternalServerError {
		slog.Error("job "+op+" failed", "error", err)
		response.Error(w, op+" failed", status)
		return
	}
	response.Error(w, err.Error(), status)
}

func jobJSON(j repository.Job) any {
	if j.Command == nil {
		j.Command = []string{}
	}
	if j.Assets == nil {
		j.Assets = []string{}
	}
	if j.Datasets == nil {
		j.Datasets = []string{}
	}
	if j.EnvVars == nil {
		j.EnvVars = map[string]string{}
	}
	return struct {
		repository.Job
		GPUID     string `json:"gpu_id"`
		CanDelete bool   `json:"can_delete"`
		CanResume bool   `json:"can_resume"`
	}{j, strconv.Itoa(j.GPUIndex), j.Finalized && !j.ResourcesDeleted, job.IsTerminal(j.Status) && j.ArtifactsStatus == job.ArtifactsReady}
}

func (s *Server) codeExists(w http.ResponseWriter, r *http.Request) {
	sha := chi.URLParam(r, "sha256")
	if err := s.codes.Exists(r.Context(), sha); err != nil {
		jobError(w, "code lookup", err)
		return
	}
	response.JSON(w, map[string]string{"code_sha256": sha}, http.StatusOK)
}

const maxJobSpec = 1 << 20

// multipartPart поддерживает JSON spec как текстовую часть и как файл curl -F.
func multipartPart(r *http.Request, name string, limit int64) (io.ReadCloser, error) {
	values, files := r.MultipartForm.Value[name], r.MultipartForm.File[name]
	if len(values)+len(files) > 1 {
		return nil, fmt.Errorf("%w: duplicate %s part", job.ErrInvalid, name)
	}
	if len(values) == 1 {
		if int64(len(values[0])) > limit {
			return nil, job.ErrTooLarge
		}
		return io.NopCloser(strings.NewReader(values[0])), nil
	}
	if len(files) == 1 {
		if files[0].Size > limit {
			return nil, job.ErrTooLarge
		}
		return files[0].Open()
	}
	return nil, nil
}

func decodeJobJSON(src io.Reader, target any) error {
	d := json.NewDecoder(src)
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return fmt.Errorf("%w: %v", job.ErrInvalid, err)
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: expected one JSON object", job.ErrInvalid)
	}
	return nil
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, job.MaxCodeSize+maxJobSpec+(256<<10))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			jobError(w, "create", job.ErrTooLarge)
		} else {
			jobError(w, "create", fmt.Errorf("%w: invalid multipart: %v", job.ErrInvalid, err))
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	for key := range r.MultipartForm.Value {
		if key != "spec" && key != "code" {
			jobError(w, "create", fmt.Errorf("%w: unknown multipart field %s", job.ErrInvalid, key))
			return
		}
	}
	for key := range r.MultipartForm.File {
		if key != "spec" && key != "code" {
			jobError(w, "create", fmt.Errorf("%w: unknown multipart field %s", job.ErrInvalid, key))
			return
		}
	}
	spec, err := multipartPart(r, "spec", maxJobSpec)
	if err != nil {
		jobError(w, "create", err)
		return
	}
	if spec == nil {
		jobError(w, "create", fmt.Errorf("%w: spec is required", job.ErrInvalid))
		return
	}
	defer spec.Close()
	var req job.CreateRequest
	if err := decodeJobJSON(spec, &req); err != nil {
		jobError(w, "create", err)
		return
	}
	a := jobActor(r)
	if err := s.jobs.Validate(req, a); err != nil {
		jobError(w, "create", err)
		return
	}
	code, err := multipartPart(r, "code", job.MaxCodeSize)
	if err != nil {
		jobError(w, "create", err)
		return
	}
	if code != nil {
		defer code.Close()
		req.CodeSHA256, err = s.codes.Upload(r.Context(), code, req.CodeSHA256)
		if err != nil {
			jobError(w, "create", err)
			return
		}
	}
	j, err := s.jobs.Create(r.Context(), req, a)
	if err != nil {
		jobError(w, "create", err)
		return
	}
	response.JSON(w, jobJSON(j), http.StatusCreated)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.jobs.List(r.Context())
	if err != nil {
		jobError(w, "list", err)
		return
	}
	out := make([]any, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, jobJSON(j))
	}
	response.JSON(w, map[string]any{"jobs": out}, http.StatusOK)
}
func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.jobs.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		jobError(w, "get", err)
		return
	}
	response.JSON(w, jobJSON(j), http.StatusOK)
}
func (s *Server) stopJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Grace *int64 `json:"grace_seconds"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		jobError(w, "stop", fmt.Errorf("%w: invalid body", job.ErrInvalid))
		return
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := decodeJobJSON(strings.NewReader(string(body)), &req); err != nil {
			jobError(w, "stop", err)
			return
		}
	}
	id := chi.URLParam(r, "id")
	if err := s.jobs.Stop(r.Context(), id, req.Grace, jobActor(r)); err != nil {
		jobError(w, "stop", err)
		return
	}
	response.JSON(w, map[string]string{"id": id, "status": "stopping"}, http.StatusAccepted)
}
func (s *Server) deleteJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.jobs.Delete(r.Context(), id, jobActor(r)); err != nil {
		jobError(w, "delete", err)
		return
	}
	response.JSON(w, map[string]string{"id": id, "status": "deleting"}, http.StatusAccepted)
}
func (s *Server) jobFiles(w http.ResponseWriter, r *http.Request) {
	files, err := s.jobs.Files(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		jobError(w, "files", err)
		return
	}
	response.JSON(w, files, http.StatusOK)
}

func (s *Server) jobLogs(w http.ResponseWriter, r *http.Request) {
	tail := int64(defaultLogTail)
	follow := false
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			jobError(w, "logs", fmt.Errorf("%w: tail must be positive", job.ErrInvalid))
			return
		}
		tail = n
	}
	if v := r.URL.Query().Get("follow"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			jobError(w, "logs", fmt.Errorf("%w: follow must be boolean", job.ErrInvalid))
			return
		}
		follow = b
	}
	var logs io.ReadCloser
	var err error
	if container := r.URL.Query().Get("container"); container != "" {
		source, ok := s.jobs.(interface {
			LogsContainer(context.Context, string, int64, bool, string) (io.ReadCloser, error)
		})
		if !ok {
			response.Error(w, "container logs unavailable", 501)
			return
		}
		logs, err = source.LogsContainer(r.Context(), chi.URLParam(r, "id"), tail, follow, container)
	} else {
		logs, err = s.jobs.Logs(r.Context(), chi.URLParam(r, "id"), tail, follow)
	}
	if err != nil {
		jobError(w, "logs", err)
		return
	}
	defer logs.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	buffer := make([]byte, 32<<10)
	for {
		n, err := logs.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				return
			}
			if follow {
				_ = controller.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

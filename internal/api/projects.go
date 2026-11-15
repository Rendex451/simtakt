package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"aura-mngr/internal/api/response"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/job"
	"aura-mngr/internal/service/project"
	"github.com/go-chi/chi/v5"
)

func projectError(w http.ResponseWriter, err error) {
	if errors.Is(err, repository.ErrProjectNotFound) {
		response.Error(w, err.Error(), 404)
		return
	}
	if errors.Is(err, instance.ErrNotFound) || errors.Is(err, instance.ErrForbidden) || errors.Is(err, instance.ErrBusy) {
		instanceError(w, "project", err)
		return
	}
	jobError(w, "project", err)
}
func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.projects.List(r.Context())
	if err != nil {
		projectError(w, err)
		return
	}
	type item struct {
		repository.Project
		Versions []repository.ProjectVersion `json:"versions"`
	}
	out := make([]item, 0, len(projects))
	for _, p := range projects {
		versions, err := s.projects.Versions(r.Context(), p.ID)
		if err != nil {
			projectError(w, err)
			return
		}
		out = append(out, item{p, versions})
	}
	response.JSON(w, out, 200)
}
func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJobJSON(r.Body, &req); err != nil {
		projectError(w, err)
		return
	}
	p, err := s.projects.Create(r.Context(), req.Name, jobActor(r))
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, p, 201)
}
func (s *Server) projectTemplate(w http.ResponseWriter, r *http.Request) {
	if file := chi.URLParam(r, "file"); file != "" && file != "code" {
		http.NotFound(w, r)
		return
	}
	manifest, archive, err := project.Template()
	if err != nil {
		projectError(w, err)
		return
	}
	if chi.URLParam(r, "file") == "code" {
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename="cartpole.tar.gz"`)
		_, _ = w.Write(archive)
		return
	}
	m, err := project.ParseManifest(manifest)
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, map[string]any{"manifest": string(manifest), "configuration": m}, 200)
}
func (s *Server) addProjectVersion(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, job.MaxCodeSize+maxJobSpec+(256<<10))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			projectError(w, job.ErrTooLarge)
		} else {
			projectError(w, fmt.Errorf("%w: invalid multipart", job.ErrInvalid))
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	for key := range r.MultipartForm.Value {
		if key != "spec" && key != "code" && key != "code_sha256" {
			projectError(w, fmt.Errorf("%w: unknown part %s", job.ErrInvalid, key))
			return
		}
	}
	for key := range r.MultipartForm.File {
		if key != "spec" && key != "code" && key != "code_sha256" {
			projectError(w, fmt.Errorf("%w: unknown part %s", job.ErrInvalid, key))
			return
		}
	}

	spec, err := multipartPart(r, "spec", maxJobSpec)
	if err != nil {
		projectError(w, err)
		return
	}
	if spec == nil {
		projectError(w, fmt.Errorf("%w: spec is required", job.ErrInvalid))
		return
	}
	defer spec.Close()
	body, err := io.ReadAll(io.LimitReader(spec, maxJobSpec+1))
	if err != nil {
		projectError(w, err)
		return
	}
	code, err := multipartPart(r, "code", job.MaxCodeSize)
	if err != nil {
		projectError(w, err)
		return
	}
	if code != nil {
		defer code.Close()
	}
	hash, err := multipartPart(r, "code_sha256", 64)
	if err != nil {
		projectError(w, err)
		return
	}
	sha := ""
	if hash != nil {
		defer hash.Close()
		b, err := io.ReadAll(hash)
		if err != nil {
			projectError(w, err)
			return
		}
		sha = string(b)
	}
	v, err := s.projects.AddVersion(r.Context(), chi.URLParam(r, "id"), body, code, sha, jobActor(r))
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, v, 201)
}
func (s *Server) projectCode(w http.ResponseWriter, r *http.Request) {
	u, err := s.projects.CodeURL(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "version"))
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, map[string]string{"url": u}, 200)
}
func (s *Server) launchProject(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	var req struct {
		Name   string `json:"name"`
		Env    string `json:"env"`
		Node   string `json:"node_id"`
		GPU    string `json:"gpu_id"`
		Resume string `json:"resume_from"`
	}
	if err := decodeJobJSON(r.Body, &req); err != nil {
		projectError(w, err)
		return
	}
	j, err := s.projects.Launch(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "version"), job.CreateRequest{Name: req.Name, Env: req.Env, NodeID: req.Node, GPUID: req.GPU, ResumeFrom: req.Resume}, jobActor(r))
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, jobJSON(j), 201)
}
func (s *Server) createPlayback(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	var req project.PlaybackRequest
	if err := decodeJobJSON(r.Body, &req); err != nil {
		projectError(w, err)
		return
	}
	p, err := s.playbacks.Create(r.Context(), chi.URLParam(r, "id"), req, jobActor(r))
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, p, 202)
}
func (s *Server) listPlaybacks(w http.ResponseWriter, r *http.Request) {
	all, err := s.playbacks.List(r.Context())
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, all, 200)
}
func (s *Server) getPlayback(w http.ResponseWriter, r *http.Request) {
	p, err := s.playbacks.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, p, 200)
}
func (s *Server) cancelPlayback(w http.ResponseWriter, r *http.Request) {
	if err := s.playbacks.Cancel(r.Context(), chi.URLParam(r, "id"), r.URL.Query().Get("keep_instance") == "true", jobActor(r)); err != nil {
		projectError(w, err)
		return
	}
	response.JSON(w, map[string]string{"status": "cancelling"}, 202)
}

// projectRoutes оставляет старые API доступными в конфигурациях без проектов.
func (s *Server) projectRoutes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.projects == nil || s.playbacks == nil {
			response.Error(w, "projects are unavailable", 503)
			return
		}
		next.ServeHTTP(w, r)
	})
}

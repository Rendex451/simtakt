package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	authapi "aura-mngr/internal/api/auth"
	"aura-mngr/internal/api/response"
	"aura-mngr/internal/gpu"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/snapshot"
	"aura-mngr/pkg/placement"

	"github.com/go-chi/chi/v5"
)

// Instances — сервис инстансов (instance.Service).
type Instances interface {
	Create(ctx context.Context, req instance.CreateRequest) (instance.Instance, error)
	List(ctx context.Context) ([]instance.Instance, error)
	Get(ctx context.Context, id string) (instance.Instance, error)
	Delete(ctx context.Context, id string, a instance.Actor) error
	Restart(ctx context.Context, id string, a instance.Actor) error
	Proxy(ctx context.Context, id, method, path string, body []byte) (int, []byte, error)
	Logs(ctx context.Context, id string, tail int64) (io.ReadCloser, error)
	Health(ctx context.Context, id string) (instance.Health, error)
	RunScript(context.Context, string, string, []byte, instance.Actor) (int, []byte, error)
	ScriptStatus(context.Context, string, string, instance.Actor) (int, []byte, error)
}

const (
	defaultLogTail = 200
	maxProxyBody   = 1 << 20
)

type createInstanceRequest struct {
	Name       string   `json:"name"`
	Env        string   `json:"env"`
	NodeID     string   `json:"node_id"`
	GPUID      string   `json:"gpu_id"`
	SnapshotID string   `json:"snapshot_id"`
	Assets     []string `json:"assets"`
	Restart    string   `json:"restart"`
}

type instanceJSON struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Env           string `json:"env"`
	Owner         string `json:"owner"`
	Status        string `json:"status"`
	Reason        string `json:"reason,omitempty"`
	NodeID        string `json:"node_id"`
	GPUID         string `json:"gpu_id"`
	GPUUUID       string `json:"gpu_uuid"`
	StreamAddress string `json:"stream_address"`
	WebRTCURL     string `json:"webrtc_url"`
	FromSnapshot  string `json:"from_snapshot"`
	Restarts      int32  `json:"restarts"`
	CreatedAt     string `json:"created_at"`
}

func toJSON(i instance.Instance) instanceJSON {
	out := instanceJSON{
		ID: i.ID, Name: i.Name, Env: i.Env, Owner: i.Owner, Status: i.Status, Reason: i.Reason,
		NodeID: i.Node, GPUID: strconv.Itoa(i.GPUIndex), GPUUUID: i.GPUUUID,
		StreamAddress: i.PodIP, FromSnapshot: i.SnapshotID, Restarts: i.Restarts,
	}
	if i.PodIP != "" {
		out.WebRTCURL = i.PodIP + ":" + strconv.Itoa(podspec.LivestreamPort)
	}
	if !i.CreatedAt.IsZero() {
		out.CreatedAt = i.CreatedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func actor(r *http.Request) instance.Actor {
	c := authapi.GetClaims(r.Context())
	return instance.Actor{Username: c.Username, Admin: c.IsAdmin()}
}

// instanceError переводит ошибку сервиса или размещения в ответ API.
func instanceError(w http.ResponseWriter, op string, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, instance.ErrInvalid), errors.Is(err, placement.ErrGPUWithoutNode):
		code = http.StatusBadRequest
	case errors.Is(err, instance.ErrForbidden), errors.Is(err, instance.ErrProdRequiresAdmin):
		code = http.StatusForbidden
	case errors.Is(err, instance.ErrNotFound), errors.Is(err, placement.ErrNodeNotFound), errors.Is(err, placement.ErrGPUNotFound),
		errors.Is(err, asset.ErrNotFound), errors.Is(err, snapshot.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, placement.ErrGPUFull), errors.Is(err, placement.ErrNodeFull), errors.Is(err, gpu.ErrNodeNotReady),
		errors.Is(err, instance.ErrNotRunning), errors.Is(err, instance.ErrBusy), errors.Is(err, snapshot.ErrIncompatible), errors.Is(err, snapshot.ErrIncomplete):
		code = http.StatusConflict
	case errors.Is(err, placement.ErrNoCapacity):
		code = http.StatusTooManyRequests
	case errors.Is(err, instance.ErrNoPodIP):
		code = http.StatusFailedDependency
	case errors.Is(err, instance.ErrUnreachable):
		code = http.StatusBadGateway
	}
	if code == http.StatusInternalServerError {
		slog.Error("instance "+op+" failed", slog.Any("error", err))
		response.Error(w, op+" failed", code)
		return
	}
	response.Error(w, err.Error(), code)
}

func (s *Server) createInstance(w http.ResponseWriter, r *http.Request) {
	var req createInstanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	a := actor(r)
	inst, err := s.instances.Create(r.Context(), instance.CreateRequest{
		Name: req.Name, Env: req.Env, Owner: a.Username, Admin: a.Admin,
		NodeID: req.NodeID, GPUID: req.GPUID, SnapshotID: req.SnapshotID,
		Assets: req.Assets, Restart: req.Restart,
	})
	if err != nil {
		instanceError(w, "create", err)
		return
	}
	if inst.Warning != "" {
		w.Header().Set("Warning", "299 - "+strconv.Quote(inst.Warning))
	}
	response.JSON(w, map[string]string{
		"id": inst.ID, "name": inst.Name, "status": inst.Status,
		"node_id": inst.Node, "gpu_id": strconv.Itoa(inst.GPUIndex), "gpu_uuid": inst.GPUUUID,
	}, http.StatusCreated)
}

func (s *Server) listInstances(w http.ResponseWriter, r *http.Request) {
	list, err := s.instances.List(r.Context())
	if err != nil {
		instanceError(w, "list", err)
		return
	}
	out := make([]instanceJSON, 0, len(list))
	for _, i := range list {
		out = append(out, toJSON(i))
	}
	response.JSON(w, map[string]any{"instances": out}, http.StatusOK)
}

func (s *Server) getInstance(w http.ResponseWriter, r *http.Request) {
	inst, err := s.instances.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		instanceError(w, "get", err)
		return
	}
	response.JSON(w, toJSON(inst), http.StatusOK)
}

func (s *Server) deleteInstance(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.instances.Delete(r.Context(), id, actor(r)); err != nil {
		instanceError(w, "delete", err)
		return
	}
	response.JSON(w, map[string]string{"id": id, "status": "deleting"}, http.StatusAccepted)
}

func (s *Server) restartInstance(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.instances.Restart(r.Context(), id, actor(r)); err != nil {
		instanceError(w, "restart", err)
		return
	}
	response.JSON(w, map[string]string{"id": id, "status": instance.StatusRestarting}, http.StatusAccepted)
}

func (s *Server) instanceLogs(w http.ResponseWriter, r *http.Request) {
	tail := int64(defaultLogTail)
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			response.Error(w, "tail must be a positive integer", http.StatusBadRequest)
			return
		}
		tail = n
	}
	var logs io.ReadCloser
	var err error
	if container := r.URL.Query().Get("container"); container != "" {
		source, ok := s.instances.(interface {
			LogsContainer(context.Context, string, int64, string) (io.ReadCloser, error)
		})
		if !ok {
			response.Error(w, "container logs unavailable", 501)
			return
		}
		logs, err = source.LogsContainer(r.Context(), chi.URLParam(r, "id"), tail, container)
	} else {
		logs, err = s.instances.Logs(r.Context(), chi.URLParam(r, "id"), tail)
	}
	if err != nil {
		instanceError(w, "logs", err)
		return
	}
	defer logs.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, logs)
}

func (s *Server) instanceHealth(w http.ResponseWriter, r *http.Request) {
	h, err := s.instances.Health(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		instanceError(w, "health", err)
		return
	}
	response.JSON(w, map[string]any{
		"id":                  h.Instance.ID,
		"status":              h.Instance.Status,
		"scene_server_status": h.SceneServerStatus,
		"node_id":             h.Instance.Node,
		"stream_address":      h.Instance.PodIP,
	}, http.StatusOK)
}

// proxy передаёт POST в scene_server инстанса и отдаёт его ответ как есть.
func (s *Server) proxy(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxProxyBody+1))
		if err != nil {
			response.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		if len(body) > maxProxyBody {
			response.Error(w, "request body is too large", http.StatusRequestEntityTooLarge)
			return
		}
		code, out, err := s.instances.Proxy(r.Context(), chi.URLParam(r, "id"), http.MethodPost, path, body)
		if err != nil {
			instanceError(w, "proxy", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write(out)
	}
}

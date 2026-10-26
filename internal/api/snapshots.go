package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"aura-mngr/internal/api/response"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/snapshot"

	"github.com/go-chi/chi/v5"
)

// Snapshots — сервис снапшотов (snapshot.Service).
type Snapshots interface {
	Create(ctx context.Context, instanceID, name, description string, a instance.Actor) (snapshot.Metadata, error)
	List(ctx context.Context) ([]snapshot.Metadata, error)
	Get(ctx context.Context, sid string) (snapshot.Metadata, error)
	Delete(ctx context.Context, sid string, a instance.Actor) error
}

func snapshotError(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, snapshot.ErrNotFound):
		response.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, snapshot.ErrInvalidID):
		response.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, snapshot.ErrForbidden):
		response.Error(w, err.Error(), http.StatusForbidden)
	default:
		instanceError(w, "snapshot "+op, err)
	}
}

func (s *Server) createSnapshot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		response.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	md, err := s.snapshots.Create(r.Context(), chi.URLParam(r, "id"), req.Name, req.Description, actor(r))
	if err != nil {
		snapshotError(w, "create", err)
		return
	}
	response.JSON(w, map[string]any{"snapshot_id": md.SnapshotID, "has_scene": md.HasScene, "status": "ok"}, http.StatusCreated)
}

func (s *Server) listSnapshots(w http.ResponseWriter, r *http.Request) {
	list, err := s.snapshots.List(r.Context())
	if err != nil {
		snapshotError(w, "list", err)
		return
	}
	response.JSON(w, map[string]any{"snapshots": list}, http.StatusOK)
}

func (s *Server) getSnapshot(w http.ResponseWriter, r *http.Request) {
	md, err := s.snapshots.Get(r.Context(), chi.URLParam(r, "sid"))
	if err != nil {
		snapshotError(w, "get", err)
		return
	}
	response.JSON(w, md, http.StatusOK)
}

func (s *Server) deleteSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := s.snapshots.Delete(r.Context(), chi.URLParam(r, "sid"), actor(r)); err != nil {
		snapshotError(w, "delete", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

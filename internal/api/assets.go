package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	authapi "aura-mngr/internal/api/auth"
	"aura-mngr/internal/api/response"
	"aura-mngr/internal/service/asset"
)

// Assets — сервис ассетов (asset.Service).
type Assets interface {
	List(ctx context.Context, prefix string) (asset.Listing, error)
	Upload(ctx context.Context, key string, size int64, admin bool) (asset.Upload, error)
	Write(ctx context.Context, key string, body io.Reader, size int64, admin bool) error
}

type assetObjectJSON struct {
	Key          string `json:"key"`
	SizeBytes    int64  `json:"size_bytes"`
	LastModified string `json:"last_modified"`
}

func assetError(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, asset.ErrInvalid):
		response.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, asset.ErrForbidden):
		response.Error(w, err.Error(), http.StatusForbidden)
	default:
		slog.Error("asset "+op+" failed", slog.Any("error", err))
		response.Error(w, op+" failed", http.StatusInternalServerError)
	}
}

func (s *Server) listAssets(w http.ResponseWriter, r *http.Request) {
	l, err := s.assets.List(r.Context(), r.URL.Query().Get("prefix"))
	if err != nil {
		assetError(w, "list", err)
		return
	}
	objs := make([]assetObjectJSON, 0, len(l.Objects))
	for _, o := range l.Objects {
		objs = append(objs, assetObjectJSON{Key: o.Key, SizeBytes: o.Size, LastModified: o.LastModified.UTC().Format(time.RFC3339)})
	}
	prefixes := l.Prefixes
	if prefixes == nil {
		prefixes = []string{}
	}
	response.JSON(w, map[string]any{"prefix": l.Prefix, "prefixes": prefixes, "objects": objs}, http.StatusOK)
}

func (s *Server) createUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key       string `json:"key"`
		SizeBytes int64  `json:"size_bytes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	u, err := s.assets.Upload(r.Context(), req.Key, req.SizeBytes, authapi.GetClaims(r.Context()).IsAdmin())
	if err != nil {
		assetError(w, "upload", err)
		return
	}
	response.JSON(w, map[string]string{"url": u.URL, "expires_at": u.ExpiresAt.UTC().Format(time.RFC3339)}, http.StatusOK)
}

func (s *Server) writeAsset(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength < 0 {
		response.Error(w, "Content-Length is required", http.StatusLengthRequired)
		return
	}
	key := r.URL.Query().Get("key")
	err := s.assets.Write(r.Context(), key, r.Body, r.ContentLength, authapi.GetClaims(r.Context()).IsAdmin())
	if err != nil {
		switch {
		case errors.Is(err, asset.ErrInvalid), errors.Is(err, asset.ErrForbidden):
			assetError(w, "upload", err)
		default:
			slog.Error("asset write failed", slog.Any("error", err))
			response.Error(w, "Хранилище не приняло файл", http.StatusBadGateway)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

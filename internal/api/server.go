// Package api — HTTP-сервер менеджера (contracts/api.md).
package api

import (
	"log/slog"
	"net/http"
	"time"

	authapi "aura-mngr/internal/api/auth"
	"aura-mngr/internal/api/response"
	"aura-mngr/internal/service/auth"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	corelisters "k8s.io/client-go/listers/core/v1"
)

// Deps — зависимости хендлеров.
type Deps struct {
	Auth *auth.Service
	// Nodes — GPU-ноды из кэша informer.
	Nodes     corelisters.NodeLister
	GPUs      GPUUsage
	Discovery DiscoveryQueue
}

type Server struct {
	auth      *auth.Service
	nodes     corelisters.NodeLister
	gpus      GPUUsage
	discovery DiscoveryQueue
}

func NewServer(d Deps) *Server {
	return &Server{auth: d.Auth, nodes: d.Nodes, gpus: d.GPUs, discovery: d.Discovery}
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	r.Use(logRequests)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		response.JSON(w, map[string]string{"status": "ok"}, http.StatusOK)
	})

	authH := authapi.NewHandler(s.auth)
	r.Post("/auth/login", authH.Login)

	r.Group(func(r chi.Router) {
		r.Use(authapi.Middleware(s.auth))

		r.Group(func(r chi.Router) {
			r.Use(authapi.RequireRole(auth.RoleAdmin))
			r.Get("/auth/users", authH.ListUsers)
			r.Post("/auth/users", authH.CreateUser)
			r.Put("/auth/users/{username}/password", authH.UpdatePassword)
			r.Delete("/auth/users/{username}", authH.DeleteUser)
			r.Post("/nodes/{node}/discover", s.discoverNode)
		})

		r.Get("/nodes", s.listNodes)
	})
	return r
}

// logRequests пишет запросы в общий JSON-лог менеджера.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		if r.URL.Path == "/healthz" {
			return
		}
		slog.Info("http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", ww.Status()),
			slog.Duration("duration", time.Since(start)),
			slog.String("request_id", middleware.GetReqID(r.Context())),
		)
	})
}

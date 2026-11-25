// Package api — HTTP-сервер менеджера (contracts/api.md).
package api

import (
	"log/slog"
	"net/http"
	"time"

	authapi "aura-mngr/internal/api/auth"
	"aura-mngr/internal/api/response"
	"aura-mngr/internal/service/auth"
	"aura-mngr/internal/service/project"
	"aura-mngr/web"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	corelisters "k8s.io/client-go/listers/core/v1"
)

// Deps — зависимости хендлеров.
type Deps struct {
	Pods        corelisters.PodLister
	Projects    *project.Service
	Playbacks   *project.PlaybackService
	Diagnostics func() any
	Auth        *auth.Service
	// Nodes — GPU-ноды из кэша informer.
	Nodes     corelisters.NodeLister
	GPUs      GPUUsage
	Discovery DiscoveryQueue
	Instances Instances
	Assets    Assets
	Snapshots Snapshots
	Jobs      Jobs
	Codes     Codes
}

type Server struct {
	pods        corelisters.PodLister
	projects    *project.Service
	playbacks   *project.PlaybackService
	diagnostics func() any
	auth        *auth.Service
	nodes       corelisters.NodeLister
	gpus        GPUUsage
	discovery   DiscoveryQueue
	instances   Instances
	assets      Assets
	snapshots   Snapshots
	jobs        Jobs
	codes       Codes
}

func NewServer(d Deps) *Server {
	return &Server{pods: d.Pods, projects: d.Projects, playbacks: d.Playbacks, diagnostics: d.Diagnostics, auth: d.Auth, nodes: d.Nodes, gpus: d.GPUs, discovery: d.Discovery, instances: d.Instances, assets: d.Assets, snapshots: d.Snapshots, jobs: d.Jobs, codes: d.Codes}
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	r.Use(logRequests)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		response.JSON(w, map[string]string{"status": "ok"}, http.StatusOK)
	})

	// Веб-интерфейс отдаётся без авторизации: она — на уровне вызовов API.
	r.Handle("/ui", http.RedirectHandler("/ui/", http.StatusMovedPermanently))
	r.Handle("/ui/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.StripPrefix("/ui", http.FileServer(http.FS(web.FS))).ServeHTTP(w, r)
	}))
	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "/ui/", http.StatusFound)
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
		r.Get("/diagnostics", s.diagnosticsInfo)
		r.With(s.projectRoutes).Group(func(r chi.Router) {
			r.Get("/projects", s.listProjects)
			r.Get("/projects/templates/cartpole", s.projectTemplate)
			r.Get("/projects/templates/cartpole/{file}", s.projectTemplate)
			r.With(authapi.RequireEnv(auth.EnvDev)).Post("/projects", s.createProject)
			r.Get("/projects/{id}/versions/{version}/code", s.projectCode)
			r.With(authapi.RequireEnv(auth.EnvDev)).Post("/projects/{id}/versions", s.addProjectVersion)
			r.With(authapi.RequireEnv(auth.EnvDev)).Post("/projects/{id}/versions/{version}/jobs", s.launchProject)
			r.With(authapi.RequireEnv(auth.EnvDev)).Post("/jobs/{id}/playbacks", s.createPlayback)
			r.Get("/playbacks", s.listPlaybacks)
			r.Get("/playbacks/{id}", s.getPlayback)
			r.With(authapi.RequireEnv(auth.EnvDev)).Delete("/playbacks/{id}", s.cancelPlayback)
		})

		// Создание, удаление и перезапуск — с правами окружения dev, как в v1;
		// удаление и перезапуск дополнительно — только владелец или admin.
		r.Get("/instances", s.listInstances)
		r.With(authapi.RequireEnv(auth.EnvDev)).Post("/instances", s.createInstance)
		r.Route("/instances/{id}", func(r chi.Router) {
			r.Get("/", s.getInstance)
			r.Get("/logs", s.instanceLogs)
			r.Get("/health", s.instanceHealth)
			r.Get("/progress", s.workloadProgress)
			r.Get("/info", s.proxyGetInfo)
			r.Group(func(r chi.Router) {
				r.Use(authapi.RequireEnv(auth.EnvDev))
				r.Delete("/", s.deleteInstance)
				r.Post("/restart", s.restartInstance)
				r.Post("/script/upload", s.uploadInstanceScript)
				r.Get("/script/runs/{run_id}", s.instanceScriptStatus)
			})
			r.Post("/scene/load", s.proxy("/scene/load"))
			r.Post("/scene/reset", s.proxy("/scene/reset"))
			r.Post("/script/exec", s.proxy("/script/exec"))
			r.Post("/stream/reset", s.proxy("/stream/reset"))
			r.Post("/snapshot", s.createSnapshot)
		})

		// Снимок делает любой вошедший пользователь, как в v1; удаляет —
		// владелец снапшота или admin, проверка в сервисе.
		r.Get("/snapshots", s.listSnapshots)
		r.Route("/snapshots/{sid}", func(r chi.Router) {
			r.Get("/", s.getSnapshot)
			r.Delete("/", s.deleteSnapshot)
		})

		r.Get("/assets", s.listAssets)
		r.With(authapi.RequireEnv(auth.EnvDev)).Post("/assets/uploads", s.createUpload)
		r.With(authapi.RequireEnv(auth.EnvDev)).Put("/assets/upload", s.writeAsset)
		r.Get("/code/{sha256}", s.codeExists)
		r.Get("/jobs", s.listJobs)
		r.With(authapi.RequireEnv(auth.EnvDev)).Post("/jobs", s.createJob)
		r.Route("/jobs/{id}", func(r chi.Router) {
			r.Get("/", s.getJob)
			r.Get("/logs", s.jobLogs)
			r.Get("/files", s.jobFiles)
			r.Get("/progress", s.workloadProgress)
			r.With(authapi.RequireEnv(auth.EnvDev)).Post("/stop", s.stopJob)
			r.With(authapi.RequireEnv(auth.EnvDev)).Delete("/", s.deleteJob)
		})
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

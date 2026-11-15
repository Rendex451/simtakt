package api

import (
	"aura-mngr/internal/api/response"
	"aura-mngr/web"
	"crypto/sha256"
	"fmt"
	"github.com/go-chi/chi/v5"
	"net/http"
	"runtime/debug"
)

func (s *Server) diagnosticsInfo(w http.ResponseWriter, r *http.Request) {
	build := map[string]any{"go_version": "unknown"}
	if info, ok := debug.ReadBuildInfo(); ok {
		build["go_version"] = info.GoVersion
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision", "vcs.time", "vcs.modified":
				build[setting.Key] = setting.Value
			}
		}
	}
	page, _ := web.FS.ReadFile("index.html")
	script, _ := web.FS.ReadFile("projects.js")
	page = append(page, script...)
	build["ui_sha256"] = fmt.Sprintf("%x", sha256.Sum256(page))
	build["features"] = []string{"projects-v1", "policy-playback-v1"}
	if s.diagnostics != nil {
		build["runtime"] = s.diagnostics()
	}
	w.Header().Set("Cache-Control", "no-store")
	response.JSON(w, build, 200)
}
func (s *Server) proxyGetInfo(w http.ResponseWriter, r *http.Request) {
	code, b, err := s.instances.Proxy(r.Context(), chi.URLParam(r, "id"), http.MethodGet, "/info", nil)
	scriptResponse(w, code, b, err)
}

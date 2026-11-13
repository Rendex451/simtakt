package api

import (
	"errors"
	"io"
	"mime"
	"net/http"

	"aura-mngr/internal/api/response"
	"aura-mngr/internal/service/instance"
	"github.com/go-chi/chi/v5"
)

func scriptResponse(w http.ResponseWriter, code int, body []byte, err error) {
	if err != nil {
		instanceError(w, "script", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func (s *Server) uploadInstanceScript(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, instance.MaxScriptSize+(64<<10))
	tooLarge := func(err error) bool { var large *http.MaxBytesError; return errors.As(err, &large) }
	reader, err := r.MultipartReader()
	if err != nil {
		response.Error(w, "expected multipart with one script file", 400)
		return
	}
	part, err := reader.NextPart()
	if err != nil {
		if tooLarge(err) {
			response.Error(w, "script exceeds 1 MiB", 413)
		} else {
			response.Error(w, "script file is required", 400)
		}
		return
	}
	defer part.Close()
	if part.FormName() != "script" || part.FileName() == "" {
		response.Error(w, "expected a script file part", 400)
		return
	}
	source, err := io.ReadAll(io.LimitReader(part, instance.MaxScriptSize+1))
	if len(source) > instance.MaxScriptSize || tooLarge(err) {
		response.Error(w, "script exceeds 1 MiB", 413)
		return
	}
	if err != nil {
		response.Error(w, "failed to read script", 400)
		return
	}
	_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	if err != nil {
		response.Error(w, "invalid script filename", 400)
		return
	}
	name := params["filename"]
	if _, err := reader.NextPart(); !errors.Is(err, io.EOF) {
		if tooLarge(err) {
			response.Error(w, "request exceeds limit", 413)
		} else {
			response.Error(w, "expected exactly one script file", 400)
		}
		return
	}
	if err := instance.ValidateScript(name, source); err != nil {
		instanceError(w, "script", err)
		return
	}
	code, body, err := s.instances.RunScript(r.Context(), chi.URLParam(r, "id"), name, source, actor(r))
	scriptResponse(w, code, body, err)
}

func (s *Server) instanceScriptStatus(w http.ResponseWriter, r *http.Request) {
	code, body, err := s.instances.ScriptStatus(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "run_id"), actor(r))
	scriptResponse(w, code, body, err)
}

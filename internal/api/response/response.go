// Package response пишет JSON-ответы API в едином формате.
package response

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// JSON пишет v как тело ответа с кодом code.
func JSON(w http.ResponseWriter, v any, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("failed to write response", slog.Any("error", err))
	}
}

// Error пишет ошибку в формате contracts/api.md: {"error": "<текст>"}.
func Error(w http.ResponseWriter, msg string, code int) {
	JSON(w, map[string]string{"error": msg}, code)
}

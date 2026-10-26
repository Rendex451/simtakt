// Package auth — хендлеры /auth/* и проверка токена, роли и окружения.
package auth

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"aura-mngr/internal/api/response"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/auth"

	"github.com/go-chi/chi/v5"
)

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginResponse struct {
	Token    string `json:"token"`
	Username string `json:"username"`
	Role     string `json:"role"`
}

type createUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Role     string `json:"role"`
	Env      string `json:"env"`
}

type updatePasswordRequest struct {
	Password string `json:"password"`
}

// userResponse — публичное представление пользователя, без хэша пароля.
type userResponse struct {
	Username  string `json:"username"`
	Role      string `json:"role"`
	Env       string `json:"env"`
	CreatedAt int64  `json:"created_at"`
}

type Handler struct {
	auth *auth.Service
}

func NewHandler(s *auth.Service) *Handler {
	return &Handler{auth: s}
}

func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	u, err := h.auth.Authenticate(r.Context(), req.Username, req.Password)
	if errors.Is(err, auth.ErrInvalidCredentials) {
		slog.Warn("login failed", slog.String("username", req.Username))
		response.Error(w, "invalid username or password", http.StatusUnauthorized)
		return
	}
	if err != nil {
		slog.Error("login failed", slog.String("username", req.Username), slog.Any("error", err))
		response.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	token, err := h.auth.GenerateToken(u)
	if err != nil {
		slog.Error("failed to generate token", slog.Any("error", err))
		response.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	slog.Info("user logged in", slog.String("username", u.Username), slog.String("role", u.Role))
	response.JSON(w, loginResponse{Token: token, Username: u.Username, Role: u.Role}, http.StatusOK)
}

func (h *Handler) CreateUser(w http.ResponseWriter, r *http.Request) {
	var req createUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	err := h.auth.CreateUser(r.Context(), req.Username, req.Password, req.Role, req.Env)
	switch {
	case errors.Is(err, auth.ErrInvalidRole), errors.Is(err, auth.ErrInvalidEnv), errors.Is(err, auth.ErrEmptyField):
		response.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, repository.ErrUserExists):
		response.Error(w, "user already exists", http.StatusConflict)
		return
	case err != nil:
		slog.Error("failed to create user", slog.String("username", req.Username), slog.Any("error", err))
		response.Error(w, "failed to create user", http.StatusInternalServerError)
		return
	}
	slog.Info("user created", slog.String("username", req.Username), slog.String("role", req.Role))
	response.JSON(w, map[string]string{"username": req.Username, "role": req.Role, "status": "created"}, http.StatusCreated)
}

func (h *Handler) ListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := h.auth.ListUsers(r.Context())
	if err != nil {
		slog.Error("failed to list users", slog.Any("error", err))
		response.Error(w, "failed to list users", http.StatusInternalServerError)
		return
	}
	// Пустой срез, а не nil: в JSON это "users": [], а не "users": null.
	out := make([]userResponse, 0, len(users))
	for _, u := range users {
		out = append(out, userResponse{Username: u.Username, Role: u.Role, Env: u.Env, CreatedAt: u.CreatedAt.Unix()})
	}
	response.JSON(w, map[string]any{"users": out}, http.StatusOK)
}

func (h *Handler) UpdatePassword(w http.ResponseWriter, r *http.Request) {
	username := chi.URLParam(r, "username")
	var req updatePasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	err := h.auth.UpdatePassword(r.Context(), username, req.Password)
	switch {
	case errors.Is(err, auth.ErrEmptyField):
		response.Error(w, "password cannot be empty", http.StatusBadRequest)
		return
	case errors.Is(err, repository.ErrUserNotFound):
		response.Error(w, "user not found", http.StatusNotFound)
		return
	case err != nil:
		slog.Error("failed to update password", slog.String("username", username), slog.Any("error", err))
		response.Error(w, "failed to update password", http.StatusInternalServerError)
		return
	}
	slog.Info("password updated", slog.String("username", username))
	response.JSON(w, map[string]string{"username": username, "status": "updated"}, http.StatusOK)
}

func (h *Handler) DeleteUser(w http.ResponseWriter, r *http.Request) {
	username := chi.URLParam(r, "username")
	err := h.auth.DeleteUser(r.Context(), username)
	switch {
	case errors.Is(err, auth.ErrCannotDeleteBuiltinAdmin):
		response.Error(w, "built-in admin cannot be deleted", http.StatusForbidden)
		return
	case errors.Is(err, repository.ErrUserNotFound):
		response.Error(w, "user not found", http.StatusNotFound)
		return
	case err != nil:
		slog.Error("failed to delete user", slog.String("username", username), slog.Any("error", err))
		response.Error(w, "failed to delete user", http.StatusInternalServerError)
		return
	}
	slog.Info("user deleted", slog.String("username", username))
	w.WriteHeader(http.StatusNoContent)
}

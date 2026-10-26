package auth

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"aura-mngr/internal/api/response"
	"aura-mngr/internal/service/auth"
)

type contextKey struct{}

// GetClaims возвращает данные токена запроса, прошедшего Middleware.
func GetClaims(ctx context.Context) *auth.Claims {
	claims, _ := ctx.Value(contextKey{}).(*auth.Claims)
	return claims
}

// WithClaims кладёт данные токена в контекст; нужна хендлерам в тестах.
func WithClaims(ctx context.Context, c *auth.Claims) context.Context {
	return context.WithValue(ctx, contextKey{}, c)
}

// TokenValidator проверяет JWT (auth.Service).
type TokenValidator interface {
	ValidateToken(token string) (*auth.Claims, error)
}

// Middleware пропускает только запросы с действующим токеном Bearer.
func Middleware(v TokenValidator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			if header == "" {
				response.Error(w, "missing Authorization header", http.StatusUnauthorized)
				return
			}
			scheme, token, ok := strings.Cut(header, " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") {
				response.Error(w, "invalid Authorization header format", http.StatusUnauthorized)
				return
			}
			claims, err := v.ValidateToken(token)
			if err != nil {
				slog.Warn("authentication failed", slog.Any("error", err))
				response.Error(w, "invalid or expired token", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), claims)))
		})
	}
}

// RequireRole пропускает пользователей с одной из ролей.
func RequireRole(roles ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := GetClaims(r.Context())
			if claims == nil {
				response.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !slices.Contains(roles, claims.Role) {
				response.Error(w, "forbidden: insufficient permissions", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireEnv пропускает пользователей с одним из окружений; admin проходит
// всегда.
func RequireEnv(envs ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := GetClaims(r.Context())
			if claims == nil {
				response.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !claims.IsAdmin() && !slices.Contains(envs, claims.Env) {
				response.Error(w, "forbidden: environment not allowed", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

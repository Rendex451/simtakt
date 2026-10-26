package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"aura-mngr/internal/service/auth"
)

func run(mw func(http.Handler) http.Handler, claims *auth.Claims) int {
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	req := httptest.NewRequest("GET", "/", nil)
	if claims != nil {
		req = req.WithContext(WithClaims(req.Context(), claims))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestRequireRole(t *testing.T) {
	dev := &auth.Claims{Username: "d", Role: auth.RoleDeveloper, Env: auth.EnvDev}
	admin := &auth.Claims{Username: "a", Role: auth.RoleAdmin, Env: auth.EnvProd}
	tests := []struct {
		name   string
		roles  []string
		claims *auth.Claims
		want   int
	}{
		{"matching role", []string{auth.RoleDeveloper}, dev, http.StatusOK},
		{"other role", []string{auth.RoleAdmin}, dev, http.StatusForbidden},
		{"one of several", []string{auth.RoleDeveloper, auth.RoleAdmin}, dev, http.StatusOK},
		{"admin", []string{auth.RoleAdmin}, admin, http.StatusOK},
		{"no claims", []string{auth.RoleAdmin}, nil, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := run(RequireRole(tt.roles...), tt.claims); got != tt.want {
				t.Errorf("status = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRequireEnv(t *testing.T) {
	tests := []struct {
		name   string
		claims *auth.Claims
		want   int
	}{
		{"developer in dev", &auth.Claims{Role: auth.RoleDeveloper, Env: auth.EnvDev}, http.StatusOK},
		{"developer in prod", &auth.Claims{Role: auth.RoleDeveloper, Env: auth.EnvProd}, http.StatusForbidden},
		{"admin in prod", &auth.Claims{Role: auth.RoleAdmin, Env: auth.EnvProd}, http.StatusOK},
		{"no claims", nil, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := run(RequireEnv(auth.EnvDev), tt.claims); got != tt.want {
				t.Errorf("status = %d, want %d", got, tt.want)
			}
		})
	}
}

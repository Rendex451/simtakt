package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aura-mngr/internal/service/auth"
	"aura-mngr/internal/service/auth/authtest"
)

type testServer struct {
	h     http.Handler
	users *authtest.MemUsers
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	users := authtest.NewMemUsers()
	a, err := auth.New(context.Background(), users, "admin-pass", "jwt-secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := a.CreateUser(ctx, "dev1", "dev-pass", auth.RoleDeveloper, auth.EnvDev); err != nil {
		t.Fatal(err)
	}
	return &testServer{h: NewServer(Deps{Auth: a}).Router(), users: users}
}

func (s *testServer) do(t *testing.T, method, path, token, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: response is not JSON: %q", method, path, rec.Body.String())
		}
	}
	return rec.Code, out
}

func (s *testServer) login(t *testing.T, user, pass string) string {
	t.Helper()
	code, out := s.do(t, "POST", "/auth/login", "", `{"username":"`+user+`","password":"`+pass+`"}`)
	if code != http.StatusOK {
		t.Fatalf("login %s = %d %v", user, code, out)
	}
	return out["token"].(string)
}

func TestHealthz(t *testing.T) {
	s := newTestServer(t)
	if code, out := s.do(t, "GET", "/healthz", "", ""); code != http.StatusOK || out["status"] != "ok" {
		t.Errorf("GET /healthz = %d %v", code, out)
	}
}

func TestWebUI(t *testing.T) {
	s := newTestServer(t)
	for path, want := range map[string]int{"/": http.StatusFound, "/ui": http.StatusMovedPermanently, "/ui/": http.StatusOK} {
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		s.h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
		if path == "/ui/" && !strings.Contains(rec.Body.String(), "resetStream") {
			t.Error("/ui/ does not serve the web interface")
		}
	}
}

func TestLogin(t *testing.T) {
	s := newTestServer(t)
	tests := []struct {
		name, body string
		want       int
	}{
		{"valid", `{"username":"dev1","password":"dev-pass"}`, http.StatusOK},
		{"wrong password", `{"username":"dev1","password":"x"}`, http.StatusUnauthorized},
		{"unknown user", `{"username":"ghost","password":"x"}`, http.StatusUnauthorized},
		{"malformed json", `{`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out := s.do(t, "POST", "/auth/login", "", tt.body)
			if code != tt.want {
				t.Fatalf("status = %d %v, want %d", code, out, tt.want)
			}
			if code == http.StatusOK && (out["token"] == "" || out["role"] != "developer") {
				t.Errorf("login response = %v", out)
			}
			if code != http.StatusOK {
				if _, ok := out["error"].(string); !ok {
					t.Errorf("error response = %v, want {\"error\": ...}", out)
				}
			}
		})
	}
}

func TestAuthMiddleware(t *testing.T) {
	s := newTestServer(t)
	dev := s.login(t, "dev1", "dev-pass")
	tests := []struct {
		name, header string
		want         int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"wrong scheme", "Basic " + dev, http.StatusUnauthorized},
		{"garbage token", "Bearer abc", http.StatusUnauthorized},
		{"developer on admin route", "Bearer " + dev, http.StatusForbidden},
		{"scheme is case-insensitive", "bearer " + dev, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/auth/users", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			s.h.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if !strings.Contains(rec.Body.String(), `"error"`) {
				t.Errorf("body = %q, want {\"error\": ...}", rec.Body.String())
			}
		})
	}
}

func TestUsersAPI(t *testing.T) {
	s := newTestServer(t)
	admin := s.login(t, "admin", "admin-pass")

	steps := []struct {
		name, method, path, body string
		want                     int
	}{
		{"create", "POST", "/auth/users", `{"username":"dev2","password":"p","role":"developer","env":"prod"}`, http.StatusCreated},
		{"create duplicate", "POST", "/auth/users", `{"username":"dev2","password":"p","role":"developer","env":"prod"}`, http.StatusConflict},
		{"create with bad role", "POST", "/auth/users", `{"username":"dev3","password":"p","role":"root","env":"dev"}`, http.StatusBadRequest},
		{"create with empty env", "POST", "/auth/users", `{"username":"dev3","password":"p","role":"developer"}`, http.StatusBadRequest},
		{"create without password", "POST", "/auth/users", `{"username":"dev3","role":"developer","env":"dev"}`, http.StatusBadRequest},
		{"update password", "PUT", "/auth/users/dev2/password", `{"password":"p2"}`, http.StatusOK},
		{"update empty password", "PUT", "/auth/users/dev2/password", `{"password":""}`, http.StatusBadRequest},
		{"update unknown user", "PUT", "/auth/users/ghost/password", `{"password":"x"}`, http.StatusNotFound},
		{"delete builtin admin", "DELETE", "/auth/users/admin", "", http.StatusForbidden},
		{"delete unknown user", "DELETE", "/auth/users/ghost", "", http.StatusNotFound},
		{"delete", "DELETE", "/auth/users/dev2", "", http.StatusNoContent},
	}
	for _, st := range steps {
		code, out := s.do(t, st.method, st.path, admin, st.body)
		if code != st.want {
			t.Errorf("%s: %s %s = %d %v, want %d", st.name, st.method, st.path, code, out, st.want)
		}
	}

	code, out := s.do(t, "GET", "/auth/users", admin, "")
	if code != http.StatusOK {
		t.Fatalf("GET /auth/users = %d", code)
	}
	users := out["users"].([]any)
	if len(users) != 2 {
		t.Errorf("users = %v, want admin and dev1", users)
	}
	for _, u := range users {
		if _, leaked := u.(map[string]any)["password_hash"]; leaked {
			t.Error("password hash is exposed in the users list")
		}
	}
}

func TestUsersAPI_databaseFailure(t *testing.T) {
	s := newTestServer(t)
	admin := s.login(t, "admin", "admin-pass")
	s.users.Err = context.DeadlineExceeded
	if code, _ := s.do(t, "GET", "/auth/users", admin, ""); code != http.StatusInternalServerError {
		t.Errorf("list with failing db = %d, want 500", code)
	}
	if code, _ := s.do(t, "POST", "/auth/login", "", `{"username":"dev1","password":"dev-pass"}`); code != http.StatusInternalServerError {
		t.Errorf("login with failing db = %d, want 500 (not 401)", code)
	}
}

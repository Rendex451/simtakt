package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/auth/authtest"

	"github.com/golang-jwt/jwt/v5"
)

const secret = "test-jwt-secret"

func newService(t *testing.T) (*Service, *authtest.MemUsers) {
	t.Helper()
	users := authtest.NewMemUsers()
	s, err := New(context.Background(), users, "admin-pass", secret)
	if err != nil {
		t.Fatal(err)
	}
	return s, users
}

func TestNew(t *testing.T) {
	ctx := context.Background()

	users := authtest.NewMemUsers()
	if _, err := New(ctx, users, "admin-pass", secret); err != nil {
		t.Fatal(err)
	}
	u, err := users.Get(ctx, BuiltinAdmin)
	if err != nil || u.Role != RoleAdmin || u.Env != EnvProd {
		t.Errorf("built-in admin = %+v, %v; want role admin, env prod", u, err)
	}

	users = authtest.NewMemUsers()
	if _, err := New(ctx, users, "", secret); err != nil {
		t.Fatal(err)
	}
	if _, err := users.Get(ctx, BuiltinAdmin); !errors.Is(err, repository.ErrUserNotFound) {
		t.Errorf("empty ADMIN_PASSWORD created admin: %v", err)
	}

	if _, err := New(ctx, authtest.NewMemUsers(), strings.Repeat("x", 73), secret); err == nil {
		t.Error("password longer than bcrypt's 72 bytes was accepted")
	}
	if _, err := New(ctx, authtest.NewMemUsers(), "admin-pass", ""); err == nil {
		t.Error("empty jwt secret was accepted")
	}
}

func TestNew_emptyPasswordKeepsExistingAdmin(t *testing.T) {
	ctx := context.Background()
	users := authtest.NewMemUsers()
	if _, err := New(ctx, users, "first", secret); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, users, "", secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, BuiltinAdmin, "first"); err != nil {
		t.Errorf("admin password changed by an empty ADMIN_PASSWORD: %v", err)
	}
}

func TestAuthenticate(t *testing.T) {
	s, users := newService(t)
	ctx := context.Background()

	tests := []struct {
		name, user, pass string
		wantErr          error
	}{
		{"valid", BuiltinAdmin, "admin-pass", nil},
		{"wrong password", BuiltinAdmin, "nope", ErrInvalidCredentials},
		{"unknown user", "ghost", "admin-pass", ErrInvalidCredentials},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.Authenticate(ctx, tt.user, tt.pass)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Authenticate() error = %v, want %v", err, tt.wantErr)
			}
		})
	}

	users.Err = errors.New("db down")
	if _, err := s.Authenticate(ctx, BuiltinAdmin, "admin-pass"); err == nil || errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("database failure reported as %v, want a distinct error", err)
	}
}

func TestTokens(t *testing.T) {
	s, _ := newService(t)
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	token, err := s.GenerateToken(&repository.User{Username: "dev1", Role: RoleDeveloper, Env: EnvDev})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.ValidateToken(token)
	if err != nil {
		t.Fatal(err)
	}
	if c.Username != "dev1" || c.Role != RoleDeveloper || c.Env != EnvDev || c.IsAdmin() {
		t.Errorf("claims = %+v", c)
	}

	other, err := New(context.Background(), authtest.NewMemUsers(), "", "another-secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ValidateToken(token); err == nil {
		t.Error("token signed with another secret was accepted")
	}

	parts := strings.Split(token, ".")
	tampered := parts[0] + "." + parts[1] + "x." + parts[2]
	if _, err := s.ValidateToken(tampered); err == nil {
		t.Error("tampered token was accepted")
	}

	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, Claims{Username: "x", Role: RoleAdmin}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if _, err := s.ValidateToken(none); err == nil {
		t.Error("unsigned token was accepted")
	}

	now = now.Add(TokenTTL + time.Second)
	if _, err := s.ValidateToken(token); err == nil {
		t.Error("expired token was accepted")
	}
}

func TestCreateUser(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()

	tests := []struct {
		name                  string
		user, pass, role, env string
		wantErr               error
	}{
		{"developer in dev", "dev1", "pw", RoleDeveloper, EnvDev, nil},
		{"duplicate", "dev1", "pw", RoleDeveloper, EnvDev, repository.ErrUserExists},
		{"empty username", "", "pw", RoleDeveloper, EnvDev, ErrEmptyField},
		{"empty password", "dev2", "", RoleDeveloper, EnvDev, ErrEmptyField},
		{"unknown role", "dev3", "pw", "operator", EnvDev, ErrInvalidRole},
		{"empty env", "dev4", "pw", RoleDeveloper, "", ErrInvalidEnv},
		{"unknown env", "dev5", "pw", RoleDeveloper, "staging", ErrInvalidEnv},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.CreateUser(ctx, tt.user, tt.pass, tt.role, tt.env)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("CreateUser() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
	if _, err := s.Authenticate(ctx, "dev1", "pw"); err != nil {
		t.Errorf("created user cannot log in: %v", err)
	}
}

func TestUpdatePassword(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	if err := s.CreateUser(ctx, "dev1", "old", RoleDeveloper, EnvDev); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePassword(ctx, "dev1", "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, "dev1", "new"); err != nil {
		t.Errorf("new password rejected: %v", err)
	}
	if _, err := s.Authenticate(ctx, "dev1", "old"); err == nil {
		t.Error("old password still accepted")
	}
	if err := s.UpdatePassword(ctx, "dev1", ""); !errors.Is(err, ErrEmptyField) {
		t.Errorf("empty password error = %v", err)
	}
	if err := s.UpdatePassword(ctx, "ghost", "x"); !errors.Is(err, repository.ErrUserNotFound) {
		t.Errorf("unknown user error = %v", err)
	}
}

func TestDeleteUser(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	if err := s.CreateUser(ctx, "dev1", "pw", RoleDeveloper, EnvDev); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, "dev1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, "dev1"); !errors.Is(err, repository.ErrUserNotFound) {
		t.Errorf("second delete error = %v, want ErrUserNotFound", err)
	}
	if err := s.DeleteUser(ctx, BuiltinAdmin); !errors.Is(err, ErrCannotDeleteBuiltinAdmin) {
		t.Errorf("delete admin error = %v", err)
	}
}

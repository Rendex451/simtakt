package repository

import (
	"context"
	"errors"
	"os"
	"testing"
)

func testUsers(t *testing.T) *Users {
	t.Helper()
	dsn := os.Getenv("DATABASE_TEST_DSN")
	if dsn == "" {
		t.Skip("set DATABASE_TEST_DSN to run database tests")
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	clean := func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE username LIKE 'test-%'`) }
	clean()
	t.Cleanup(clean)
	return NewUsers(pool)
}

func TestUsers(t *testing.T) {
	r := testUsers(t)
	ctx := context.Background()

	if err := r.Create(ctx, "test-dev", "hash1", "developer", "dev"); err != nil {
		t.Fatal(err)
	}
	if err := r.Create(ctx, "test-dev", "hash1", "developer", "dev"); !errors.Is(err, ErrUserExists) {
		t.Errorf("duplicate create error = %v, want ErrUserExists", err)
	}
	u, err := r.Get(ctx, "test-dev")
	if err != nil || u.PasswordHash != "hash1" || u.Role != "developer" || u.Env != "dev" || u.CreatedAt.IsZero() {
		t.Errorf("Get = %+v, %v", u, err)
	}
	if _, err := r.Get(ctx, "test-ghost"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("Get unknown error = %v, want ErrUserNotFound", err)
	}

	if err := r.UpdatePassword(ctx, "test-dev", "hash2"); err != nil {
		t.Fatal(err)
	}
	if u, _ := r.Get(ctx, "test-dev"); u.PasswordHash != "hash2" {
		t.Errorf("password hash = %q after update, want hash2", u.PasswordHash)
	}
	if err := r.UpdatePassword(ctx, "test-ghost", "x"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("UpdatePassword unknown error = %v, want ErrUserNotFound", err)
	}

	if err := r.UpsertAdmin(ctx, "test-admin", "a1"); err != nil {
		t.Fatal(err)
	}
	if err := r.UpsertAdmin(ctx, "test-admin", "a2"); err != nil {
		t.Fatal(err)
	}
	if u, _ := r.Get(ctx, "test-admin"); u.PasswordHash != "a2" || u.Role != "admin" || u.Env != "prod" {
		t.Errorf("admin = %+v, want role admin, env prod, hash a2", u)
	}

	all, err := r.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, u := range all {
		if u.Username == "test-dev" || u.Username == "test-admin" {
			found++
		}
	}
	if found != 2 {
		t.Errorf("List found %d of 2 test users", found)
	}

	if err := r.Delete(ctx, "test-dev"); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, "test-dev"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("second delete error = %v, want ErrUserNotFound", err)
	}
}

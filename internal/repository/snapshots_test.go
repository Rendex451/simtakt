package repository

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"
)

func testSnapshots(t *testing.T) *Snapshots {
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
	clean := func() { _, _ = pool.Exec(context.Background(), `DELETE FROM snapshots WHERE id LIKE 'test-%'`) }
	clean()
	t.Cleanup(clean)
	return NewSnapshots(pool)
}

func TestSnapshots(t *testing.T) {
	r := testSnapshots(t)
	ctx := context.Background()
	created := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	want := Snapshot{
		ID: "test-b", InstanceID: "a1b2c3d4", Name: "v1-baseline", Description: "before reward refactor",
		Owner: "dubrovin_d", Env: "dev", HasScene: true, IsaacVersion: "5.1.0",
		Image: "nvcr.io/nvidia/isaac-sim:5.1.0", Assets: []string{"g1_29dof/", "warehouse/"}, S3Prefix: "snapshots/test-b/", SizeBytes: 1 << 20, CreatedAt: created,
	}
	if err := r.Create(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := r.Create(ctx, want); !errors.Is(err, ErrSnapshotExists) {
		t.Errorf("duplicate create error = %v, want ErrSnapshotExists", err)
	}
	if err := r.Create(ctx, Snapshot{ID: "test-a", InstanceID: "a1b2c3d4", Owner: "dev1", Env: "dev", S3Prefix: "snapshots/test-a/"}); err != nil {
		t.Fatal(err)
	}

	got, err := r.Get(ctx, "test-b")
	if err != nil {
		t.Fatal(err)
	}
	got.CreatedAt = got.CreatedAt.UTC()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Get = %+v, want %+v", got, want)
	}
	if _, err := r.Get(ctx, "test-missing"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Errorf("Get(missing) error = %v, want ErrSnapshotNotFound", err)
	}

	list, err := r.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range list {
		if len(s.ID) > 5 && s.ID[:5] == "test-" {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) != 2 || ids[0] != "test-a" || ids[1] != "test-b" {
		t.Errorf("List ids = %v, want [test-a test-b]", ids)
	}
	if a, _ := r.Get(ctx, "test-a"); a.CreatedAt.IsZero() || a.HasScene || a.Assets != nil {
		t.Errorf("snapshot with defaults = %+v", a)
	}

	if err := r.Delete(ctx, "test-b"); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, "test-b"); err != nil {
		t.Errorf("second delete = %v, want nil", err)
	}
	if _, err := r.Get(ctx, "test-b"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Errorf("Get after delete error = %v", err)
	}
}

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProjectVersionAndPlaybackPersistence(t *testing.T) {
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
	id := fmt.Sprintf("%032x", time.Now().UnixNano())
	p := Project{ID: id, Name: "cartpole", Owner: "alice", CreatedAt: time.Now().UTC()}
	r := NewProjects(pool)
	if err := r.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM playbacks WHERE job_id=$1`, id[len(id)-8:])
		_, _ = pool.Exec(ctx, `DELETE FROM jobs WHERE id=$1`, id[len(id)-8:])
		_, _ = pool.Exec(ctx, `DELETE FROM project_versions WHERE project_id=$1`, id)
		_, _ = pool.Exec(ctx, `DELETE FROM projects WHERE id=$1`, id)
	})
	v := ProjectVersion{ID: id + "v", ProjectID: id, CodeSHA256: strings.Repeat("a", 64), Manifest: json.RawMessage(`{"schema_version":1}`), InputSnapshot: id, Inputs: json.RawMessage(`[]`), CreatedAt: p.CreatedAt}
	if err := r.AddVersion(ctx, v); err != nil {
		t.Fatal(err)
	}
	if err := r.AddVersion(ctx, v); err == nil {
		t.Fatal("version overwritten")
	}
	got, err := r.Version(ctx, v.ID)
	if err != nil || got.ProjectID != p.ID || got.CodeSHA256 != v.CodeSHA256 {
		t.Fatalf("%+v %v", got, err)
	}
	j := Job{ID: id[len(id)-8:], Name: "train", Owner: p.Owner, Env: "dev", Image: "lab", CodeSHA256: v.CodeSHA256, Command: []string{"python", "train.py"}, Node: "node", GPUUUID: "GPU-test", Status: "creating", CreatedAt: p.CreatedAt, K8sName: "job-" + id, GraceSeconds: 120, ProjectID: p.ID, ProjectVersion: v.ID, InputSnapshot: id, SecretRefs: map[string]SecretRef{"API_KEY": {Name: "project", Key: "api"}}}
	jobs := NewJobs(pool)
	if err := jobs.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	j.ImageID = "containerd://sha256:actual"
	if err := jobs.Save(ctx, j); err != nil {
		t.Fatal(err)
	}
	saved, err := jobs.Get(ctx, j.ID)
	if err != nil || saved.ProjectVersion != v.ID || saved.ImageID != j.ImageID || saved.SecretRefs["API_KEY"].Key != "api" {
		t.Fatalf("%+v %v", saved, err)
	}
	op := Playback{ID: id, JobID: j.ID, Owner: p.Owner, Status: "preparing", ProjectVersion: v.ID, InstanceID: "aabbccdd", CreatedAt: p.CreatedAt}
	if err := r.CreatePlayback(ctx, op); err != nil {
		t.Fatal(err)
	}
	op.Status = "starting"
	op.ScriptRunID = "aabb"
	if err := r.SavePlayback(ctx, op); err != nil {
		t.Fatal(err)
	}
	restored, err := NewProjects(pool).Playback(ctx, op.ID)
	if err != nil || restored.ScriptRunID != op.ScriptRunID || restored.InstanceID != op.InstanceID {
		t.Fatalf("%+v %v", restored, err)
	}
	all, err := r.Playbacks(ctx)
	if err != nil || len(all) == 0 {
		t.Fatal(err)
	}
	if _, err := r.Version(ctx, "missing"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatal(err)
	}
}

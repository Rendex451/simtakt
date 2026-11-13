package repository

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestJobsHistoryAndLifecycle(t *testing.T) {
	dsn := os.Getenv("DATABASE_TEST_DSN")
	if dsn == "" {
		t.Skip("set DATABASE_TEST_DSN to run database tests")
	}
	ctx := context.Background()
	pool, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const id = "f17e5001"
	_, _ = pool.Exec(ctx, `DELETE FROM jobs WHERE id=$1`, id)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM jobs WHERE id=$1`, id) })
	r := NewJobs(pool)
	j := Job{ID: id, Name: "history", Owner: "test", Env: "dev", Image: "lab", CodeSHA256: strings.Repeat("a", 64), Command: []string{"python", "train.py"}, Node: "node-a", GPUUUID: "GPU-a", GPUIndex: 2, Status: "creating", CreatedAt: time.Now().UTC().Truncate(time.Microsecond), K8sName: "aura-job-history-" + id, GraceSeconds: 120}
	if err := r.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	if err := r.Create(ctx, j); !errors.Is(err, ErrJobExists) {
		t.Fatal(err)
	}
	got, err := r.Get(ctx, id)
	if err != nil || got.GPUIndex != 2 || got.K8sName != j.K8sName || got.ArtifactsStatus != "pending" || got.EnvVars == nil || got.Assets == nil {
		t.Fatalf("get %+v %v", got, err)
	}
	code := int32(75)
	j.ExitCode = &code
	j.Status = "checkpointed"
	j.ArtifactsStatus = "ready"
	j.StopRequested = true
	j.PodName = "pod"
	j.PodUID = "pod-uid"
	j.JobUID = "job-uid"
	j.Finalized = true
	j.FinishedAt = &j.CreatedAt
	if err := r.Save(ctx, j); err != nil {
		t.Fatal(err)
	}
	got, err = r.Get(ctx, id)
	if err != nil || got.ExitCode == nil || *got.ExitCode != 75 || got.PodUID != "pod-uid" || !got.StopRequested {
		t.Fatalf("saved %+v %v", got, err)
	}
	pending, err := r.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pending {
		if p.ID == id {
			t.Fatal("finalized run reconciled without delete")
		}
	}
	j.DeleteRequested = true
	if err := r.Save(ctx, j); err != nil {
		t.Fatal(err)
	}
	pending, _ = r.Pending(ctx)
	found := false
	for _, p := range pending {
		found = found || p.ID == id
	}
	if !found {
		t.Fatal("delete intent missing")
	}
	j.ResourcesDeleted = true
	j.DeleteRequested = false
	if err := r.Save(ctx, j); err != nil {
		t.Fatal(err)
	}
	got, err = r.Get(ctx, id)
	if err != nil || got.Status != "checkpointed" || *got.ExitCode != 75 || !got.ResourcesDeleted {
		t.Fatal("history not retained")
	}
	if _, err := r.Get(ctx, "ffffffff"); !errors.Is(err, ErrJobNotFound) {
		t.Fatal(err)
	}
}

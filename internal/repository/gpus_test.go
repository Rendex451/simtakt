package repository

import (
	"context"
	"os"
	"testing"

	"aura-mngr/internal/gpu"
)

func testPool(t *testing.T) *GPUs {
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
	if _, err := pool.Exec(ctx, `DELETE FROM gpus WHERE node LIKE 'test-%'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM gpus WHERE node LIKE 'test-%'`) })
	return NewGPUs(pool, 4)
}

func gpusOf(t *testing.T, r *GPUs, node string) map[string]gpu.Record {
	t.Helper()
	all, err := r.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]gpu.Record{}
	for _, g := range all {
		if g.Node == node {
			m[g.UUID] = g
		}
	}
	return m
}

func TestGPUs_ReplaceNode(t *testing.T) {
	r := testPool(t)
	ctx := context.Background()

	if err := r.ReplaceNode(ctx, "test-a", []gpu.Card{
		{Index: 0, UUID: "GPU-test-1", Name: "A5000", MemoryTotalMB: 24564},
		{Index: 1, UUID: "GPU-test-2", Name: "A5000", MemoryTotalMB: 24564},
	}); err != nil {
		t.Fatal(err)
	}
	got := gpusOf(t, r, "test-a")
	if len(got) != 2 || got["GPU-test-1"].State != gpu.StateActive || got["GPU-test-1"].Slots != 4 {
		t.Fatalf("after first discovery: %+v", got)
	}

	// Карта 1 заменена новой на том же индексе, карта 2 переставлена на индекс 0.
	if err := r.ReplaceNode(ctx, "test-a", []gpu.Card{
		{Index: 0, UUID: "GPU-test-2", Name: "A5000", MemoryTotalMB: 24564},
		{Index: 1, UUID: "GPU-test-3", Name: "RTX 4090", MemoryTotalMB: 24564},
	}); err != nil {
		t.Fatal(err)
	}
	got = gpusOf(t, r, "test-a")
	if got["GPU-test-1"].State != gpu.StateMissing {
		t.Errorf("GPU-test-1 state = %s, want missing", got["GPU-test-1"].State)
	}
	if g := got["GPU-test-2"]; g.State != gpu.StateActive || g.Index != 0 {
		t.Errorf("GPU-test-2 = %+v, want active at index 0", g)
	}
	if g := got["GPU-test-3"]; g.State != gpu.StateActive || g.Index != 1 || g.Name != "RTX 4090" {
		t.Errorf("GPU-test-3 = %+v, want active at index 1", g)
	}

	// Карта переехала на другую ноду.
	if err := r.ReplaceNode(ctx, "test-b", []gpu.Card{{Index: 0, UUID: "GPU-test-3", Name: "RTX 4090", MemoryTotalMB: 24564}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := gpusOf(t, r, "test-a")["GPU-test-3"]; ok {
		t.Error("GPU-test-3 is still listed on test-a")
	}
	if g := gpusOf(t, r, "test-b")["GPU-test-3"]; g.State != gpu.StateActive {
		t.Errorf("GPU-test-3 on test-b = %+v, want active", g)
	}

	// Пустое обнаружение помечает все карты ноды пропавшими.
	if err := r.ReplaceNode(ctx, "test-a", nil); err != nil {
		t.Fatal(err)
	}
	for uuid, g := range gpusOf(t, r, "test-a") {
		if g.State != gpu.StateMissing {
			t.Errorf("%s state = %s after empty discovery, want missing", uuid, g.State)
		}
	}
}

func TestGPUs_ReplaceNodeKeepsSlots(t *testing.T) {
	r := testPool(t)
	ctx := context.Background()
	card := []gpu.Card{{Index: 0, UUID: "GPU-test-slots", Name: "A5000", MemoryTotalMB: 24564}}
	if err := r.ReplaceNode(ctx, "test-slots", card); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE gpus SET slots = 2 WHERE uuid = 'GPU-test-slots'`); err != nil {
		t.Fatal(err)
	}
	if err := NewGPUs(r.pool, 8).ReplaceNode(ctx, "test-slots", card); err != nil {
		t.Fatal(err)
	}
	if g := gpusOf(t, r, "test-slots")["GPU-test-slots"]; g.Slots != 2 {
		t.Errorf("slots = %d after rediscovery, want 2", g.Slots)
	}
}

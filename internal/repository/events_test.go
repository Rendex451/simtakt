package repository

import (
	"context"
	"os"
	"testing"
)

func TestEvents(t *testing.T) {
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
	_, _ = pool.Exec(ctx, `DELETE FROM events WHERE object_id = 'test-ev'`)
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM events WHERE object_id = 'test-ev'`) }()

	r := NewEvents(pool)
	if err := r.Record(ctx, Event{Kind: "instance", ObjectID: "test-ev", Type: "reserved", Node: "pc-6", GPUUUID: "GPU-a",
		Payload: map[string]any{"strategy": "least-loaded", "candidates": []string{"GPU-a", "GPU-b"}}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Record(ctx, Event{Kind: "instance", ObjectID: "test-ev", Type: "ready"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Record(ctx, Event{Kind: "elsewhere", ObjectID: "test-ev", Type: "x"}); err == nil {
		t.Error("event with an unknown kind was accepted")
	}

	evs, err := r.List(ctx, "instance", "test-ev")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Type != "reserved" || evs[1].Type != "ready" {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].GPUUUID != "GPU-a" || evs[0].Payload["strategy"] != "least-loaded" || len(evs[0].Payload["candidates"].([]any)) != 2 {
		t.Errorf("reserved event = %+v", evs[0])
	}
	if evs[1].Node != "" || evs[1].Time.IsZero() || len(evs[1].Payload) != 0 {
		t.Errorf("ready event = %+v", evs[1])
	}
}

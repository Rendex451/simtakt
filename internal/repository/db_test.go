package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadMigrations(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		want    []int
		wantErr string
	}{
		{
			name:  "sorted by version, not by name",
			files: map[string]string{"migrations/0010_b.sql": "B", "migrations/0002_a.sql": "A"},
			want:  []int{2, 10},
		},
		{
			name:    "missing number",
			files:   map[string]string{"migrations/init.sql": ""},
			wantErr: "must be named NNNN_name.sql",
		},
		{
			name:    "zero version",
			files:   map[string]string{"migrations/0000_init.sql": ""},
			wantErr: "must be named NNNN_name.sql",
		},
		{
			name:    "duplicate version",
			files:   map[string]string{"migrations/0001_a.sql": "", "migrations/001_b.sql": ""},
			wantErr: "share version 1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{}
			for p, body := range tt.files {
				fsys[p] = &fstest.MapFile{Data: []byte(body)}
			}
			ms, err := loadMigrations(fsys)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []int
			for _, m := range ms {
				got = append(got, m.version)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("versions = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("versions = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestEmbeddedMigrationsLoad(t *testing.T) {
	ms, err := loadMigrations(migrationsFS)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 || ms[0].version != 1 {
		t.Fatalf("embedded migrations = %+v, want to start at version 1", ms)
	}
}

// TestMigrate применяет миграции к настоящей БД дважды: второй запуск
// ничего не меняет. Нужна пустая тестовая база в DATABASE_TEST_DSN.
func TestMigrate(t *testing.T) {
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

	for i := 0; i < 2; i++ {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatalf("Migrate run %d: %v", i+1, err)
		}
	}
	for _, table := range []string{"users", "gpus", "snapshots", "jobs", "events"} {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("table %s does not exist after Migrate", table)
		}
	}

	// Индекс карты уникален среди активных карт, но не среди пропавших.
	if _, err := pool.Exec(ctx, `DELETE FROM gpus WHERE node = 'test-node'`); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO gpus (uuid, node, index, name, memory_total_mb, slots, state) VALUES ($1, 'test-node', 0, 'A5000', 24564, 4, $2)`
	if _, err := pool.Exec(ctx, insert, "GPU-old", "missing"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, insert, "GPU-new", "active"); err != nil {
		t.Errorf("active card at the index of a missing one: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, "GPU-dup", "active"); err == nil {
		t.Error("second active card at the same index was accepted")
	}
	_, _ = pool.Exec(ctx, `DELETE FROM gpus WHERE node = 'test-node'`)
}

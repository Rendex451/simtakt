package repository

import (
	"context"
	"fmt"
	"time"

	"aura-mngr/internal/gpu"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Состояния карты в учёте.
const (
	GPUActive  = "active"
	GPUMissing = "missing"
)

// GPU — строка таблицы gpus.
type GPU struct {
	UUID          string
	Node          string
	Index         int
	Name          string
	MemoryTotalMB int
	Slots         int
	State         string
	DiscoveredAt  time.Time
}

// GPUs — учёт карт в PostgreSQL.
type GPUs struct {
	pool *pgxpool.Pool
	// defaultSlots — число слотов новой карты (GPU_SLOTS). У известной
	// карты число слотов при повторном обнаружении не меняется.
	defaultSlots int
}

func NewGPUs(pool *pgxpool.Pool, defaultSlots int) *GPUs {
	return &GPUs{pool: pool, defaultSlots: defaultSlots}
}

// ReplaceNode сохраняет результат обнаружения карт ноды: найденные карты
// становятся активными, остальные карты ноды — пропавшими. Карта, найденная
// на другой ноде, переезжает на неё.
func (r *GPUs) ReplaceNode(ctx context.Context, node string, cards []gpu.Card) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// Сначала все карты ноды — в missing: индекс уникален среди активных
		// карт, и новая карта может занять индекс пропавшей.
		if _, err := tx.Exec(ctx, `UPDATE gpus SET state = $2 WHERE node = $1 AND state = $3`, node, GPUMissing, GPUActive); err != nil {
			return fmt.Errorf("failed to mark gpus of %s missing: %w", node, err)
		}
		for _, c := range cards {
			if _, err := tx.Exec(ctx, `
				INSERT INTO gpus (uuid, node, index, name, memory_total_mb, slots, state, discovered_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
				ON CONFLICT (uuid) DO UPDATE SET
					node = EXCLUDED.node, index = EXCLUDED.index, name = EXCLUDED.name,
					memory_total_mb = EXCLUDED.memory_total_mb, state = EXCLUDED.state,
					discovered_at = EXCLUDED.discovered_at`,
				c.UUID, node, c.Index, c.Name, c.MemoryTotalMB, r.defaultSlots, GPUActive); err != nil {
				return fmt.Errorf("failed to save gpu %s of %s: %w", c.UUID, node, err)
			}
		}
		return nil
	})
}

// List возвращает все карты, по нодам и индексам.
func (r *GPUs) List(ctx context.Context) ([]GPU, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT uuid, node, index, name, memory_total_mb, slots, state, discovered_at
		FROM gpus ORDER BY node, index, state`)
	if err != nil {
		return nil, fmt.Errorf("failed to list gpus: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (GPU, error) {
		var g GPU
		err := row.Scan(&g.UUID, &g.Node, &g.Index, &g.Name, &g.MemoryTotalMB, &g.Slots, &g.State, &g.DiscoveredAt)
		return g, err
	})
}

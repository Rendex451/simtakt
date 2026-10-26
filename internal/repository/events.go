package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Event — запись журнала событий: для отладки и как трассы экспериментов.
type Event struct {
	Time     time.Time
	Kind     string // instance, job, gpu, snapshot
	ObjectID string
	Type     string // created, reserved, ready, stopped, failed, ...
	Node     string
	GPUUUID  string
	Payload  map[string]any
}

type Events struct {
	pool *pgxpool.Pool
}

func NewEvents(pool *pgxpool.Pool) *Events {
	return &Events{pool: pool}
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Record добавляет событие. Нулевое время — текущее время БД.
func (r *Events) Record(ctx context.Context, e Event) error {
	payload := e.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to encode event payload: %w", err)
	}
	var ts *time.Time
	if !e.Time.IsZero() {
		ts = &e.Time
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO events (ts, kind, object_id, type, node, gpu_uuid, payload)
		VALUES (COALESCE($1, NOW()), $2, $3, $4, $5, $6, $7)`,
		ts, e.Kind, e.ObjectID, e.Type, nullable(e.Node), nullable(e.GPUUUID), body)
	if err != nil {
		return fmt.Errorf("failed to record %s event %s of %s: %w", e.Kind, e.Type, e.ObjectID, err)
	}
	return nil
}

// List возвращает события объекта по времени.
func (r *Events) List(ctx context.Context, kind, objectID string) ([]Event, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT ts, kind, object_id, type, COALESCE(node, ''), COALESCE(gpu_uuid, ''), payload
		FROM events WHERE kind = $1 AND object_id = $2 ORDER BY ts, id`, kind, objectID)
	if err != nil {
		return nil, fmt.Errorf("failed to list events: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		var e Event
		var body []byte
		if err := row.Scan(&e.Time, &e.Kind, &e.ObjectID, &e.Type, &e.Node, &e.GPUUUID, &body); err != nil {
			return e, err
		}
		return e, json.Unmarshal(body, &e.Payload)
	})
}

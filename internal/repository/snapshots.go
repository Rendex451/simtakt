package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrSnapshotNotFound = errors.New("snapshot not found")
	ErrSnapshotExists   = errors.New("snapshot already exists")
)

type Snapshot struct {
	ID           string
	InstanceID   string
	Name         string
	Description  string
	Owner        string
	Env          string
	HasScene     bool
	IsaacVersion string
	Image        string
	Assets       []string
	S3Prefix     string
	SizeBytes    int64
	CreatedAt    time.Time
}

// Snapshots — метаданные снапшотов; сами файлы лежат в S3.
type Snapshots struct {
	pool *pgxpool.Pool
}

func NewSnapshots(pool *pgxpool.Pool) *Snapshots {
	return &Snapshots{pool: pool}
}

const snapshotColumns = `id, instance_id, name, description, owner, env, has_scene, isaac_version, image, assets, s3_prefix, size_bytes, created_at`

func scanSnapshot(row pgx.Row) (Snapshot, error) {
	var (
		s      Snapshot
		assets []byte
	)
	err := row.Scan(&s.ID, &s.InstanceID, &s.Name, &s.Description, &s.Owner, &s.Env, &s.HasScene,
		&s.IsaacVersion, &s.Image, &assets, &s.S3Prefix, &s.SizeBytes, &s.CreatedAt)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(assets, &s.Assets); err != nil {
		return s, fmt.Errorf("failed to decode assets of snapshot %s: %w", s.ID, err)
	}
	if len(s.Assets) == 0 {
		s.Assets = nil
	}
	return s, nil
}

// Create добавляет снапшот. Нулевое CreatedAt — текущее время БД.
func (r *Snapshots) Create(ctx context.Context, s Snapshot) error {
	var ts *time.Time
	if !s.CreatedAt.IsZero() {
		ts = &s.CreatedAt
	}
	assets := s.Assets
	if assets == nil {
		assets = []string{}
	}
	body, err := json.Marshal(assets)
	if err != nil {
		return fmt.Errorf("failed to encode assets of snapshot %s: %w", s.ID, err)
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO snapshots (`+snapshotColumns+`)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, COALESCE($13, NOW()))`,
		s.ID, s.InstanceID, s.Name, s.Description, s.Owner, s.Env, s.HasScene,
		s.IsaacVersion, s.Image, body, s.S3Prefix, s.SizeBytes, ts)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
		return fmt.Errorf("%w: %s", ErrSnapshotExists, s.ID)
	}
	if err != nil {
		return fmt.Errorf("failed to create snapshot %s: %w", s.ID, err)
	}
	return nil
}

func (r *Snapshots) Get(ctx context.Context, id string) (Snapshot, error) {
	s, err := scanSnapshot(r.pool.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM snapshots WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, fmt.Errorf("%w: %s", ErrSnapshotNotFound, id)
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("failed to get snapshot %s: %w", id, err)
	}
	return s, nil
}

// List возвращает снапшоты в порядке id.
func (r *Snapshots) List(ctx context.Context) ([]Snapshot, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+snapshotColumns+` FROM snapshots ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("failed to list snapshots: %w", err)
	}
	defer rows.Close()
	out := []Snapshot{}
	for rows.Next() {
		s, err := scanSnapshot(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan snapshot: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list snapshots: %w", err)
	}
	return out, nil
}

// Delete удаляет снапшот; отсутствие снапшота не ошибка.
func (r *Snapshots) Delete(ctx context.Context, id string) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM snapshots WHERE id = $1`, id); err != nil {
		return fmt.Errorf("failed to delete snapshot %s: %w", id, err)
	}
	return nil
}

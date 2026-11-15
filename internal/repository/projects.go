package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrProjectNotFound = errors.New("project data not found")

type Project struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Owner     string    `json:"owner"`
	CreatedAt time.Time `json:"created_at"`
}

type ProjectVersion struct {
	ID            string          `json:"id"`
	ProjectID     string          `json:"project_id"`
	CodeSHA256    string          `json:"code_sha256"`
	Manifest      json.RawMessage `json:"manifest"`
	InputSnapshot string          `json:"input_snapshot"`
	Inputs        json.RawMessage `json:"inputs"`
	CreatedAt     time.Time       `json:"created_at"`
}

type Playback struct {
	ID               string    `json:"id"`
	JobID            string    `json:"job_id"`
	ProjectVersion   string    `json:"project_version"`
	Checkpoint       string    `json:"checkpoint"`
	InstanceID       string    `json:"instance_id"`
	KeepInstance     bool      `json:"keep_instance"`
	CreatedInstance  bool      `json:"created_instance"`
	Owner            string    `json:"owner"`
	Status           string    `json:"status"`
	Reason           string    `json:"reason"`
	InstanceRestarts int32     `json:"instance_restarts"`
	ScriptRunID      string    `json:"script_run_id"`
	CreatedAt        time.Time `json:"created_at"`
}

type Projects struct{ pool *pgxpool.Pool }

func NewProjects(pool *pgxpool.Pool) *Projects { return &Projects{pool: pool} }

func (r *Projects) Create(ctx context.Context, p Project) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO projects(id,name,owner,created_at) VALUES ($1,$2,$3,$4)`, p.ID, p.Name, p.Owner, p.CreatedAt)
	return err
}
func (r *Projects) Get(ctx context.Context, id string) (Project, error) {
	var p Project
	err := r.pool.QueryRow(ctx, `SELECT id,name,owner,created_at FROM projects WHERE id=$1`, id).Scan(&p.ID, &p.Name, &p.Owner, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrProjectNotFound
	}
	return p, err
}
func (r *Projects) List(ctx context.Context) ([]Project, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,name,owner,created_at FROM projects ORDER BY created_at DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Owner, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func (r *Projects) AddVersion(ctx context.Context, v ProjectVersion) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO project_versions(id,project_id,code_sha256,manifest,input_snapshot,inputs,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`, v.ID, v.ProjectID, v.CodeSHA256, v.Manifest, v.InputSnapshot, v.Inputs, v.CreatedAt)
	return err
}
func scanVersion(row pgx.Row) (ProjectVersion, error) {
	var v ProjectVersion
	err := row.Scan(&v.ID, &v.ProjectID, &v.CodeSHA256, &v.Manifest, &v.InputSnapshot, &v.Inputs, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrProjectNotFound
	}
	return v, err
}
func (r *Projects) Version(ctx context.Context, id string) (ProjectVersion, error) {
	return scanVersion(r.pool.QueryRow(ctx, `SELECT id,project_id,code_sha256,manifest,input_snapshot,inputs,created_at FROM project_versions WHERE id=$1`, id))
}
func (r *Projects) Versions(ctx context.Context, id string) ([]ProjectVersion, error) {
	rows, err := r.pool.Query(ctx, `SELECT id,project_id,code_sha256,manifest,input_snapshot,inputs,created_at FROM project_versions WHERE project_id=$1 ORDER BY created_at DESC,id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectVersion{}
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (r *Projects) CreatePlayback(ctx context.Context, p Playback) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `INSERT INTO playbacks(id,job_id,owner,status,payload,created_at) VALUES ($1,$2,$3,$4,$5,$6)`, p.ID, p.JobID, p.Owner, p.Status, b, p.CreatedAt)
	return err
}
func (r *Projects) SavePlayback(ctx context.Context, p Playback) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tag, err := r.pool.Exec(ctx, `UPDATE playbacks SET status=$2,payload=$3 WHERE id=$1`, p.ID, p.Status, b)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrProjectNotFound
	}
	return err
}
func (r *Projects) Playback(ctx context.Context, id string) (Playback, error) {
	var p Playback
	var b []byte
	err := r.pool.QueryRow(ctx, `SELECT payload FROM playbacks WHERE id=$1`, id).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrProjectNotFound
	}
	if err != nil {
		return p, err
	}
	err = json.Unmarshal(b, &p)
	return p, err
}
func (r *Projects) Playbacks(ctx context.Context) ([]Playback, error) {
	rows, err := r.pool.Query(ctx, `SELECT payload FROM playbacks ORDER BY created_at DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Playback{}
	for rows.Next() {
		var b []byte
		var p Playback
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

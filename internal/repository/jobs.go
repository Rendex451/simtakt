package repository

import (
	"aura-mngr/internal/k8s/podspec"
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
	ErrJobNotFound = errors.New("job not found")
	ErrJobExists   = errors.New("job already exists")
)

// Job хранит спецификацию запуска, его историю и намерения операций.
type SecretRef = podspec.SecretRef

type Job struct {
	SecretRefs       map[string]SecretRef `json:"secret_refs"`
	ProjectID        string               `json:"project_id"`
	ProjectVersion   string               `json:"project_version"`
	InputSnapshot    string               `json:"input_snapshot"`
	ImageID          string               `json:"image_id"`
	ID               string               `json:"id"`
	Name             string               `json:"name"`
	Owner            string               `json:"owner"`
	Env              string               `json:"env"`
	Image            string               `json:"image"`
	CodeSHA256       string               `json:"code_sha256"`
	Command          []string             `json:"command"`
	EnvVars          map[string]string    `json:"env_vars"`
	Assets           []string             `json:"assets"`
	Datasets         []string             `json:"datasets"`
	ResumeFrom       string               `json:"resume_from"`
	Node             string               `json:"node_id"`
	GPUUUID          string               `json:"gpu_uuid"`
	GPUIndex         int                  `json:"-"`
	Status           string               `json:"status"`
	ExitCode         *int32               `json:"exit_code"`
	OOMKilled        bool                 `json:"oom_killed"`
	CreatedAt        time.Time            `json:"created_at"`
	StartedAt        *time.Time           `json:"started_at"`
	FinishedAt       *time.Time           `json:"finished_at"`
	Reason           string               `json:"reason"`
	ArtifactsStatus  string               `json:"artifacts_status"`
	ArtifactsReason  string               `json:"artifacts_reason"`
	StopRequested    bool                 `json:"stop_requested"`
	GraceSeconds     int64                `json:"stop_grace_seconds"`
	ResourcesDeleted bool                 `json:"resources_deleted"`
	K8sName          string               `json:"-"`
	JobUID           string               `json:"-"`
	PodName          string               `json:"-"`
	PodUID           string               `json:"-"`
	Submitted        bool                 `json:"-"`
	DeleteRequested  bool                 `json:"-"`
	Finalized        bool                 `json:"-"`
}

type Jobs struct{ pool *pgxpool.Pool }

func NewJobs(pool *pgxpool.Pool) *Jobs { return &Jobs{pool: pool} }

const jobColumns = `id,name,owner,env,image,code_sha256,command,env_vars,assets,datasets,
COALESCE(resume_from,''),node,gpu_uuid,gpu_index,status,exit_code,oom_killed,created_at,started_at,finished_at,
k8s_name,job_uid,pod_name,pod_uid,submitted,stop_requested,stop_grace_seconds,delete_requested,
resources_deleted,finalized,reason,artifacts_status,artifacts_reason,COALESCE(project_id,''),COALESCE(project_version,''),input_snapshot,image_id,secret_refs`

func scanJob(row pgx.Row) (Job, error) {
	var j Job
	var command, env, assets, datasets []byte
	err := row.Scan(&j.ID, &j.Name, &j.Owner, &j.Env, &j.Image, &j.CodeSHA256, &command, &env, &assets, &datasets,
		&j.ResumeFrom, &j.Node, &j.GPUUUID, &j.GPUIndex, &j.Status, &j.ExitCode, &j.OOMKilled, &j.CreatedAt, &j.StartedAt, &j.FinishedAt,
		&j.K8sName, &j.JobUID, &j.PodName, &j.PodUID, &j.Submitted, &j.StopRequested, &j.GraceSeconds, &j.DeleteRequested,
		&j.ResourcesDeleted, &j.Finalized, &j.Reason, &j.ArtifactsStatus, &j.ArtifactsReason, &j.ProjectID, &j.ProjectVersion, &j.InputSnapshot, &j.ImageID, &j.SecretRefs)
	if err != nil {
		return j, err
	}
	for _, field := range []struct {
		body   []byte
		target any
	}{{command, &j.Command}, {env, &j.EnvVars}, {assets, &j.Assets}, {datasets, &j.Datasets}} {
		if err := json.Unmarshal(field.body, field.target); err != nil {
			return j, fmt.Errorf("decode job %s: %w", j.ID, err)
		}
	}
	return j, nil
}

func (r *Jobs) Create(ctx context.Context, j Job) error {
	secrets, err := json.Marshal(j.SecretRefs)
	if err != nil {
		return err
	}
	if j.SecretRefs == nil {
		secrets = []byte("{}")
	}
	command, err := json.Marshal(j.Command)
	if err != nil {
		return err
	}
	if j.EnvVars == nil {
		j.EnvVars = map[string]string{}
	}
	if j.Assets == nil {
		j.Assets = []string{}
	}
	if j.Datasets == nil {
		j.Datasets = []string{}
	}
	env, _ := json.Marshal(j.EnvVars)
	assets, _ := json.Marshal(j.Assets)
	datasets, _ := json.Marshal(j.Datasets)
	_, err = r.pool.Exec(ctx, `INSERT INTO jobs
		(id,name,owner,env,image,code_sha256,command,env_vars,assets,datasets,resume_from,node,gpu_uuid,gpu_index,status,created_at,k8s_name,stop_grace_seconds,project_id,project_version,input_snapshot,secret_refs)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)`,
		j.ID, j.Name, j.Owner, j.Env, j.Image, j.CodeSHA256, command, env, assets, datasets, nullable(j.ResumeFrom), j.Node, j.GPUUUID, j.GPUIndex, j.Status, j.CreatedAt, j.K8sName, j.GraceSeconds, nullable(j.ProjectID), nullable(j.ProjectVersion), j.InputSnapshot, secrets)
	if p, ok := errors.AsType[*pgconn.PgError](err); ok && p.Code == "23505" {
		return fmt.Errorf("%w: %s", ErrJobExists, j.ID)
	}
	return err
}

// Save изменяет только наблюдаемое состояние и намерения, сохраняя исходную спецификацию.
func (r *Jobs) Save(ctx context.Context, j Job) error {
	tag, err := r.pool.Exec(ctx, `UPDATE jobs SET status=$2,exit_code=$3,oom_killed=$4,started_at=$5,finished_at=$6,
		job_uid=$7,pod_name=$8,pod_uid=$9,submitted=$10,stop_requested=$11,stop_grace_seconds=$12,
		delete_requested=$13,resources_deleted=$14,finalized=$15,reason=$16,artifacts_status=$17,artifacts_reason=$18,image_id=$19 WHERE id=$1`,
		j.ID, j.Status, j.ExitCode, j.OOMKilled, j.StartedAt, j.FinishedAt, j.JobUID, j.PodName, j.PodUID, j.Submitted, j.StopRequested, j.GraceSeconds,
		j.DeleteRequested, j.ResourcesDeleted, j.Finalized, j.Reason, j.ArtifactsStatus, j.ArtifactsReason, j.ImageID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrJobNotFound
	}
	return err
}

func (r *Jobs) Get(ctx context.Context, id string) (Job, error) {
	j, err := scanJob(r.pool.QueryRow(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		err = fmt.Errorf("%w: %s", ErrJobNotFound, id)
	}
	return j, err
}

func (r *Jobs) list(ctx context.Context, where string) ([]Job, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+jobColumns+` FROM jobs `+where+` ORDER BY created_at DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (r *Jobs) List(ctx context.Context) ([]Job, error) { return r.list(ctx, "") }
func (r *Jobs) Pending(ctx context.Context) ([]Job, error) {
	return r.list(ctx, "WHERE NOT resources_deleted AND (NOT finalized OR delete_requested)")
}

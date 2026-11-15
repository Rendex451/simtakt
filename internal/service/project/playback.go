package project

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"aura-mngr/examples"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/job"
	"aura-mngr/internal/storage/s3"
	corev1 "k8s.io/api/core/v1"
)

type Sessions interface {
	Create(context.Context, instance.CreateRequest) (instance.Instance, error)
	Get(context.Context, string) (instance.Instance, error)
	Pod(string) (*corev1.Pod, error)
	Delete(context.Context, string, instance.Actor) error
	RunScript(context.Context, string, string, []byte, instance.Actor) (int, []byte, error)
	ScriptStatus(context.Context, string, string, instance.Actor) (int, []byte, error)
}
type Executor interface {
	Exec(context.Context, string, string, string, []string) error
}
type PlaybackService struct {
	projects   *Service
	sessions   Sessions
	executor   Executor
	simVersion string
	simImage   string
	mu         sync.Mutex
}

func NewPlayback(projects *Service, sessions Sessions, executor Executor, simVersion, simImage string) *PlaybackService {
	return &PlaybackService{projects: projects, sessions: sessions, executor: executor, simVersion: simVersion, simImage: simImage}
}

type PlaybackRequest struct {
	Checkpoint   string `json:"checkpoint"`
	InstanceID   string `json:"instance_id"`
	ReplaceScene bool   `json:"replace_scene"`
}
type PolicyManifest struct {
	ObservationNormalization string `json:"observation_normalization"`
	SchemaVersion            int    `json:"schema_version"`
	Adapter                  string `json:"adapter"`
	Task                     string `json:"task"`
	SimVersion               string `json:"sim_version"`
	Checkpoint               string `json:"checkpoint"`
	Policy                   string `json:"policy"`
	PolicySHA256             string `json:"policy_sha256"`
}

func readObject(ctx context.Context, store job.Store, bucket, key string, limit int64) ([]byte, error) {
	r, err := store.Get(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w: file %s exceeds limit", job.ErrInvalid, key)
	}
	return b, nil
}
func (s *PlaybackService) policy(ctx context.Context, j repository.Job, checkpoint string) ([]byte, error) {
	if err := s.projects.jobs.CheckArtifacts(ctx, j); err != nil {
		return nil, err
	}
	b, err := readObject(ctx, s.projects.store, s3.BucketRuns, j.ID+"/policy-manifest.json", 16384)
	if errors.Is(err, s3.ErrNotFound) {
		return nil, fmt.Errorf("%w: policy-manifest.json is missing; use a project training template that exports a policy", job.ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	var m PolicyManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%w: invalid policy manifest", job.ErrInvalid)
	}
	if m.SchemaVersion != 1 || m.ObservationNormalization != "none" || m.Adapter != CartpoleAdapter || m.Task != "Isaac-Cartpole-Direct-v0" || m.SimVersion != s.simVersion || m.Checkpoint != "model_final.pt" || m.Policy != "policy.json" {
		return nil, fmt.Errorf("%w: unsupported policy format or incompatible Isaac Sim version", job.ErrConflict)
	}
	if checkpoint != "" && checkpoint != m.Checkpoint {
		return nil, fmt.Errorf("%w: select model_final.pt for this adapter", job.ErrInvalid)
	}
	if o, err := s.projects.store.Head(ctx, s3.BucketRuns, j.ID+"/"+m.Checkpoint); err != nil {
		return nil, err
	} else if o.Size <= 0 {
		return nil, fmt.Errorf("%w: checkpoint is empty", job.ErrConflict)
	}
	policy, err := readObject(ctx, s.projects.store, s3.BucketRuns, j.ID+"/"+m.Policy, 1<<20)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(policy)
	if hex.EncodeToString(sum[:]) != m.PolicySHA256 {
		return nil, fmt.Errorf("%w: exported policy checksum mismatch", job.ErrConflict)
	}
	return policy, validatePolicy(policy)
}
func validatePolicy(b []byte) error {
	var p struct {
		ObservationNormalization string   `json:"observation_normalization"`
		Task                     string   `json:"task"`
		Activation               string   `json:"activation"`
		ObservationOrder         []string `json:"observation_order"`
		DT                       float64  `json:"dt"`
		Decimation               int      `json:"decimation"`
		ActionScale              float64  `json:"action_scale"`
		Layers                   []struct {
			Weight [][]float64 `json:"weight"`
			Bias   []float64   `json:"bias"`
		} `json:"layers"`
	}
	invalid := func() error { return fmt.Errorf("%w: invalid Cartpole actor", job.ErrInvalid) }
	if err := json.Unmarshal(b, &p); err != nil {
		return invalid()
	}
	if p.ObservationNormalization != "none" || p.Task != "Isaac-Cartpole-Direct-v0" || p.Activation != "elu" || !slices.Equal(p.ObservationOrder, []string{"pole_angle", "pole_velocity", "cart_position", "cart_velocity"}) || math.Abs(p.DT-1.0/120) > 1e-9 || p.Decimation != 2 || p.ActionScale != 100 || len(p.Layers) != 3 {
		return invalid()
	}
	width := 4
	for _, l := range p.Layers {
		if len(l.Weight) == 0 || len(l.Weight) > 512 || len(l.Weight) != len(l.Bias) {
			return invalid()
		}
		for _, row := range l.Weight {
			if len(row) != width {
				return invalid()
			}
		}
		width = len(l.Weight)
	}
	if width != 1 {
		return invalid()
	}
	return nil
}
func (s *PlaybackService) Create(ctx context.Context, id string, req PlaybackRequest, a job.Actor) (repository.Playback, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p repository.Playback
	j, err := s.projects.jobs.Get(ctx, id)
	if err != nil {
		return p, err
	}
	if j.Owner != a.Username && !a.Admin {
		return p, job.ErrForbidden
	}
	if j.ProjectVersion == "" {
		return p, fmt.Errorf("%w: playback requires a project version", job.ErrConflict)
	}
	v, err := s.projects.records.Version(ctx, j.ProjectVersion)
	if err != nil {
		return p, err
	}
	m, err := DecodeManifest(v.Manifest)
	if err != nil {
		return p, err
	}
	if m.PlaybackAdapter != CartpoleAdapter || m.SimVersion != s.simVersion {
		return p, fmt.Errorf("%w: incompatible project playback adapter", job.ErrConflict)
	}
	policy, err := s.policy(ctx, j, req.Checkpoint)
	if err != nil {
		return p, err
	}
	p = repository.Playback{ID: newID(), JobID: id, ProjectVersion: j.ProjectVersion, Checkpoint: "model_final.pt", Owner: a.Username, Status: "preparing", CreatedAt: time.Now().UTC(), InstanceID: req.InstanceID, CreatedInstance: req.InstanceID == ""}
	if p.CreatedInstance {
		p.InstanceID = newID()[:8]
	} else {
		if !req.ReplaceScene {
			return p, fmt.Errorf("%w: replace_scene must explicitly allow replacing the selected session scene", job.ErrInvalid)
		}
		if err := s.compatible(ctx, p.InstanceID, a, v); err != nil {
			return p, err
		}
	}
	all, err := s.projects.records.Playbacks(ctx)
	if err != nil {
		return p, err
	}
	for _, other := range all {
		if other.InstanceID == p.InstanceID && other.Status != "cancelled" && other.Status != "failed" {
			return p, fmt.Errorf("%w: this session already has a playback operation", job.ErrConflict)
		}
	}
	if err := s.projects.store.Put(ctx, s3.BucketCode, "policies/"+p.ID+".json", bytes.NewReader(policy), int64(len(policy))); err != nil {
		return p, err
	}
	return p, s.projects.records.CreatePlayback(ctx, p)
}
func (s *PlaybackService) compatible(ctx context.Context, id string, a job.Actor, v repository.ProjectVersion) error {
	i, err := s.sessions.Get(ctx, id)
	if err != nil {
		return err
	}
	if i.Owner != a.Username && !a.Admin {
		return job.ErrForbidden
	}
	if i.Status != instance.StatusReady {
		return fmt.Errorf("%w: session must be ready", job.ErrConflict)
	}
	p, err := s.sessions.Pod(id)
	if err != nil {
		return err
	}
	for _, c := range p.Spec.Containers {
		if c.Name == podspec.SessionContainer && c.Image != s.simImage {
			return fmt.Errorf("%w: session image is incompatible", job.ErrConflict)
		}
	}
	if p.Annotations["aura.dev/input-snapshot"] != v.InputSnapshot {
		return fmt.Errorf("%w: session must use the same pinned project inputs; select a new session", job.ErrConflict)
	}
	return nil
}
func (s *PlaybackService) Get(ctx context.Context, id string) (repository.Playback, error) {
	return s.projects.records.Playback(ctx, id)
}
func (s *PlaybackService) List(ctx context.Context) ([]repository.Playback, error) {
	return s.projects.records.Playbacks(ctx)
}
func (s *PlaybackService) Cancel(ctx context.Context, id string, keep bool, a job.Actor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if p.Owner != a.Username && !a.Admin {
		return job.ErrForbidden
	}
	if p.Status == "cancelled" || p.Status == "cancelling" {
		return nil
	}
	p.KeepInstance = keep
	p.Status = "cancelling"
	return s.projects.records.SavePlayback(ctx, p)
}
func (s *PlaybackService) Run(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		all, err := s.List(ctx)
		if err != nil {
			slog.Error("list playbacks", "error", err)
			continue
		}
		for _, p := range all {
			if p.Status == "failed" || p.Status == "cancelled" {
				continue
			}
			work, cancel := context.WithTimeout(ctx, 60*time.Second)
			s.mu.Lock()
			latest, err := s.Get(work, p.ID)
			if err == nil {
				err = s.reconcile(work, latest)
			}
			s.mu.Unlock()
			cancel()
			if err != nil {
				slog.Error("playback reconciliation", "playback_id", p.ID, "error", err)
			}
		}
	}
}
func (s *PlaybackService) reconcile(ctx context.Context, p repository.Playback) error {
	a := instance.Actor{Username: p.Owner, Admin: true}
	if p.Status == "cancelling" {
		if p.CreatedInstance && !p.KeepInstance {
			_, err := s.sessions.Get(ctx, p.InstanceID)
			if err == nil {
				return s.sessions.Delete(ctx, p.InstanceID, a)
			}
			if !errors.Is(err, instance.ErrNotFound) {
				return err
			}
		}
		if !p.CreatedInstance || p.KeepInstance {
			p.Reason = "Session retained. Manage it in Instances."
		}
		p.Status = "cancelled"
		return s.projects.records.SavePlayback(ctx, p)
	}
	if p.Status == "launching" && p.ScriptRunID == "" {
		return s.fail(ctx, p, "script submission was interrupted; inspect session logs and create a new playback")
	}
	i, err := s.sessions.Get(ctx, p.InstanceID)
	if errors.Is(err, instance.ErrNotFound) && p.Status == "preparing" && p.CreatedInstance {
		v, err := s.projects.records.Version(ctx, p.ProjectVersion)
		if err != nil {
			return err
		}
		m, err := DecodeManifest(v.Manifest)
		if err != nil {
			return err
		}
		i, err = s.sessions.Create(ctx, instance.CreateRequest{RequestedID: p.InstanceID, Name: "play-" + p.InstanceID, Env: "dev", Owner: p.Owner, Admin: true, Assets: m.Assets, InputSnapshot: v.InputSnapshot, ProjectVersion: v.ID})
		if err != nil {
			return s.fail(ctx, p, err.Error())
		}
		return nil
	} else if errors.Is(err, instance.ErrNotFound) {
		return s.fail(ctx, p, "playback session has been removed")
	}
	if err != nil {
		return err
	}
	if i.Status == instance.StatusFailed || i.Status == instance.StatusStopped {
		return s.fail(ctx, p, "session "+i.Status+": "+i.Reason)
	}
	if p.Status == "running" {
		if i.Restarts != p.InstanceRestarts {
			return s.fail(ctx, p, "session restarted; start a new playback operation")
		}
		return nil
	}
	if i.Status != instance.StatusReady {
		return nil
	}
	if p.Status == "starting" || p.Status == "launching" {
		code, b, err := s.sessions.ScriptStatus(ctx, p.InstanceID, p.ScriptRunID, a)
		if err != nil {
			return err
		}
		var result struct {
			Status string `json:"status"`
			Detail string `json:"detail"`
		}
		if code != 200 || json.Unmarshal(b, &result) != nil {
			return s.fail(ctx, p, "cannot read playback script state: "+string(b))
		}
		switch result.Status {
		case "failed":
			return s.fail(ctx, p, result.Detail)
		case "completed":
			p.Status = "running"
			return s.projects.records.SavePlayback(ctx, p)
		}
		return nil
	}
	pod, err := s.sessions.Pod(p.InstanceID)
	if err != nil {
		return err
	}
	directory := "/snapshots/playbacks/" + p.ID
	commands := [][]string{
		{"mkdir", "-p", directory},
		{"rclone", "copyto", "s3:code/policies/" + p.ID + ".json", directory + "/policy.json"},
	}
	for _, cmd := range commands {
		if err := s.executor.Exec(ctx, pod.Namespace, pod.Name, podspec.SyncContainer, cmd); err != nil {
			return err
		}
	}
	script, err := examples.Files.ReadFile("jobs/cartpole/play_in_sim.py")
	if err != nil {
		return err
	}
	filename, _ := json.Marshal(directory + "/policy.json")
	script = []byte(strings.Replace(string(script), "POLICY = None", "POLICY = json.loads(Path("+string(filename)+").read_text())", 1))
	p.Status = "launching"
	if err := s.projects.records.SavePlayback(ctx, p); err != nil {
		return err
	}
	code, b, err := s.sessions.RunScript(ctx, p.InstanceID, "cartpole_playback.py", script, a)
	if err != nil {
		return s.fail(ctx, p, err.Error())
	}
	var result struct {
		Status string `json:"status"`
		RunID  string `json:"run_id"`
		Detail string `json:"detail"`
	}
	if code != 200 || json.Unmarshal(b, &result) != nil || result.RunID == "" {
		return s.fail(ctx, p, "script launch failed: "+string(b))
	}
	if result.Status == "failed" {
		return s.fail(ctx, p, result.Detail)
	}
	p.InstanceRestarts = i.Restarts
	p.ScriptRunID = result.RunID
	p.Status = "starting"
	return s.projects.records.SavePlayback(ctx, p)
}
func (s *PlaybackService) fail(ctx context.Context, p repository.Playback, reason string) error {
	p.Status = "failed"
	p.Reason = reason
	return s.projects.records.SavePlayback(ctx, p)
}

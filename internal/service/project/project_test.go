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
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/job"
	"aura-mngr/internal/storage/s3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type memoryRecords struct {
	projects  map[string]repository.Project
	versions  map[string]repository.ProjectVersion
	playbacks map[string]repository.Playback
}

func newRecords() *memoryRecords {
	return &memoryRecords{map[string]repository.Project{}, map[string]repository.ProjectVersion{}, map[string]repository.Playback{}}
}
func (r *memoryRecords) Create(_ context.Context, p repository.Project) error {
	r.projects[p.ID] = p
	return nil
}
func (r *memoryRecords) Get(_ context.Context, id string) (repository.Project, error) {
	p, ok := r.projects[id]
	if !ok {
		return p, repository.ErrProjectNotFound
	}
	return p, nil
}
func (r *memoryRecords) List(context.Context) ([]repository.Project, error) {
	out := []repository.Project{}
	for _, p := range r.projects {
		out = append(out, p)
	}
	return out, nil
}
func (r *memoryRecords) AddVersion(_ context.Context, v repository.ProjectVersion) error {
	r.versions[v.ID] = v
	return nil
}
func (r *memoryRecords) Version(_ context.Context, id string) (repository.ProjectVersion, error) {
	v, ok := r.versions[id]
	if !ok {
		return v, repository.ErrProjectNotFound
	}
	return v, nil
}
func (r *memoryRecords) Versions(_ context.Context, id string) ([]repository.ProjectVersion, error) {
	out := []repository.ProjectVersion{}
	for _, v := range r.versions {
		if v.ProjectID == id {
			out = append(out, v)
		}
	}
	return out, nil
}
func (r *memoryRecords) CreatePlayback(_ context.Context, p repository.Playback) error {
	r.playbacks[p.ID] = p
	return nil
}
func (r *memoryRecords) SavePlayback(_ context.Context, p repository.Playback) error {
	r.playbacks[p.ID] = p
	return nil
}
func (r *memoryRecords) Playback(_ context.Context, id string) (repository.Playback, error) {
	p, ok := r.playbacks[id]
	if !ok {
		return p, repository.ErrProjectNotFound
	}
	return p, nil
}
func (r *memoryRecords) Playbacks(context.Context) ([]repository.Playback, error) {
	out := []repository.Playback{}
	for _, p := range r.playbacks {
		out = append(out, p)
	}
	return out, nil
}

type memoryStore map[string][]byte

func (s memoryStore) Put(_ context.Context, b, k string, r io.ReadSeeker, _ int64) error {
	data, err := io.ReadAll(r)
	s[b+"/"+k] = data
	return err
}
func (s memoryStore) Get(_ context.Context, b, k string) (io.ReadCloser, error) {
	v, ok := s[b+"/"+k]
	if !ok {
		return nil, s3.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(v)), nil
}
func (s memoryStore) Head(_ context.Context, b, k string) (s3.Object, error) {
	v, ok := s[b+"/"+k]
	if !ok {
		return s3.Object{}, s3.ErrNotFound
	}
	return s3.Object{Key: k, Size: int64(len(v)), ETag: fmt.Sprintf("%x", sha256.Sum256(v))}, nil
}
func (s memoryStore) List(ctx context.Context, b, prefix string) ([]s3.Object, error) {
	out := []s3.Object{}
	for key := range s {
		if strings.HasPrefix(key, b+"/"+prefix) {
			o, _ := s.Head(ctx, b, strings.TrimPrefix(key, b+"/"))
			out = append(out, o)
		}
	}
	return out, nil
}
func (s memoryStore) PresignGet(_ context.Context, b, k string, _ time.Duration) (string, time.Time, error) {
	return "http://store/" + b + "/" + k, time.Now().Add(time.Hour), nil
}
func (s memoryStore) Copy(ctx context.Context, b, k, db, dk, etag string) error {
	o, err := s.Head(ctx, b, k)
	if err != nil {
		return err
	}
	if o.ETag != etag {
		return errors.New("source changed")
	}
	s[db+"/"+dk] = bytes.Clone(s[b+"/"+k])
	return nil
}

type fakeTraining struct {
	validator      *job.Service
	last           job.CreateRequest
	jobs           map[string]repository.Job
	artifactsError error
}

func (f *fakeTraining) Validate(r job.CreateRequest, a job.Actor) error {
	return f.validator.Validate(r, a)
}
func (f *fakeTraining) Create(_ context.Context, r job.CreateRequest, a job.Actor) (repository.Job, error) {
	f.last = r
	j := repository.Job{ID: "deadbeef", Owner: a.Username, ProjectID: r.ProjectID, ProjectVersion: r.ProjectVersion, InputSnapshot: r.InputSnapshot, CodeSHA256: r.CodeSHA256, Status: job.Succeeded, ArtifactsStatus: job.ArtifactsReady}
	f.jobs[j.ID] = j
	return j, nil
}
func (f *fakeTraining) Get(_ context.Context, id string) (repository.Job, error) {
	j, ok := f.jobs[id]
	if !ok {
		return j, job.ErrNotFound
	}
	return j, nil
}
func (f *fakeTraining) Files(context.Context, string) ([]job.File, error)    { return nil, nil }
func (f *fakeTraining) CheckArtifacts(context.Context, repository.Job) error { return f.artifactsError }

func fixture(t *testing.T) (*Service, *memoryRecords, memoryStore, *fakeTraining, repository.Project) {
	t.Helper()
	r := newRecords()
	store := memoryStore{}
	jobs := &fakeTraining{validator: job.New(nil, nil, nil, nil, store, nil, job.Config{IsaacLabImage: "lab", RcloneImage: "rclone"}), jobs: map[string]repository.Job{}}
	s := New(r, store, jobs, "lab")
	p, err := s.Create(context.Background(), "cartpole", job.Actor{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	manifest, _, err := Template()
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range m.Assets {
		store["assets/"+prefix+"placeholder"] = []byte("asset")
	}
	store["assets/"+m.RequiredFiles[0]] = []byte("#usda 1.0\n")
	return s, r, store, jobs, p
}
func addTemplate(t *testing.T, s *Service, p repository.Project) repository.ProjectVersion {
	t.Helper()
	m, b, err := Template()
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.AddVersion(context.Background(), p.ID, m, bytes.NewReader(b), "", job.Actor{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func TestProjectVersionPinsCodeAndInputs(t *testing.T) {
	ctx := context.Background()
	s, r, store, jobs, p := fixture(t)
	v := addTemplate(t, s, p)
	if len(r.versions) != 1 || len(v.InputSnapshot) != 32 {
		t.Fatal(v)
	}
	m, err := DecodeManifest(v.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	key := m.RequiredFiles[0]
	store["assets/"+key] = []byte("changed")
	if string(store["code/inputs/"+v.InputSnapshot+"/"+key]) != "#usda 1.0\n" {
		t.Fatal("input snapshot changed")
	}
	_, err = s.Launch(ctx, p.ID, v.ID, job.CreateRequest{Name: "repeat"}, job.Actor{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if jobs.last.InputSnapshot != v.InputSnapshot || jobs.last.CodeSHA256 != v.CodeSHA256 || jobs.last.EnvVars["SEED"] != "42" {
		t.Fatal(jobs.last)
	}
	m.Seed = 123
	b, _ := json.Marshal(m)
	other, err := s.AddVersion(ctx, p.ID, b, nil, v.CodeSHA256, job.Actor{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	old, _ := DecodeManifest(r.versions[v.ID].Manifest)
	if old.Seed != 42 || other.ID == v.ID {
		t.Fatal("version was mutated")
	}
}
func TestVersionValidationAndArchiveManifest(t *testing.T) {
	s, r, store, _, p := fixture(t)
	ctx := context.Background()
	m, archive, _ := Template()
	_, err := s.AddVersion(ctx, p.ID, m, bytes.NewReader(archive), "", job.Actor{Username: "mallory"})
	if !errors.Is(err, job.ErrForbidden) {
		t.Fatal(err)
	}
	parsed, _ := ParseManifest(m)
	delete(store, "assets/"+parsed.RequiredFiles[0])
	_, err = s.AddVersion(ctx, p.ID, nil, bytes.NewReader(archive), "", job.Actor{Username: "alice"})
	if !errors.Is(err, asset.ErrNotFound) || len(r.versions) != 0 {
		t.Fatalf("publication accepted missing asset: %v", err)
	}
	store["assets/"+parsed.RequiredFiles[0]] = []byte("#usda 1.0\n")
	if _, err := s.AddVersion(ctx, p.ID, nil, bytes.NewReader(archive), "", job.Actor{Username: "alice"}); err != nil {
		t.Fatal(err)
	}
	parsed.Command = []string{"python", "missing.py"}
	bad, _ := json.Marshal(parsed)
	if _, err := s.AddVersion(ctx, p.ID, bad, bytes.NewReader(archive), "", job.Actor{Username: "alice"}); err == nil {
		t.Fatal("missing entrypoint accepted")
	}
}
func TestManifestValidation(t *testing.T) {
	yaml, _, _ := Template()
	tests := []struct {
		name string
		data []byte
	}{
		{"unknown field", append(bytes.Clone(yaml), []byte("unknown: value\n")...)},
		{"duplicate field", append(bytes.Clone(yaml), []byte("seed: 4\n")...)},
		{"multiple documents", append(bytes.Clone(yaml), []byte("---\nname: other\n")...)},
		{"traversal", bytes.Replace(yaml, []byte("datasets: []"), []byte("datasets: ['../private/']"), 1)},
		{"bad version", bytes.Replace(yaml, []byte("schema_version: 1"), []byte("schema_version: 9"), 1)},
		{"secret value", bytes.Replace(yaml, []byte("env_vars: {}"), []byte("env_vars: {API_TOKEN: secret}"), 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseManifest(tt.data); err == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
}
func TestUSDDependencies(t *testing.T) {
	s, _, store, _, p := fixture(t)
	m, archive, _ := Template()
	cfg, _ := ParseManifest(m)
	assetKey := cfg.RequiredFiles[0]
	sibling := strings.TrimSuffix(cfg.Assets[0], "Cartpole/") + "Shared/robot.usda"
	store["assets/"+assetKey] = []byte("#usda 1.0\n(references = @../Shared/robot.usda@)\n")
	store["assets/"+sibling] = []byte("#usda 1.0\n")
	v, err := s.AddVersion(context.Background(), p.ID, m, bytes.NewReader(archive), "", job.Actor{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store["code/inputs/"+v.InputSnapshot+"/"+sibling]; !ok {
		t.Fatal("dependency not pinned")
	}
	delete(store, "assets/"+sibling)
	if _, err := s.AddVersion(context.Background(), p.ID, m, bytes.NewReader(archive), "", job.Actor{Username: "alice"}); !errors.Is(err, asset.ErrNotFound) {
		t.Fatal(err)
	}
}

type fakeSessions struct {
	items                         map[string]instance.Instance
	pods                          map[string]*corev1.Pod
	creates, deletes, submissions int
	scriptStatus                  string
}

func (s *fakeSessions) Create(_ context.Context, r instance.CreateRequest) (instance.Instance, error) {
	s.creates++
	i := instance.Instance{ID: r.RequestedID, Name: r.Name, Owner: r.Owner, Status: instance.StatusCreating}
	s.items[i.ID] = i
	s.pods[i.ID] = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-" + i.ID, Namespace: "aura", Annotations: map[string]string{"aura.dev/input-snapshot": r.InputSnapshot}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: podspec.SessionContainer, Image: "sim"}}}}
	return i, nil
}
func (s *fakeSessions) Get(_ context.Context, id string) (instance.Instance, error) {
	i, ok := s.items[id]
	if !ok {
		return i, instance.ErrNotFound
	}
	return i, nil
}
func (s *fakeSessions) Pod(id string) (*corev1.Pod, error) {
	p, ok := s.pods[id]
	if !ok {
		return nil, instance.ErrNotFound
	}
	return p, nil
}
func (s *fakeSessions) Delete(_ context.Context, id string, _ instance.Actor) error {
	s.deletes++
	delete(s.items, id)
	delete(s.pods, id)
	return nil
}
func (s *fakeSessions) RunScript(_ context.Context, id, name string, b []byte, _ instance.Actor) (int, []byte, error) {
	s.submissions++
	if bytes.Contains(b, []byte("POLICY = None")) {
		return 400, []byte(`{"error":"missing policy file"}`), nil
	}
	return 200, []byte(`{"run_id":"0123456789abcdef","status":"running"}`), nil
}
func (s *fakeSessions) ScriptStatus(context.Context, string, string, instance.Actor) (int, []byte, error) {
	b, _ := json.Marshal(map[string]string{"status": s.scriptStatus})
	return 200, b, nil
}

type fakeExecutor struct{ calls int }

func (e *fakeExecutor) Exec(context.Context, string, string, string, []string) error {
	e.calls++
	return nil
}
func validPolicy() []byte {
	return []byte(`{"observation_normalization":"none","task":"Isaac-Cartpole-Direct-v0","activation":"elu","observation_order":["pole_angle","pole_velocity","cart_position","cart_velocity"],"dt":0.008333333333333333,"decimation":2,"action_scale":100,"layers":[{"weight":[[0,0,0,0]],"bias":[0]},{"weight":[[0]],"bias":[0]},{"weight":[[0]],"bias":[0]}]}`)
}
func TestPlaybackRecoveryAndCleanup(t *testing.T) {
	ctx := context.Background()
	s, r, store, jobs, p := fixture(t)
	v := addTemplate(t, s, p)
	j, err := s.Launch(ctx, p.ID, v.ID, job.CreateRequest{}, job.Actor{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	policy := validPolicy()
	sum := sha256.Sum256(policy)
	manifest, _ := json.Marshal(PolicyManifest{ObservationNormalization: "none", SchemaVersion: 1, Adapter: CartpoleAdapter, Task: "Isaac-Cartpole-Direct-v0", SimVersion: "5.1.0", Checkpoint: "model_final.pt", Policy: "policy.json", PolicySHA256: hex.EncodeToString(sum[:])})
	store["runs/"+j.ID+"/policy-manifest.json"] = manifest
	store["runs/"+j.ID+"/policy.json"] = policy
	store["runs/"+j.ID+"/model_final.pt"] = []byte("checkpoint")
	sessions := &fakeSessions{items: map[string]instance.Instance{}, pods: map[string]*corev1.Pod{}, scriptStatus: "completed"}
	executor := &fakeExecutor{}
	playback := NewPlayback(s, sessions, executor, "5.1.0", "sim")
	if _, err := playback.Create(ctx, j.ID, PlaybackRequest{}, job.Actor{Username: "mallory"}); !errors.Is(err, job.ErrForbidden) {
		t.Fatal(err)
	}
	jobs.artifactsError = job.ErrConflict
	if _, err := playback.Create(ctx, j.ID, PlaybackRequest{}, job.Actor{Username: "alice"}); !errors.Is(err, job.ErrConflict) {
		t.Fatal(err)
	}
	jobs.artifactsError = nil
	if _, err := NewPlayback(s, sessions, executor, "5.2.0", "sim").Create(ctx, j.ID, PlaybackRequest{}, job.Actor{Username: "alice"}); !errors.Is(err, job.ErrConflict) {
		t.Fatal(err)
	}
	if _, err := playback.Create(ctx, j.ID, PlaybackRequest{Checkpoint: "model_10.pt"}, job.Actor{Username: "alice"}); !errors.Is(err, job.ErrInvalid) {
		t.Fatal(err)
	}
	checkpoint := store["runs/"+j.ID+"/model_final.pt"]
	delete(store, "runs/"+j.ID+"/model_final.pt")
	if _, err := playback.Create(ctx, j.ID, PlaybackRequest{}, job.Actor{Username: "alice"}); !errors.Is(err, s3.ErrNotFound) {
		t.Fatal(err)
	}
	store["runs/"+j.ID+"/model_final.pt"] = checkpoint
	existing, err := sessions.Create(ctx, instance.CreateRequest{RequestedID: "ffeeaabb", Owner: "alice", InputSnapshot: v.InputSnapshot})
	if err != nil {
		t.Fatal(err)
	}
	existing.Status = instance.StatusReady
	sessions.items[existing.ID] = existing
	if _, err := playback.Create(ctx, j.ID, PlaybackRequest{InstanceID: existing.ID}, job.Actor{Username: "alice"}); !errors.Is(err, job.ErrInvalid) {
		t.Fatal(err)
	}
	selected, err := playback.Create(ctx, j.ID, PlaybackRequest{InstanceID: existing.ID, ReplaceScene: true}, job.Actor{Username: "alice"})
	if err != nil || selected.CreatedInstance {
		t.Fatalf("existing session: %+v %v", selected, err)
	}
	if err := playback.Cancel(ctx, selected.ID, false, job.Actor{Username: "alice"}); err != nil {
		t.Fatal(err)
	}
	if err := playback.reconcile(ctx, r.playbacks[selected.ID]); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Get(ctx, existing.ID); err != nil {
		t.Fatal("existing session removed")
	}
	sessions.creates = 0
	op, err := playback.Create(ctx, j.ID, PlaybackRequest{}, job.Actor{Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if err := playback.reconcile(ctx, op); err != nil {
		t.Fatal(err)
	}
	if sessions.creates != 1 {
		t.Fatal(sessions.creates)
	}
	// Новый worker использует сохранённый ID сессии.
	playback = NewPlayback(s, sessions, executor, "5.1.0", "sim")
	op = r.playbacks[op.ID]
	if err := playback.reconcile(ctx, op); err != nil {
		t.Fatal(err)
	}
	if sessions.creates != 1 {
		t.Fatal("duplicate session after restart")
	}
	i := sessions.items[op.InstanceID]
	i.Status = instance.StatusReady
	sessions.items[i.ID] = i
	if err := playback.reconcile(ctx, op); err != nil {
		t.Fatal(err)
	}
	op = r.playbacks[op.ID]
	if op.Status != "starting" || executor.calls != 2 || sessions.submissions != 1 {
		t.Fatalf("%+v", op)
	}
	if err := playback.reconcile(ctx, op); err != nil {
		t.Fatal(err)
	}
	if r.playbacks[op.ID].Status != "running" {
		t.Fatal(r.playbacks[op.ID])
	}
	if err := playback.Cancel(ctx, op.ID, false, job.Actor{Username: "mallory"}); !errors.Is(err, job.ErrForbidden) {
		t.Fatal(err)
	}
	if err := playback.Cancel(ctx, op.ID, false, job.Actor{Username: "alice"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := playback.reconcile(ctx, r.playbacks[op.ID]); err != nil {
			t.Fatal(err)
		}
	}
	if sessions.deletes != 1 || r.playbacks[op.ID].Status != "cancelled" {
		t.Fatal(r.playbacks[op.ID])
	}
	store["runs/"+j.ID+"/policy.json"] = []byte("changed")
	if _, err := playback.Create(ctx, j.ID, PlaybackRequest{}, job.Actor{Username: "alice"}); !errors.Is(err, job.ErrConflict) {
		t.Fatal(err)
	}
}
func TestPlaybackInterruptedSubmission(t *testing.T) {
	_, r, _, _, _ := fixture(t)
	s := &Service{records: r}
	p := repository.Playback{ID: "op", Status: "launching"}
	r.playbacks[p.ID] = p
	playback := NewPlayback(s, nil, nil, "5.1.0", "sim")
	if err := playback.reconcile(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if r.playbacks[p.ID].Status != "failed" {
		t.Fatal(r.playbacks[p.ID])
	}
}

func TestPlaybackReleaseKeepsSession(t *testing.T) {
	s, r, _, _, _ := fixture(t)
	sessions := &fakeSessions{items: map[string]instance.Instance{"aabbccdd": {ID: "aabbccdd", Owner: "alice", Status: instance.StatusReady}}, pods: map[string]*corev1.Pod{}}
	playback := NewPlayback(s, sessions, &fakeExecutor{}, "5.1.0", "sim")
	op := repository.Playback{ID: "op", Owner: "alice", InstanceID: "aabbccdd", CreatedInstance: true, Status: "running"}
	r.playbacks[op.ID] = op
	if err := playback.Cancel(context.Background(), op.ID, true, job.Actor{Username: "alice"}); err != nil {
		t.Fatal(err)
	}
	if err := playback.reconcile(context.Background(), r.playbacks[op.ID]); err != nil {
		t.Fatal(err)
	}
	if sessions.deletes != 0 || r.playbacks[op.ID].Status != "cancelled" || !r.playbacks[op.ID].KeepInstance {
		t.Fatal(r.playbacks[op.ID])
	}
}

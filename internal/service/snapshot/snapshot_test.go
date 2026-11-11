package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/storage/s3"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeInstances struct {
	inst      instance.Instance
	getErr    error
	pod       *corev1.Pod
	proxyCode int
	proxyBody string
	proxyErr  error
	exported  string
}

func (f *fakeInstances) Get(context.Context, string) (instance.Instance, error) {
	return f.inst, f.getErr
}
func (f *fakeInstances) Pod(id string) (*corev1.Pod, error) {
	if f.pod == nil {
		return nil, instance.ErrNotFound
	}
	return f.pod, nil
}
func (f *fakeInstances) Proxy(_ context.Context, _, _, path string, body []byte) (int, []byte, error) {
	if path == "/scene/export" {
		var req struct {
			ExportPath string `json:"export_path"`
		}
		_ = json.Unmarshal(body, &req)
		f.exported = req.ExportPath
	}
	return f.proxyCode, []byte(f.proxyBody), f.proxyErr
}

type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte // bucket/key
	headErr error
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) Put(_ context.Context, bucket, key string, body io.ReadSeeker, _ int64) error {
	b, _ := io.ReadAll(body)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[bucket+"/"+key] = b
	return nil
}
func (m *memStore) List(_ context.Context, bucket, prefix string) ([]s3.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []s3.Object
	for k, v := range m.objects {
		if key, ok := strings.CutPrefix(k, bucket+"/"); ok && strings.HasPrefix(key, prefix) {
			out = append(out, s3.Object{Key: key, Size: int64(len(v))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}
func (m *memStore) Delete(_ context.Context, bucket, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, bucket+"/"+key)
	return nil
}
func (m *memStore) Head(_ context.Context, bucket, key string) (s3.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.headErr != nil {
		return s3.Object{}, m.headErr
	}
	b, ok := m.objects[bucket+"/"+key]
	if !ok {
		return s3.Object{}, s3.ErrNotFound
	}
	return s3.Object{Key: key, Size: int64(len(b))}, nil
}
func (m *memStore) keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// fakeExec выгружает «сцену» в memStore, как rclone move в контейнере sync.
type fakeExec struct {
	store      *memStore
	pod        string
	cmd        []string
	err        error
	partial    bool // выгрузить часть и упасть
	skipUpload bool
}

func (f *fakeExec) Exec(ctx context.Context, _, pod, container string, cmd []string) error {
	f.pod, f.cmd = pod+"/"+container, cmd
	if !f.skipUpload && (f.err == nil || f.partial) {
		sid := strings.TrimPrefix(cmd[2], "/snapshots/")
		_ = f.store.Put(ctx, s3.BucketSnapshots, sid+"/scene.usd", strings.NewReader("#usda 1.0\n"), 10)
	}
	return f.err
}

type memRepo struct {
	mu        sync.Mutex
	rows      map[string]repository.Snapshot
	createErr error
}

func newMemRepo() *memRepo { return &memRepo{rows: map[string]repository.Snapshot{}} }

func (m *memRepo) Create(_ context.Context, s repository.Snapshot) error {
	if m.createErr != nil {
		return m.createErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[s.ID] = s
	return nil
}
func (m *memRepo) Get(_ context.Context, id string) (repository.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.rows[id]
	if !ok {
		return repository.Snapshot{}, repository.ErrSnapshotNotFound
	}
	return s, nil
}
func (m *memRepo) List(context.Context) ([]repository.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []repository.Snapshot
	for _, s := range m.rows {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (m *memRepo) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, id)
	return nil
}

type memEvents struct {
	mu    sync.Mutex
	types []string
}

func (m *memEvents) Record(_ context.Context, e repository.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.types = append(m.types, e.ObjectID+":"+e.Type)
	return nil
}

type fixture struct {
	inst   *fakeInstances
	exec   *fakeExec
	store  *memStore
	repo   *memRepo
	events *memEvents
	svc    *Service
}

func newFixture() *fixture {
	store := newMemStore()
	f := &fixture{
		inst: &fakeInstances{
			inst: instance.Instance{ID: "a1b2c3d4", Name: "warehouse", Env: "dev", Owner: "dev1", Node: "etu-pc-6", GPUUUID: "GPU-a"},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "aura-inst-warehouse-a1b2c3d4", Annotations: map[string]string{podspec.AnnotationAssets: `["g1_29dof/"]`}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: podspec.SessionContainer, Image: "nvcr.io/nvidia/isaac-sim:5.1.0"}}},
			},
			proxyCode: http.StatusOK, proxyBody: `{"status":"ok","path":"/snapshots/x/scene.usd"}`,
		},
		exec:   &fakeExec{store: store},
		store:  store,
		repo:   newMemRepo(),
		events: &memEvents{},
	}
	f.svc = New(f.inst, f.exec, f.store, f.repo, f.events, Config{Namespace: "aura", IsaacSimVersion: "5.1.0"})
	f.svc.newID = func() string { return "0123456789ab" }
	f.svc.now = func() time.Time { return time.Unix(1749600000, 0) }
	return f
}

var dev2 = instance.Actor{Username: "dev2"}

func TestCreate_withScene(t *testing.T) {
	f := newFixture()
	// Клиент закрыл соединение: снапшот всё равно доводится до конца.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	md, err := f.svc.Create(ctx, "a1b2c3d4", "v1-baseline", "before refactor", dev2)
	if err != nil {
		t.Fatal(err)
	}
	if f.inst.exported != "/snapshots/0123456789ab/scene.usd" {
		t.Errorf("export path = %q", f.inst.exported)
	}
	wantCmd := "rclone move /snapshots/0123456789ab s3:snapshots/0123456789ab --delete-empty-src-dirs"
	if strings.Join(f.exec.cmd, " ") != wantCmd || f.exec.pod != "aura-inst-warehouse-a1b2c3d4/sync" {
		t.Errorf("exec %s: %v, want sync container and %s", f.exec.pod, f.exec.cmd, wantCmd)
	}

	want := Metadata{
		SnapshotID: "0123456789ab", Name: "v1-baseline", Description: "before refactor", CreatedAt: 1749600000,
		HasScene: true, IsaacSimVersion: "5.1.0", Instance: InstanceMetadata{Env: "dev", ScriptPath: ScriptPath},
		InstanceID: "a1b2c3d4", Owner: "dev2", Image: "nvcr.io/nvidia/isaac-sim:5.1.0", Assets: []string{"g1_29dof/"}, SizeBytes: 10,
	}
	if !reflect.DeepEqual(md, want) {
		t.Errorf("Create = %+v, want %+v", md, want)
	}
	var cfg Metadata
	if err := json.Unmarshal(f.store.objects["snapshots/0123456789ab/config.json"], &cfg); err != nil || !reflect.DeepEqual(cfg, want) {
		t.Errorf("config.json = %+v, %v; want %+v", cfg, err, want)
	}
	got, err := f.svc.Get(context.Background(), "0123456789ab")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Get = %+v, %v; want %+v", got, err, want)
	}
	if r := f.repo.rows["0123456789ab"]; r.S3Prefix != "snapshots/0123456789ab/" {
		t.Errorf("s3 prefix = %q", r.S3Prefix)
	}
	if strings.Join(f.events.types, ",") != "0123456789ab:created" {
		t.Errorf("events = %v", f.events.types)
	}
}

// Неудачный экспорт даёт снапшот только с конфигурацией, как в v1.
func TestCreate_configOnly(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*fakeInstances)
	}{
		{"no stage", func(i *fakeInstances) { i.proxyBody = `{"status":"error","detail":"no stage loaded"}` }},
		{"http error", func(i *fakeInstances) { i.proxyCode = http.StatusInternalServerError }},
		{"unparsable", func(i *fakeInstances) { i.proxyBody = `not json` }},
		{"unreachable", func(i *fakeInstances) { i.proxyErr = instance.ErrUnreachable }},
		{"no pod ip", func(i *fakeInstances) { i.proxyErr = instance.ErrNoPodIP }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			tt.modify(f.inst)
			md, err := f.svc.Create(context.Background(), "a1b2c3d4", "s", "", dev2)
			if err != nil {
				t.Fatal(err)
			}
			if md.HasScene || f.exec.cmd != nil {
				t.Errorf("has_scene = %v, exec = %v; want a config-only snapshot without upload", md.HasScene, f.exec.cmd)
			}
			if keys := f.store.keys(); len(keys) != 1 || keys[0] != "snapshots/0123456789ab/config.json" {
				t.Errorf("s3 objects = %v, want only config.json", keys)
			}
			if _, ok := f.repo.rows["0123456789ab"]; !ok {
				t.Error("snapshot row is missing")
			}
		})
	}
}

func TestCreate_failures(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(*fixture)
		wantErr error
	}{
		{"instance not found", func(f *fixture) { f.inst.getErr = instance.ErrNotFound }, instance.ErrNotFound},
		{"instance without pod", func(f *fixture) { f.inst.pod = nil }, instance.ErrNotRunning},
		{"upload fails midway", func(f *fixture) { f.exec.err, f.exec.partial = errors.New("rclone: exit 1"), true }, nil},
		{"metadata write fails", func(f *fixture) { f.repo.createErr = errors.New("db is down") }, nil},
		{"upload reports success without scene", func(f *fixture) { f.exec.skipUpload = true }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			tt.modify(f)
			_, err := f.svc.Create(context.Background(), "a1b2c3d4", "s", "", dev2)
			if err == nil {
				t.Fatal("Create succeeded")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if keys := f.store.keys(); len(keys) != 0 {
				t.Errorf("s3 objects left after failure: %v", keys)
			}
			if len(f.repo.rows) != 0 {
				t.Errorf("rows left after failure: %v", f.repo.rows)
			}
		})
	}
}

func TestDelete(t *testing.T) {
	tests := []struct {
		name     string
		actor    instance.Actor
		sid      string
		wantErr  error
		wantGone bool
	}{
		{"owner", dev2, "0123456789ab", nil, true},
		{"admin", instance.Actor{Username: "admin", Admin: true}, "0123456789ab", nil, true},
		{"other user", instance.Actor{Username: "dev3"}, "0123456789ab", ErrForbidden, false},
		{"anonymous", instance.Actor{}, "0123456789ab", ErrForbidden, false},
		{"missing", dev2, "fedcba987654", nil, false},
		{"invalid id", dev2, "../x", ErrInvalidID, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			if _, err := f.svc.Create(context.Background(), "a1b2c3d4", "s", "", dev2); err != nil {
				t.Fatal(err)
			}
			err := f.svc.Delete(context.Background(), tt.sid, tt.actor)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			_, rowLeft := f.repo.rows["0123456789ab"]
			objsLeft := len(f.store.keys()) > 0
			if tt.wantGone == rowLeft || tt.wantGone == objsLeft {
				t.Errorf("row left %v, objects left %v; want gone %v", rowLeft, objsLeft, tt.wantGone)
			}
		})
	}
}

func TestGet_notFound(t *testing.T) {
	f := newFixture()
	for _, sid := range []string{"fedcba987654", "../x", ""} {
		if _, err := f.svc.Get(context.Background(), sid); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get(%q) error = %v, want ErrNotFound", sid, err)
		}
	}
}

func TestList(t *testing.T) {
	f := newFixture()
	if got, err := f.svc.List(context.Background()); err != nil || got == nil || len(got) != 0 {
		t.Errorf("List(empty) = %#v, %v; want an empty non-nil list", got, err)
	}
	for _, id := range []string{"bbbbbbbbbbbb", "aaaaaaaaaaaa"} {
		f.svc.newID = func() string { return id }
		if _, err := f.svc.Create(context.Background(), "a1b2c3d4", id, "", dev2); err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.svc.List(context.Background())
	if err != nil || len(got) != 2 || got[0].SnapshotID != "aaaaaaaaaaaa" || got[1].Name != "bbbbbbbbbbbb" {
		t.Errorf("List = %+v, %v", got, err)
	}
}

func TestResolver_Lookup(t *testing.T) {
	repo := newMemRepo()
	store := newMemStore()
	for _, r := range []repository.Snapshot{
		{ID: "same", Name: "a", Env: "prod", Assets: []string{"g1_29dof/"}, IsaacVersion: "5.1.0"},
		{ID: "minor", Name: "b", Env: "dev", IsaacVersion: "5.0.0"},
		{ID: "major", Name: "c", Env: "dev", IsaacVersion: "4.5.0"},
	} {
		_ = repo.Create(context.Background(), r)
		_ = store.Put(context.Background(), s3.BucketSnapshots, r.ID+"/config.json", strings.NewReader(`{}`), 2)
	}
	res := NewResolver(repo, store, "5.1.0")
	tests := []struct {
		sid         string
		want        instance.SnapshotInfo
		wantWarning bool
		wantErr     error
	}{
		{"same", instance.SnapshotInfo{Name: "a", Env: "prod", Assets: []string{"g1_29dof/"}}, false, nil},
		{"minor", instance.SnapshotInfo{Name: "b", Env: "dev"}, true, nil},
		{"major", instance.SnapshotInfo{}, false, ErrIncompatible},
		{"missing", instance.SnapshotInfo{}, false, ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.sid, func(t *testing.T) {
			got, err := res.Lookup(context.Background(), tt.sid)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if (got.Warning != "") != tt.wantWarning {
				t.Errorf("warning = %q, want warning %v", got.Warning, tt.wantWarning)
			}
			got.Warning = ""
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Lookup = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestResolverRequiredFiles(t *testing.T) {
	backendError := errors.New("S3 unavailable")
	tests := []struct {
		name     string
		hasScene bool
		files    map[string]string
		headErr  error
		wantErr  error
	}{
		{"config only", false, map[string]string{"config.json": "{}"}, nil, nil},
		{"scene", true, map[string]string{"config.json": "{}", "scene.usd": "#usda 1.0"}, nil, nil},
		{"missing config", false, nil, nil, ErrNotFound},
		{"missing scene", true, map[string]string{"config.json": "{}"}, nil, ErrNotFound},
		{"empty config", false, map[string]string{"config.json": ""}, nil, ErrIncomplete},
		{"empty scene", true, map[string]string{"config.json": "{}", "scene.usd": ""}, nil, ErrIncomplete},
		{"S3 error", true, nil, backendError, backendError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, store := newMemRepo(), newMemStore()
			_ = repo.Create(context.Background(), repository.Snapshot{ID: "saved", Name: "scene", Env: "dev", HasScene: tt.hasScene, IsaacVersion: "5.1.0"})
			for key, body := range tt.files {
				_ = store.Put(context.Background(), s3.BucketSnapshots, "saved/"+key, strings.NewReader(body), int64(len(body)))
			}
			store.headErr = tt.headErr
			info, err := NewResolver(repo, store, "5.1.0").Lookup(context.Background(), "saved")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if err == nil && info.HasScene != tt.hasScene {
				t.Errorf("has_scene = %v", info.HasScene)
			}
			if tt.headErr != nil && errors.Is(err, ErrNotFound) {
				t.Error("S3 outage reported as missing snapshot")
			}
		})
	}
}

func TestCheckVersion(t *testing.T) {
	tests := []struct {
		snapshot, current string
		wantWarn          bool
		wantErr           error
	}{
		{"5.1.0", "5.1.0", false, nil},
		{"5.1.0", "5.1.1", false, nil},
		{"5.0.0", "5.1.0", true, nil},
		{"4.5.0", "5.1.0", false, ErrIncompatible},
		{"5", "5.1.0", false, ErrIncompatible},
		{"", "5.1.0", false, ErrIncompatible},
	}
	for _, tt := range tests {
		t.Run(tt.snapshot+"->"+tt.current, func(t *testing.T) {
			warn, err := CheckVersion(tt.snapshot, tt.current)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if (warn != "") != tt.wantWarn {
				t.Errorf("warning = %q, want warning %v", warn, tt.wantWarn)
			}
		})
	}
}

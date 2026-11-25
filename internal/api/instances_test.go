package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/gpu"
	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/auth"
	"aura-mngr/internal/service/auth/authtest"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/snapshot"
	"aura-mngr/pkg/placement"
)

// fakeInstances записывает вызовы и возвращает заданные ошибки.
type fakeInstances struct {
	created   instance.CreateRequest
	createErr error
	warning   string
	inst      instance.Instance
	getErr    error
	actor     instance.Actor
	mutateErr error
	proxyPath string
	proxyBody string
	proxyCode int
	proxyErr  error
	tail      int64
}

func (f *fakeInstances) Create(_ context.Context, req instance.CreateRequest) (instance.Instance, error) {
	f.created = req
	if f.createErr != nil {
		return instance.Instance{}, f.createErr
	}
	return instance.Instance{ID: "a1b2c3d4", Name: req.Name, Status: instance.StatusCreating, Node: "etu-pc-6", GPUIndex: 1, GPUUUID: "GPU-b",
		Warning: f.warning}, nil
}
func (f *fakeInstances) List(context.Context) ([]instance.Instance, error) {
	return []instance.Instance{f.inst}, nil
}
func (f *fakeInstances) Get(context.Context, string) (instance.Instance, error) {
	return f.inst, f.getErr
}

func (f *fakeInstances) RunScript(_ context.Context, _ string, name string, source []byte, a instance.Actor) (int, []byte, error) {
	f.actor = a
	f.proxyPath = name
	f.proxyBody = string(source)
	return http.StatusOK, []byte(`{"run_id":"0123456789abcdef","status":"completed","stdout":"hello"}`), f.mutateErr
}

func (f *fakeInstances) ScriptStatus(_ context.Context, _ string, runID string, a instance.Actor) (int, []byte, error) {
	f.actor = a
	f.proxyPath = runID
	return http.StatusOK, []byte(`{"run_id":"0123456789abcdef","status":"completed"}`), f.mutateErr
}
func (f *fakeInstances) Delete(_ context.Context, _ string, a instance.Actor) error {
	f.actor = a
	return f.mutateErr
}
func (f *fakeInstances) Restart(_ context.Context, _ string, a instance.Actor) error {
	f.actor = a
	return f.mutateErr
}
func (f *fakeInstances) Proxy(_ context.Context, _, _, path string, body []byte) (int, []byte, error) {
	f.proxyPath, f.proxyBody = path, string(body)
	return f.proxyCode, []byte(`{"status":"ok"}`), f.proxyErr
}
func (f *fakeInstances) Logs(_ context.Context, _ string, tail int64) (io.ReadCloser, error) {
	f.tail = tail
	return io.NopCloser(strings.NewReader("[scene_server] Ready\n")), f.getErr
}
func (f *fakeInstances) Health(context.Context, string) (instance.Health, error) {
	return instance.Health{Instance: f.inst, SceneServerStatus: "ok"}, f.getErr
}

type instancesServer struct {
	h                   http.Handler
	fake                *fakeInstances
	snaps               *fakeSnapshots
	admin, dev, devProd string
}

func newInstancesServer(t *testing.T) *instancesServer {
	t.Helper()
	return newInstancesServerWithAssets(t, asset.New(&fakeAssetStore{}))
}

func newInstancesServerWithAssets(t *testing.T, assets Assets) *instancesServer {
	t.Helper()
	a, err := auth.New(context.Background(), authtest.NewMemUsers(), "admin-pass", "jwt-secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_ = a.CreateUser(ctx, "dev1", "p", auth.RoleDeveloper, auth.EnvDev)
	_ = a.CreateUser(ctx, "prod1", "p", auth.RoleDeveloper, auth.EnvProd)
	fake := &fakeInstances{
		proxyCode: http.StatusOK,
		inst: instance.Instance{
			ID: "a1b2c3d4", Name: "warehouse", Env: "dev", Owner: "dev1", Status: instance.StatusReady,
			Node: "etu-pc-6", GPUIndex: 1, GPUUUID: "GPU-b", PodIP: "10.142.1.15",
			CreatedAt: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC),
		},
	}
	snaps := &fakeSnapshots{}
	s := &instancesServer{
		h:    NewServer(Deps{Auth: a, Instances: fake, Assets: assets, Snapshots: snaps}).Router(),
		fake: fake, snaps: snaps,
	}
	token := func(user, pass string) string {
		u, err := a.Authenticate(ctx, user, pass)
		if err != nil {
			t.Fatal(err)
		}
		tok, _ := a.GenerateToken(u)
		return tok
	}
	s.admin, s.dev, s.devProd = token("admin", "admin-pass"), token("dev1", "p"), token("prod1", "p")
	return s
}

func (s *instancesServer) record(t *testing.T, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	return rec
}

func (s *instancesServer) do(t *testing.T, method, path, token, body string) (int, string) {
	t.Helper()
	rec := s.record(t, method, path, token, body)
	return rec.Code, rec.Body.String()
}

func TestCreateInstance(t *testing.T) {
	s := newInstancesServer(t)
	code, body := s.do(t, "POST", "/instances", s.dev,
		`{"name":"warehouse","node_id":"etu-pc-6","gpu_id":"1","assets":["g1_29dof/"],"restart":"always","snapshot_id":"v3"}`)
	if code != http.StatusCreated {
		t.Fatalf("POST /instances = %d %s", code, body)
	}
	var out map[string]string
	_ = json.Unmarshal([]byte(body), &out)
	want := map[string]string{"id": "a1b2c3d4", "name": "warehouse", "status": "creating", "node_id": "etu-pc-6", "gpu_id": "1", "gpu_uuid": "GPU-b"}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("response %s = %q, want %q", k, out[k], v)
		}
	}
	req := s.fake.created
	// Пустой env остаётся пустым: сервис берёт его из снапшота или ставит dev.
	if req.Env != "" || req.Owner != "dev1" || req.Admin || req.NodeID != "etu-pc-6" || req.GPUID != "1" ||
		len(req.Assets) != 1 || req.Restart != "always" || req.SnapshotID != "v3" {
		t.Errorf("service got %+v (owner from token)", req)
	}
	if w := s.record(t, "POST", "/instances", s.dev, `{"name":"x"}`); w.Header().Get("Warning") != "" {
		t.Errorf("Warning without a snapshot warning = %q", w.Header().Get("Warning"))
	}
	s.fake.warning = "minor version mismatch"
	if w := s.record(t, "POST", "/instances", s.dev, `{"snapshot_id":"v3"}`); w.Header().Get("Warning") != `299 - "minor version mismatch"` {
		t.Errorf("Warning = %q", w.Header().Get("Warning"))
	}
}

func TestCreateInstance_permissions(t *testing.T) {
	s := newInstancesServer(t)
	tests := []struct {
		name, token, body string
		want              int
		wantAdmin         bool
	}{
		{"developer", s.dev, `{"name":"x","env":"prod"}`, http.StatusCreated, false},
		{"admin", s.admin, `{"name":"x","env":"prod"}`, http.StatusCreated, true},
		{"prod-only developer", s.devProd, `{"name":"x"}`, http.StatusForbidden, false},
		{"malformed body", s.dev, `{`, http.StatusBadRequest, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s.fake.created = instance.CreateRequest{}
			if code, body := s.do(t, "POST", "/instances", tt.token, tt.body); code != tt.want {
				t.Errorf("status = %d %s, want %d", code, body, tt.want)
			}
			if tt.want == http.StatusCreated && s.fake.created.Admin != tt.wantAdmin {
				t.Errorf("service got admin %v, want %v", s.fake.created.Admin, tt.wantAdmin)
			}
		})
	}
}

func TestCreateInstance_errors(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: bad name", instance.ErrInvalid), http.StatusBadRequest},
		{placement.ErrGPUWithoutNode, http.StatusBadRequest},
		{fmt.Errorf("%w: pc-9", placement.ErrNodeNotFound), http.StatusNotFound},
		{placement.ErrGPUNotFound, http.StatusNotFound},
		{fmt.Errorf("%w: no-such-prefix/", asset.ErrNotFound), http.StatusNotFound},
		{instance.ErrProdRequiresAdmin, http.StatusForbidden},
		{fmt.Errorf("%w: 0123456789ab", snapshot.ErrNotFound), http.StatusNotFound},
		{fmt.Errorf("%w: snapshot 4.5.0", snapshot.ErrIncompatible), http.StatusConflict},
		{snapshot.ErrIncomplete, http.StatusConflict},
		{instance.ErrBusy, http.StatusConflict},
		{placement.ErrGPUFull, http.StatusConflict},
		{placement.ErrNodeFull, http.StatusConflict},
		{gpu.ErrNodeNotReady, http.StatusConflict},
		{placement.ErrNoCapacity, http.StatusTooManyRequests},
		{fmt.Errorf("db down"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			s := newInstancesServer(t)
			s.fake.createErr = tt.err
			code, body := s.do(t, "POST", "/instances", s.dev, `{"name":"x"}`)
			if code != tt.want || !strings.Contains(body, `"error"`) {
				t.Errorf("status = %d %s, want %d with an error body", code, body, tt.want)
			}
			if code == http.StatusInternalServerError && strings.Contains(body, "db down") {
				t.Error("internal error details leaked to the client")
			}
		})
	}
}

func TestListAndGetInstance(t *testing.T) {
	s := newInstancesServer(t)
	code, body := s.do(t, "GET", "/instances", s.dev, "")
	if code != http.StatusOK {
		t.Fatalf("GET /instances = %d", code)
	}
	var list struct{ Instances []map[string]any }
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Instances) != 1 {
		t.Fatalf("list = %s", body)
	}
	got := list.Instances[0]
	want := map[string]any{
		"id": "a1b2c3d4", "status": "ready", "owner": "dev1", "node_id": "etu-pc-6", "gpu_id": "1", "gpu_uuid": "GPU-b",
		"stream_address": "10.142.1.15", "webrtc_url": "10.142.1.15:49100", "created_at": "2026-10-25T12:00:00Z",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if _, ok := got["reason"]; ok {
		t.Error("reason is present for a healthy instance")
	}

	s.fake.getErr = instance.ErrNotFound
	if code, _ := s.do(t, "GET", "/instances/deadbeef", s.dev, ""); code != http.StatusNotFound {
		t.Errorf("GET unknown = %d, want 404", code)
	}
}

func TestDeleteAndRestartInstance(t *testing.T) {
	s := newInstancesServer(t)
	if code, _ := s.do(t, "DELETE", "/instances/a1b2c3d4", s.dev, ""); code != http.StatusAccepted {
		t.Errorf("DELETE = %d, want 202", code)
	}
	if s.fake.actor.Username != "dev1" || s.fake.actor.Admin {
		t.Errorf("actor = %+v", s.fake.actor)
	}
	if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/restart", s.admin, ""); code != http.StatusAccepted || !s.fake.actor.Admin {
		t.Errorf("restart by admin = %d, actor %+v", code, s.fake.actor)
	}
	if code, _ := s.do(t, "DELETE", "/instances/a1b2c3d4", s.devProd, ""); code != http.StatusForbidden {
		t.Errorf("DELETE by prod-only developer = %d, want 403", code)
	}
	s.fake.mutateErr = instance.ErrForbidden
	if code, _ := s.do(t, "DELETE", "/instances/a1b2c3d4", s.dev, ""); code != http.StatusForbidden {
		t.Errorf("DELETE of someone else's instance = %d, want 403", code)
	}
	s.fake.mutateErr = instance.ErrNotRunning
	if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/restart", s.dev, ""); code != http.StatusConflict {
		t.Errorf("restart without pod = %d, want 409", code)
	}
}

func TestInstanceProxy(t *testing.T) {
	s := newInstancesServer(t)
	for _, path := range []string{"/scene/load", "/scene/reset", "/script/exec", "/stream/reset"} {
		code, body := s.do(t, "POST", "/instances/a1b2c3d4"+path, s.dev, `{"scene_path":"/data/assets/x.usd"}`)
		if code != http.StatusOK || body != `{"status":"ok"}` || s.fake.proxyPath != path || !strings.Contains(s.fake.proxyBody, "scene_path") {
			t.Errorf("POST %s = %d %s; proxied %s %s", path, code, body, s.fake.proxyPath, s.fake.proxyBody)
		}
	}
	s.fake.proxyCode = http.StatusInternalServerError
	if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/scene/load", s.dev, `{}`); code != http.StatusInternalServerError {
		t.Errorf("scene_server status is not passed through: %d", code)
	}
	tests := []struct {
		err  error
		want int
	}{
		{instance.ErrNoPodIP, http.StatusFailedDependency},
		{instance.ErrUnreachable, http.StatusBadGateway},
		{instance.ErrNotFound, http.StatusNotFound},
	}
	for _, tt := range tests {
		s.fake.proxyErr = tt.err
		if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/stream/reset", s.dev, ""); code != tt.want {
			t.Errorf("proxy error %v = %d, want %d", tt.err, code, tt.want)
		}
	}
	s.fake.proxyErr = nil
	big := strings.Repeat("x", maxProxyBody+1)
	if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/script/exec", s.dev, big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body = %d, want 413", code)
	}
}

func TestInstanceLogsAndHealth(t *testing.T) {
	s := newInstancesServer(t)
	code, body := s.do(t, "GET", "/instances/a1b2c3d4/logs?tail=50", s.dev, "")
	if code != http.StatusOK || !strings.Contains(body, "Ready") || s.fake.tail != 50 {
		t.Errorf("logs = %d %q tail %d", code, body, s.fake.tail)
	}
	if s.do(t, "GET", "/instances/a1b2c3d4/logs", s.dev, ""); s.fake.tail != defaultLogTail {
		t.Errorf("default tail = %d", s.fake.tail)
	}
	if code, _ := s.do(t, "GET", "/instances/a1b2c3d4/logs?tail=-1", s.dev, ""); code != http.StatusBadRequest {
		t.Errorf("negative tail = %d, want 400", code)
	}
	code, body = s.do(t, "GET", "/instances/a1b2c3d4/health", s.dev, "")
	if code != http.StatusOK || !strings.Contains(body, `"scene_server_status":"ok"`) || !strings.Contains(body, `"stream_address":"10.142.1.15"`) {
		t.Errorf("health = %d %s", code, body)
	}
}

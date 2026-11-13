package instance

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"aura-mngr/internal/gpu"
	"aura-mngr/internal/k8s"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

type memEvents struct {
	mu  sync.Mutex
	evs []repository.Event
}

func (m *memEvents) Record(_ context.Context, e repository.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evs = append(m.evs, e)
	return nil
}

func (m *memEvents) types(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, e := range m.evs {
		if e.ObjectID == id {
			out = append(out, e.Type)
		}
	}
	return out
}

// memAssets — префиксы ассетов, которые есть в S3.
type memAssets map[string]bool

var errAssetMissing = errors.New("asset prefix not found")

func (m memAssets) CheckPrefixes(_ context.Context, prefixes []string) error {
	for _, p := range prefixes {
		if !m[p] {
			return errAssetMissing
		}
	}
	return nil
}

// memSnapshots — снапшоты по id; ошибка задаётся для всех.
type memSnapshots struct {
	byID map[string]SnapshotInfo
	err  error
}

var errSnapshotMissing = errors.New("snapshot not found")

func (m *memSnapshots) Lookup(_ context.Context, sid string) (SnapshotInfo, error) {
	if m.err != nil {
		return SnapshotInfo{}, m.err
	}
	info, ok := m.byID[sid]
	if !ok {
		return SnapshotInfo{}, errSnapshotMissing
	}
	return info, nil
}

type gpuList []gpu.Record

func (g gpuList) List(context.Context) ([]gpu.Record, error) { return g, nil }

type fixture struct {
	kube   *fake.Clientset
	cache  *k8s.Cache
	alloc  *gpu.Allocator
	events *memEvents
	svc    *Service
}

func readyGPUNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{k8s.LabelGPUNode: "true"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
}

func newFixture(t *testing.T, slots int) *fixture {
	t.Helper()
	kube := fake.NewClientset(readyGPUNode("pc-6"))
	kube.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		p := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		if p.UID == "" {
			p.UID = uuid.NewUUID()
		}
		return false, nil, nil
	})
	c := k8s.NewCache(kube, "aura", 0)
	records := gpuList{
		{Node: "pc-6", Index: 0, UUID: "GPU-a", Name: "RTX A5000", MemoryTotalMB: 24564, Slots: slots, State: gpu.StateActive},
		{Node: "pc-6", Index: 1, UUID: "GPU-b", Name: "RTX A5000", MemoryTotalMB: 24564, Slots: slots, State: gpu.StateActive},
	}
	alloc := gpu.NewAllocator(records, c.Pods(), c.Nodes(), placement.LeastLoaded{}, 10*time.Minute)
	events := &memEvents{}
	snaps := &memSnapshots{byID: map[string]SnapshotInfo{
		"warehouse-v3": {Name: "v1-baseline", Env: "dev", Assets: []string{"warehouse/"}, HasScene: true},
		"prod-scene":   {Name: "prod-scene", Env: "prod"},
		"bad-name":     {Name: "has space", Env: "dev"},
		"older-minor":  {Name: "older", Env: "dev", Warning: "minor version mismatch"},
	}}
	svc := New(kube, c.Pods(), alloc, memAssets{"g1_29dof/": true, "warehouse/": true}, snaps, events, Config{
		Namespace: "aura", IsaacSimImage: "isaac-sim:5.1.0", RcloneImage: "rclone:1.75.2",
		IsaacSimUID: 1234, KitCacheMode: podspec.KitCachePerGPU, PodTimeout: 5 * time.Second,
	})
	if err := c.OnPod(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { alloc.ObservePod(obj.(*corev1.Pod)) },
		UpdateFunc: func(o, n any) {
			alloc.ObservePod(n.(*corev1.Pod))
			svc.OnPodUpdate(o.(*corev1.Pod), n.(*corev1.Pod))
		},
		DeleteFunc: func(obj any) { svc.OnPodDelete(obj.(*corev1.Pod)) },
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return &fixture{kube: kube, cache: c, alloc: alloc, events: events, svc: svc}
}

func createReq(name string) CreateRequest {
	return CreateRequest{Name: name, Env: "dev", Owner: "dev1"}
}

// eventually ждёт, пока условие станет верным (кэш informer обновляется асинхронно).
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(context.Background(), 5*time.Millisecond, 5*time.Second, true,
		func(context.Context) (bool, error) { return cond(), nil }); err != nil {
		t.Fatalf("timed out waiting for %s", what)
	}
}

func used(t *testing.T, a *gpu.Allocator) map[string]int {
	t.Helper()
	gpus, err := a.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]int{}
	for _, g := range gpus {
		m[g.UUID] = g.Used()
	}
	return m
}

func TestCreate(t *testing.T) {
	f := newFixture(t, 4)
	ctx := context.Background()

	inst, err := f.svc.Create(ctx, CreateRequest{Name: "warehouse", Env: "dev", Owner: "dev1", NodeID: "pc-6", GPUID: "1",
		Assets: []string{"g1_29dof/"}, SnapshotID: "warehouse-v3"})
	if err != nil {
		t.Fatal(err)
	}
	if len(inst.ID) != 8 || inst.Status != StatusCreating || inst.GPUUUID != "GPU-b" || inst.GPUIndex != 1 || inst.Node != "pc-6" {
		t.Errorf("Create = %+v", inst)
	}
	f.svc.wait()

	pod, err := f.kube.CoreV1().Pods("aura").Get(ctx, "aura-inst-warehouse-"+inst.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pod.Annotations[podspec.AnnotationGPUUUID] != "GPU-b" || pod.Labels[podspec.LabelOwner] != "dev1" ||
		pod.Annotations[podspec.AnnotationSnapshot] != "warehouse-v3" {
		t.Errorf("pod metadata = %v %v", pod.Labels, pod.Annotations)
	}

	eventually(t, "pod in cache", func() bool { _, err := f.svc.Pod(inst.ID); return err == nil })
	got, err := f.svc.Get(ctx, inst.ID)
	if err != nil || got.Status != StatusCreating || got.GPUUUID != "GPU-b" || got.Owner != "dev1" {
		t.Errorf("Get = %+v, %v", got, err)
	}
	if u := used(t, f.alloc); u["GPU-b"] != 1 || u["GPU-a"] != 0 {
		t.Errorf("used = %v, want one slot on GPU-b", u)
	}
	// Фоновые записи событий могут фиксироваться в любом порядке.
	if types := f.events.types(inst.ID); len(types) != 2 || !slices.Contains(types, "reserved") || !slices.Contains(types, "created") {
		t.Errorf("events = %v", types)
	}
}

func TestCreate_spreadsAcrossGPUs(t *testing.T) {
	f := newFixture(t, 4)
	a, err := f.svc.Create(context.Background(), createReq("a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.svc.Create(context.Background(), createReq("b"))
	if err != nil {
		t.Fatal(err)
	}
	if a.GPUUUID == b.GPUUUID {
		t.Errorf("two instances without a gpu landed on the same card %s", a.GPUUUID)
	}
	f.svc.wait()
}

func TestCreate_invalid(t *testing.T) {
	f := newFixture(t, 4)
	tests := []struct {
		name   string
		modify func(*CreateRequest)
	}{
		{"empty name", func(r *CreateRequest) { r.Name = "" }},
		{"name with slash", func(r *CreateRequest) { r.Name = "a/b" }},
		{"name ending with dash", func(r *CreateRequest) { r.Name = "scene-" }},
		{"name too long", func(r *CreateRequest) { r.Name = strings.Repeat("a", 50) }},
		{"unknown env", func(r *CreateRequest) { r.Env = "staging" }},
		{"asset without slash", func(r *CreateRequest) { r.Assets = []string{"g1_29dof"} }},
		{"asset with ..", func(r *CreateRequest) { r.Assets = []string{"g1/../secret/"} }},
		{"absolute asset", func(r *CreateRequest) { r.Assets = []string{"/etc/"} }},
		{"duplicate asset", func(r *CreateRequest) { r.Assets = []string{"a/", "a/"} }},
		{"bad snapshot id", func(r *CreateRequest) { r.SnapshotID = "../x" }},
		{"bad restart", func(r *CreateRequest) { r.Restart = "never" }},
		{"owner not usable as label", func(r *CreateRequest) { r.Owner = "Ivan Petrov" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := createReq("warehouse")
			tt.modify(&req)
			if _, err := f.svc.Create(context.Background(), req); !errors.Is(err, ErrInvalid) {
				t.Errorf("error = %v, want ErrInvalid", err)
			}
		})
	}
	if u := used(t, f.alloc); u["GPU-a"]+u["GPU-b"] != 0 {
		t.Errorf("invalid requests reserved slots: %v", u)
	}
}

func TestCreate_fromSnapshot(t *testing.T) {
	tests := []struct {
		name        string
		req         CreateRequest
		wantErr     error
		wantName    string
		wantEnv     string
		wantAssets  string
		wantWarning bool
	}{
		{"fields from snapshot", CreateRequest{Owner: "dev1", SnapshotID: "warehouse-v3"},
			nil, "v1-baseline", "dev", `["warehouse/"]`, false},
		{"request overrides snapshot", CreateRequest{Name: "copy-2", Env: "prod", Admin: true, Owner: "admin", SnapshotID: "warehouse-v3", Assets: []string{"g1_29dof/"}},
			nil, "copy-2", "prod", `["g1_29dof/"]`, false},
		{"prod snapshot by admin", CreateRequest{Owner: "admin", Admin: true, SnapshotID: "prod-scene"},
			nil, "prod-scene", "prod", "", false},
		{"prod snapshot by developer", CreateRequest{Owner: "dev1", SnapshotID: "prod-scene"},
			ErrProdRequiresAdmin, "", "", "", false},
		{"prod snapshot as dev by developer", CreateRequest{Owner: "dev1", Env: "dev", SnapshotID: "prod-scene"},
			nil, "prod-scene", "dev", "", false},
		{"snapshot name is not an instance name", CreateRequest{Owner: "dev1", SnapshotID: "bad-name"},
			ErrInvalid, "", "", "", false},
		{"snapshot name overridden", CreateRequest{Name: "fine", Owner: "dev1", SnapshotID: "bad-name"},
			nil, "fine", "dev", "", false},
		{"minor version mismatch", CreateRequest{Owner: "dev1", SnapshotID: "older-minor"},
			nil, "older", "dev", "", true},
		{"missing snapshot", CreateRequest{Name: "x", Owner: "dev1", SnapshotID: "nope"},
			errSnapshotMissing, "", "", "", false},
		{"invalid snapshot id", CreateRequest{Name: "x", Owner: "dev1", SnapshotID: "../x"},
			ErrInvalid, "", "", "", false},
		{"no env defaults to dev", CreateRequest{Name: "x", Owner: "dev1"},
			nil, "x", "dev", "", false},
		{"prod by developer", CreateRequest{Name: "x", Env: "prod", Owner: "dev1"},
			ErrProdRequiresAdmin, "", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, 4)
			ctx := context.Background()
			inst, err := f.svc.Create(ctx, tt.req)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				if u := used(t, f.alloc); u["GPU-a"]+u["GPU-b"] != 0 {
					t.Errorf("rejected request reserved slots: %v", u)
				}
				return
			}
			if inst.Name != tt.wantName || inst.Env != tt.wantEnv || (inst.Warning != "") != tt.wantWarning {
				t.Errorf("Create = name %q env %q warning %q; want %q %q warning %v", inst.Name, inst.Env, inst.Warning, tt.wantName, tt.wantEnv, tt.wantWarning)
			}
			f.svc.wait()
			pod, err := f.kube.CoreV1().Pods("aura").Get(ctx, podspec.SessionPodName(inst.Name, inst.ID), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := pod.Annotations[podspec.AnnotationAssets]; got != tt.wantAssets {
				t.Errorf("assets annotation = %q, want %q", got, tt.wantAssets)
			}
			if got := pod.Annotations[podspec.AnnotationSnapshot]; got != tt.req.SnapshotID {
				t.Errorf("snapshot annotation = %q, want %q", got, tt.req.SnapshotID)
			}
			if tt.req.SnapshotID == "warehouse-v3" && !strings.Contains(strings.Join(pod.Spec.Containers[0].Args, " "), "--/aura/snapshotHasScene=true") {
				t.Error("snapshot has_scene was not passed to the pod")
			}
			if got, _ := f.svc.Get(ctx, inst.ID); got.Warning != "" {
				t.Errorf("Get keeps the create-time warning %q", got.Warning)
			}
		})
	}
}

func TestCreate_missingAssetPrefix(t *testing.T) {
	f := newFixture(t, 4)
	req := createReq("warehouse")
	req.Assets = []string{"g1_29dof/", "no-such-prefix/"}
	if _, err := f.svc.Create(context.Background(), req); !errors.Is(err, errAssetMissing) {
		t.Errorf("error = %v, want the asset checker error", err)
	}
	if u := used(t, f.alloc); u["GPU-a"]+u["GPU-b"] != 0 {
		t.Errorf("request with a missing asset prefix reserved slots: %v", u)
	}
}

func TestCreate_placementErrors(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	if _, err := f.svc.Create(ctx, CreateRequest{Name: "a", Env: "dev", Owner: "dev1", NodeID: "pc-6", GPUID: "0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(ctx, CreateRequest{Name: "b", Env: "dev", Owner: "dev1", NodeID: "pc-6", GPUID: "0"}); !errors.Is(err, placement.ErrGPUFull) {
		t.Errorf("full gpu error = %v, want ErrGPUFull", err)
	}
	if _, err := f.svc.Create(ctx, createReq("c")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(ctx, createReq("d")); !errors.Is(err, placement.ErrNoCapacity) {
		t.Errorf("full cluster error = %v, want ErrNoCapacity", err)
	}
	f.svc.wait()
}

func TestCreate_podCreationFails(t *testing.T) {
	f := newFixture(t, 4)
	f.kube.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("admission webhook denied")
	})
	inst, err := f.svc.Create(context.Background(), createReq("warehouse"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()

	got, err := f.svc.Get(context.Background(), inst.ID)
	if err != nil || got.Status != StatusFailed || !strings.Contains(got.Reason, "admission webhook denied") {
		t.Errorf("Get = %+v, %v; want failed with the API error", got, err)
	}
	if u := used(t, f.alloc); u[inst.GPUUUID] != 0 {
		t.Errorf("slot not released after failed pod creation: %v", u)
	}
	list, _ := f.svc.List(context.Background())
	if len(list) != 1 || list[0].Status != StatusFailed {
		t.Errorf("List = %+v", list)
	}
	if types := f.events.types(inst.ID); len(types) != 2 || !slices.Contains(types, "reserved") || !slices.Contains(types, "failed") {
		t.Errorf("events = %v", types)
	}
}

func TestDelete(t *testing.T) {
	f := newFixture(t, 4)
	ctx := context.Background()
	inst, err := f.svc.Create(ctx, createReq("warehouse"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	eventually(t, "pod in cache", func() bool { _, err := f.svc.Pod(inst.ID); return err == nil })

	if err := f.svc.Delete(ctx, inst.ID, Actor{Username: "dev2"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("delete by another user = %v, want ErrForbidden", err)
	}
	if err := f.svc.Delete(ctx, "deadbeef", Actor{Admin: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete unknown = %v, want ErrNotFound", err)
	}
	if err := f.svc.Delete(ctx, inst.ID, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	if _, err := f.kube.CoreV1().Pods("aura").Get(ctx, "aura-inst-warehouse-"+inst.ID, metav1.GetOptions{}); err == nil {
		t.Error("pod still exists after delete")
	}
	eventually(t, "instance gone", func() bool { _, err := f.svc.Get(ctx, inst.ID); return errors.Is(err, ErrNotFound) })
	eventually(t, "slot freed", func() bool { return used(t, f.alloc)[inst.GPUUUID] == 0 })
	f.svc.wait()
}

func TestDelete_adminAndFailedInstance(t *testing.T) {
	f := newFixture(t, 4)
	f.kube.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("quota exceeded")
	})
	ctx := context.Background()
	inst, err := f.svc.Create(ctx, createReq("warehouse"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	if err := f.svc.Delete(ctx, inst.ID, Actor{Username: "admin", Admin: true}); err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	if _, err := f.svc.Get(ctx, inst.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("failed instance still listed after delete: %v", err)
	}
	f.svc.wait()
}

func TestRestart(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	inst, err := f.svc.Create(ctx, CreateRequest{Name: "warehouse", Env: "dev", Owner: "dev1", NodeID: "pc-6", GPUID: "0"})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	eventually(t, "pod in cache", func() bool { _, err := f.svc.Pod(inst.ID); return err == nil })
	old, _ := f.svc.Pod(inst.ID)

	if err := f.svc.Restart(ctx, inst.ID, Actor{Username: "dev2"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("restart by another user = %v, want ErrForbidden", err)
	}
	if err := f.svc.Restart(ctx, inst.ID, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	// Пока под пересоздаётся, слот карты занят перезапускаемым инстансом.
	if _, err := f.svc.Create(ctx, CreateRequest{Name: "intruder", Env: "dev", Owner: "dev2", NodeID: "pc-6", GPUID: "0"}); !errors.Is(err, placement.ErrGPUFull) {
		t.Errorf("another instance took the slot during restart: %v", err)
	}
	f.svc.wait()

	pod, err := f.kube.CoreV1().Pods("aura").Get(ctx, old.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pod.Annotations[podspec.AnnotationGPUUUID] != "GPU-a" || pod.Labels[podspec.LabelID] != inst.ID || pod.Spec.NodeName != "" {
		t.Errorf("new pod = %v %v node %q", pod.Labels, pod.Annotations, pod.Spec.NodeName)
	}
	if len(pod.Spec.InitContainers) != len(old.Spec.InitContainers) || pod.Spec.Containers[0].Image != old.Spec.Containers[0].Image {
		t.Error("new pod spec differs from the old one")
	}
	eventually(t, "reservation released", func() bool { return used(t, f.alloc)["GPU-a"] == 1 })
	if !strings.Contains(strings.Join(f.events.types(inst.ID), ","), "restarting") {
		t.Errorf("events = %v", f.events.types(inst.ID))
	}
}

func TestOnPodUpdate_recordsStatusChanges(t *testing.T) {
	f := newFixture(t, 4)
	ctx := context.Background()
	inst, err := f.svc.Create(ctx, createReq("warehouse"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	eventually(t, "pod in cache", func() bool { _, err := f.svc.Pod(inst.ID); return err == nil })

	pod, _ := f.kube.CoreV1().Pods("aura").Get(ctx, "aura-inst-warehouse-"+inst.ID, metav1.GetOptions{})
	pod.Spec.NodeName = "pc-6"
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning, PodIP: "10.142.1.21",
		InitContainerStatuses: []corev1.ContainerStatus{{Name: "fetch", State: fetchOK}},
		ContainerStatuses:     []corev1.ContainerStatus{{Name: "isaac-sim", State: running, Ready: true}},
	}
	if _, err := f.kube.CoreV1().Pods("aura").UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ready", func() bool { got, _ := f.svc.Get(ctx, inst.ID); return got.Status == StatusReady })
	got, _ := f.svc.Get(ctx, inst.ID)
	if got.PodIP != "10.142.1.21" {
		t.Errorf("PodIP = %q", got.PodIP)
	}
	f.svc.wait()
	eventually(t, "ready event", func() bool { return strings.Contains(strings.Join(f.events.types(inst.ID), ","), "ready") })
}

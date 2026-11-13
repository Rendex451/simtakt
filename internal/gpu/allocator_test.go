package gpu

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

type fakeRecords []Record

func (r fakeRecords) List(context.Context) ([]Record, error) { return r, nil }

func record(node string, index int, uuid string, slots int, state string) Record {
	return Record{Node: node, Index: index, UUID: uuid, Name: "RTX A5000", MemoryTotalMB: 24564, Slots: slots, State: state}
}

func readyNode(name string, ready bool) *corev1.Node {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}},
	}
}

func auraPod(id, uuid string, phase corev1.PodPhase) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "aura", Name: "aura-inst-" + id,
			Labels: map[string]string{
				podspec.LabelManagedBy: podspec.ManagedByAURA,
				podspec.LabelKind:      podspec.KindInstance,
				podspec.LabelID:        id,
			},
			Annotations: map[string]string{},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
	if uuid != "" {
		p.Annotations[podspec.AnnotationGPUUUID] = uuid
	}
	return p
}

type env struct {
	pods  cache.Indexer
	nodes cache.Indexer
	alloc *Allocator
	now   time.Time
}

func newEnv(t *testing.T, records []Record, nodes []*corev1.Node, pods ...*corev1.Pod) *env {
	t.Helper()
	e := &env{
		pods:  cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}),
		nodes: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}),
		now:   time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC),
	}
	for _, n := range nodes {
		if err := e.nodes.Add(n); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range pods {
		if err := e.pods.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	e.alloc = NewAllocator(fakeRecords(records), corelisters.NewPodLister(e.pods), corelisters.NewNodeLister(e.nodes), placement.LeastLoaded{}, 10*time.Minute)
	e.alloc.now = func() time.Time { return e.now }
	return e
}

func used(t *testing.T, a *Allocator) map[string]int {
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

func TestAllocatorRetainedJobSurvivesTTLAndTransitionsToPod(t *testing.T) {
	e := newEnv(t, []Record{record("pc-6", 0, "GPU-a", 1, StateActive)}, []*corev1.Node{readyNode("pc-6", true)})
	r, _, err := e.alloc.Reserve(context.Background(), placement.Request{}, placement.Workload{ID: "deadbeef", Kind: podspec.KindJob})
	if err != nil {
		t.Fatal(err)
	}
	e.alloc.Retain(r)
	e.now = e.now.Add(24 * time.Hour)
	if used(t, e.alloc)["GPU-a"] != 1 {
		t.Fatal("durable Job slot expired before pod creation")
	}
	p := auraPod("deadbeef", "GPU-a", corev1.PodPending)
	p.Labels[podspec.LabelKind] = podspec.KindJob
	if err := e.pods.Add(p); err != nil {
		t.Fatal(err)
	}
	if used(t, e.alloc)["GPU-a"] != 1 {
		t.Fatal("pod and retained reservation counted twice")
	}
	e.alloc.ObservePod(p)
	p.Status.Phase = corev1.PodSucceeded
	if err := e.pods.Update(p); err != nil {
		t.Fatal(err)
	}
	if used(t, e.alloc)["GPU-a"] != 0 {
		t.Fatal("completed Job slot retained")
	}
}

func TestAllocatorRejectsJobIDOfExistingInstance(t *testing.T) {
	e := newEnv(t, []Record{record("pc-6", 0, "GPU-a", 4, StateActive)}, []*corev1.Node{readyNode("pc-6", true)}, auraPod("deadbeef", "GPU-a", corev1.PodRunning))
	_, _, err := e.alloc.Reserve(context.Background(), placement.Request{}, placement.Workload{ID: "deadbeef", Kind: podspec.KindJob})
	if !errors.Is(err, ErrWorkloadExists) {
		t.Fatalf("ID collision: %v", err)
	}
	if used(t, e.alloc)["GPU-a"] != 1 {
		t.Fatal("collision changed occupancy")
	}
}

func TestAllocator_stateCountsLivePods(t *testing.T) {
	e := newEnv(t,
		[]Record{
			record("pc-6", 0, "GPU-a", 4, StateActive),
			record("pc-6", 1, "GPU-old", 4, StateMissing),
			record("pc-7", 0, "GPU-c", 4, StateActive),
		},
		[]*corev1.Node{readyNode("pc-6", true), readyNode("pc-7", false)},
		auraPod("run1", "GPU-a", corev1.PodRunning),
		auraPod("pend", "GPU-a", corev1.PodPending),
		auraPod("done", "GPU-a", corev1.PodSucceeded),
		auraPod("fail", "GPU-a", corev1.PodFailed),
		auraPod("nogpu", "", corev1.PodRunning),
		auraPod("onold", "GPU-old", corev1.PodRunning),
	)
	got := used(t, e.alloc)
	if len(got) != 1 {
		t.Errorf("available gpus = %v, want only GPU-a (GPU-old is missing, pc-7 is not ready)", got)
	}
	if got["GPU-a"] != 2 {
		t.Errorf("GPU-a used = %d, want 2 (running and pending pods)", got["GPU-a"])
	}
}

func TestAllocator_reserve(t *testing.T) {
	records := []Record{record("pc-6", 0, "GPU-a", 4, StateActive), record("pc-6", 1, "GPU-b", 4, StateActive)}
	nodes := []*corev1.Node{readyNode("pc-6", true), readyNode("pc-8", false)}

	tests := []struct {
		name     string
		pods     []*corev1.Pod
		req      placement.Request
		wantUUID string
		wantErr  error
	}{
		{"least loaded across gpus", []*corev1.Pod{auraPod("x", "GPU-a", corev1.PodRunning)}, placement.Request{}, "GPU-b", nil},
		{"exact gpu", nil, placement.Request{Node: "pc-6", GPU: "0"}, "GPU-a", nil},
		{"not ready node", nil, placement.Request{Node: "pc-8"}, "", ErrNodeNotReady},
		{"unknown node", nil, placement.Request{Node: "pc-9"}, "", placement.ErrNodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, records, nodes, tt.pods...)
			r, d, err := e.alloc.Reserve(context.Background(), tt.req, placement.Workload{Kind: "instance", ID: "new"})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Reserve() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.GPUUUID != tt.wantUUID || d.GPU.UUID != tt.wantUUID || r.Node != "pc-6" {
				t.Errorf("Reserve() = %+v, want %s on pc-6", r, tt.wantUUID)
			}
			if !r.Expires.Equal(e.now.Add(10 * time.Minute)) {
				t.Errorf("Expires = %v, want now + TTL", r.Expires)
			}
		})
	}
}

func TestAllocator_reservationLifecycle(t *testing.T) {
	e := newEnv(t, []Record{record("pc-6", 0, "GPU-a", 4, StateActive)}, []*corev1.Node{readyNode("pc-6", true)})
	ctx := context.Background()

	if _, _, err := e.alloc.Reserve(ctx, placement.Request{}, placement.Workload{ID: "w1"}); err != nil {
		t.Fatal(err)
	}
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Fatalf("used after reserve = %d, want 1", got)
	}
	if _, _, err := e.alloc.Reserve(ctx, placement.Request{}, placement.Workload{ID: "w1"}); err == nil {
		t.Error("second reservation for the same workload was accepted")
	}

	// Под появился в кэше раньше, чем обработано событие: слот считается один раз.
	pod := auraPod("w1", "GPU-a", corev1.PodPending)
	if err := e.pods.Add(pod); err != nil {
		t.Fatal(err)
	}
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Errorf("used with reservation and its pod = %d, want 1", got)
	}
	e.alloc.ObservePod(pod)
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Errorf("used after ObservePod = %d, want 1 (the pod)", got)
	}

	// Резерв без пода снимается по TTL.
	if _, _, err := e.alloc.Reserve(ctx, placement.Request{}, placement.Workload{ID: "w2"}); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(10 * time.Minute)
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Errorf("used after TTL = %d, want 1 (expired reservation dropped)", got)
	}

	// Release при ошибке создания пода.
	if _, _, err := e.alloc.Reserve(ctx, placement.Request{}, placement.Workload{ID: "w3"}); err != nil {
		t.Fatal(err)
	}
	e.alloc.Release("w3")
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Errorf("used after Release = %d, want 1", got)
	}
}

func TestAllocator_fullGPU(t *testing.T) {
	e := newEnv(t, []Record{record("pc-6", 0, "GPU-a", 1, StateActive)}, []*corev1.Node{readyNode("pc-6", true)})
	ctx := context.Background()
	if _, _, err := e.alloc.Reserve(ctx, placement.Request{Node: "pc-6", GPU: "0"}, placement.Workload{ID: "w1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.alloc.Reserve(ctx, placement.Request{Node: "pc-6", GPU: "0"}, placement.Workload{ID: "w2"}); !errors.Is(err, placement.ErrGPUFull) {
		t.Errorf("second reserve on a one-slot gpu error = %v, want ErrGPUFull", err)
	}
}

// SC-003: 20 параллельных запросов при K свободных слотах дают ровно K резервов.
func TestAllocator_concurrentReserve(t *testing.T) {
	const k = 6 // 2 карты по 4 слота, 2 слота заняты подами
	e := newEnv(t,
		[]Record{record("pc-6", 0, "GPU-a", 4, StateActive), record("pc-6", 1, "GPU-b", 4, StateActive)},
		[]*corev1.Node{readyNode("pc-6", true)},
		auraPod("x", "GPU-a", corev1.PodRunning), auraPod("y", "GPU-b", corev1.PodRunning),
	)

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		ok, noCap int
	)
	start := make(chan struct{})
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := e.alloc.Reserve(context.Background(), placement.Request{}, placement.Workload{ID: fmt.Sprintf("w%d", i)})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, placement.ErrNoCapacity):
				noCap++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if ok != k || noCap != 20-k {
		t.Errorf("successful reservations = %d, no capacity = %d; want %d and %d", ok, noCap, k, 20-k)
	}
	if got := used(t, e.alloc); got["GPU-a"] != 4 || got["GPU-b"] != 4 {
		t.Errorf("used = %v, want both gpus full", got)
	}
}

func TestAllocator_usageIncludesUnavailableGPUs(t *testing.T) {
	e := newEnv(t,
		[]Record{
			record("pc-6", 0, "GPU-a", 4, StateActive),
			record("pc-6", 1, "GPU-old", 4, StateMissing),
			record("pc-7", 0, "GPU-c", 4, StateActive),
		},
		[]*corev1.Node{readyNode("pc-6", true), readyNode("pc-7", false)},
		auraPod("run1", "GPU-a", corev1.PodRunning),
		auraPod("onc", "GPU-c", corev1.PodRunning),
	)
	if _, _, err := e.alloc.Reserve(context.Background(), placement.Request{}, placement.Workload{Kind: "instance", ID: "res"}); err != nil {
		t.Fatal(err)
	}
	usage, err := e.alloc.Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, u := range usage {
		for _, w := range u.Workloads {
			got[u.UUID] = append(got[u.UUID], w.ID)
		}
		if _, ok := got[u.UUID]; !ok {
			got[u.UUID] = nil
		}
	}
	if len(got) != 3 {
		t.Fatalf("usage covers %d gpus, want all 3", len(got))
	}
	if fmt.Sprint(got["GPU-a"]) != "[res run1]" || fmt.Sprint(got["GPU-c"]) != "[onc]" || got["GPU-old"] != nil {
		t.Errorf("usage = %v", got)
	}
}

// Перезапуск инстанса: слот держится, пока старый под удаляется, а новый
// ещё не создан, и не считается дважды.
func TestAllocator_holdForRestart(t *testing.T) {
	old := auraPod("inst1", "GPU-a", corev1.PodRunning)
	old.UID = "uid-old"
	old.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "pc-6"}
	e := newEnv(t, []Record{record("pc-6", 0, "GPU-a", 1, StateActive)}, []*corev1.Node{readyNode("pc-6", true)}, old)
	ctx := context.Background()

	r, err := e.alloc.Hold(old)
	if err != nil {
		t.Fatal(err)
	}
	if r.GPUUUID != "GPU-a" || r.Node != "pc-6" || r.Workload.ID != "inst1" {
		t.Errorf("Hold = %+v", r)
	}
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Errorf("used while old pod exists = %d, want 1", got)
	}
	// Событие по старому поду не снимает резерв.
	e.alloc.ObservePod(old)

	// Старый под удалён: слот по-прежнему занят резервом.
	if err := e.pods.Delete(old); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.alloc.Reserve(ctx, placement.Request{}, placement.Workload{ID: "other"}); !errors.Is(err, placement.ErrNoCapacity) {
		t.Errorf("another workload took the held slot: %v", err)
	}

	// Новый под с тем же ID снимает резерв.
	fresh := auraPod("inst1", "GPU-a", corev1.PodPending)
	fresh.UID = "uid-new"
	if err := e.pods.Add(fresh); err != nil {
		t.Fatal(err)
	}
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Errorf("used with the new pod = %d, want 1", got)
	}
	e.alloc.ObservePod(fresh)
	e.alloc.mu.Lock()
	_, still := e.alloc.reserved["inst1"]
	e.alloc.mu.Unlock()
	if still {
		t.Error("reservation is not released by the new pod")
	}
}

func TestAllocator_holdReplacesCreationReservation(t *testing.T) {
	e := newEnv(t, []Record{record("pc-6", 0, "GPU-a", 1, StateActive)}, []*corev1.Node{readyNode("pc-6", true)})
	if _, _, err := e.alloc.Reserve(context.Background(), placement.Request{}, placement.Workload{ID: "inst1"}); err != nil {
		t.Fatal(err)
	}
	// Под появился в кэше, а обработчик ещё не снял резерв создания.
	p := auraPod("inst1", "GPU-a", corev1.PodRunning)
	p.UID = "uid-1"
	if err := e.pods.Add(p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.alloc.Hold(p); err != nil {
		t.Fatalf("Hold after creation = %v", err)
	}
	if _, err := e.alloc.Hold(p); err == nil {
		t.Error("second Hold during a restart was accepted")
	}
	if got := used(t, e.alloc)["GPU-a"]; got != 1 {
		t.Errorf("used = %d, want 1", got)
	}
}

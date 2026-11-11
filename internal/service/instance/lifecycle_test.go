package instance

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// blockCreate позволяет удалить инстанс после отправки Create, но до ответа
// Kubernetes. Освобождается и при аварийном выходе из теста.
func blockCreate(t *testing.T, f *fixture) (<-chan struct{}, func()) {
	t.Helper()
	entered, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(proceed) }) }
	t.Cleanup(release)
	f.kube.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		close(entered)
		<-proceed
		return false, nil, nil
	})
	return entered, release
}

func TestDeleteDuringCreate(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	entered, release := blockCreate(t, f)
	req := CreateRequest{Name: "pending", Owner: "dev1", NodeID: "pc-6", GPUID: "0"}
	inst, err := f.svc.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	for range 2 {
		if err := f.svc.Delete(ctx, inst.ID, Actor{Username: "dev1"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.svc.Restart(ctx, inst.ID, Actor{Username: "dev1"}); !errors.Is(err, ErrBusy) {
		t.Errorf("restart while deleting: %v", err)
	}
	if _, err := f.svc.Create(ctx, req); !errors.Is(err, placement.ErrGPUFull) {
		t.Errorf("slot released before in-flight creation finished: %v", err)
	}
	if got, _ := f.svc.Get(ctx, inst.ID); got.Status != StatusStopped || got.Reason != "deleting" {
		t.Errorf("deleting instance = %+v", got)
	}
	release()
	f.svc.wait()
	if _, err := f.kube.CoreV1().Pods("aura").Get(ctx, podspec.SessionPodName(inst.Name, inst.ID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("pod left after deletion: %v", err)
	}
	if _, err := f.svc.Get(ctx, inst.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted instance reappeared: %v", err)
	}
	eventually(t, "slot freed", func() bool { return used(t, f.alloc)[inst.GPUUUID] == 0 })
	eventually(t, "operation and tombstone cleaned", func() bool {
		f.svc.mu.Lock()
		defer f.svc.mu.Unlock()
		return len(f.svc.operations) == 0 && len(f.svc.pending) == 0
	})
}

func TestDeleteDuringRestart(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	inst, err := f.svc.Create(ctx, createReq("scene"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	eventually(t, "initial pod", func() bool { _, err := f.svc.Pod(inst.ID); return err == nil })
	entered, release := blockCreate(t, f)
	if err := f.svc.Restart(ctx, inst.ID, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	<-entered
	if err := f.svc.Restart(ctx, inst.ID, Actor{Username: "dev1"}); !errors.Is(err, ErrBusy) {
		t.Errorf("parallel restart: %v", err)
	}
	if err := f.svc.Delete(ctx, inst.ID, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	if used(t, f.alloc)[inst.GPUUUID] != 1 {
		t.Error("restart/deletion lost its slot")
	}
	release()
	f.svc.wait()
	if _, err := f.kube.CoreV1().Pods("aura").Get(ctx, podspec.SessionPodName(inst.Name, inst.ID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("restarted pod survived deletion: %v", err)
	}
	if _, err := f.svc.Get(ctx, inst.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted instance reappeared: %v", err)
	}
}

func TestDeleteFailureCanBeRetried(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	inst, err := f.svc.Create(ctx, createReq("scene"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	eventually(t, "pod", func() bool { _, err := f.svc.Pod(inst.ID); return err == nil })
	f.kube.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})
	if err := f.svc.Delete(ctx, inst.ID, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	got, _ := f.svc.Get(ctx, inst.ID)
	if got.Status != StatusFailed || !strings.Contains(got.Reason, "API unavailable") {
		t.Errorf("delete failure not reported: %+v", got)
	}
	if used(t, f.alloc)[inst.GPUUUID] != 1 {
		t.Error("failed deletion released a live pod's slot")
	}
	f.kube.ReactionChain = f.kube.ReactionChain[1:]
	if err := f.svc.Delete(ctx, inst.ID, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	if _, err := f.svc.Get(ctx, inst.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("retry did not remove instance: %v", err)
	}
}

func TestDeletedPodIsHiddenUntilInformerCatchesUp(t *testing.T) {
	f := newFixture(t, 1)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "old", Namespace: "aura", UID: types.UID("new-pod"),
		Labels: map[string]string{podspec.LabelKind: podspec.KindInstance, podspec.LabelID: "deadbeef"},
	}}
	// Устаревший под есть только в кэше, в API его уже нет.
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := indexer.Add(p); err != nil {
		t.Fatal(err)
	}
	f.svc.pods = corelisters.NewPodLister(indexer)
	f.svc.pending["deadbeef"] = &pending{deleted: true, deletedUID: p.UID}
	f.svc.OnPodDelete(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "older-pod", Labels: p.Labels}})
	if f.svc.pending["deadbeef"] == nil {
		t.Fatal("old restart event removed the new pod's tombstone")
	}
	if _, err := f.svc.Get(context.Background(), "deadbeef"); !errors.Is(err, ErrNotFound) {
		t.Errorf("tombstone visible: %v", err)
	}
	if list, err := f.svc.List(context.Background()); err != nil || len(list) != 0 {
		t.Errorf("deleted pod in list: %+v, %v", list, err)
	}
	if err := f.svc.Restart(context.Background(), "deadbeef", Actor{Admin: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted pod can be restarted: %v", err)
	}
	if err := indexer.Delete(p); err != nil {
		t.Fatal(err)
	}
	f.svc.OnPodDelete(p)
	if len(f.svc.pending) != 0 {
		t.Error("tombstone was not cleaned")
	}
}

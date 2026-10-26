package k8s

import (
	"context"
	"testing"
	"time"

	"aura-mngr/internal/k8s/podspec"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
)

func pod(ns, name string, lbls map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: lbls}}
}

func node(name string, lbls map[string]string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: lbls}}
}

var aura = map[string]string{podspec.LabelManagedBy: podspec.ManagedByAURA}

func names[T metav1.Object](objs []T) map[string]bool {
	m := map[string]bool{}
	for _, o := range objs {
		m[o.GetName()] = true
	}
	return m
}

func TestCache_listsOnlyAURAPodsAndGPUNodes(t *testing.T) {
	cs := fake.NewClientset(
		pod("aura", "aura-inst-a", aura),
		pod("aura", "postgres-0", map[string]string{"app": "postgres"}),
		pod("other", "aura-inst-elsewhere", aura),
		node("etu-pc-6", map[string]string{LabelGPUNode: "true"}),
		node("etu-pc-3", nil),
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := NewCache(cs, "aura", 0)
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}

	pods, err := c.Pods().List(labels.Everything())
	if err != nil {
		t.Fatal(err)
	}
	if got := names(pods); len(got) != 1 || !got["aura-inst-a"] {
		t.Errorf("pods in cache = %v, want only aura-inst-a", got)
	}
	nodes, err := c.Nodes().List(labels.Everything())
	if err != nil {
		t.Fatal(err)
	}
	if got := names(nodes); len(got) != 1 || !got["etu-pc-6"] {
		t.Errorf("nodes in cache = %v, want only etu-pc-6", got)
	}
}

func TestCache_seesPodsCreatedAfterStart(t *testing.T) {
	cs := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := NewCache(cs, "aura", 0)
	added := make(chan string, 1)
	if err := c.OnPod(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { added <- obj.(*corev1.Pod).Name },
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := cs.CoreV1().Pods("aura").Create(ctx, pod("aura", "aura-inst-b", aura), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-added:
		if name != "aura-inst-b" {
			t.Errorf("handler got %q, want aura-inst-b", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pod handler was not called")
	}
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		_, err := c.Pods().Pods("aura").Get("aura-inst-b")
		return err == nil, nil
	}); err != nil {
		t.Errorf("pod created after Start is not in the cache: %v", err)
	}
}

func TestNodeReady(t *testing.T) {
	cond := func(status corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
			{Type: corev1.NodeReady, Status: status},
		}}}
	}
	tests := []struct {
		name string
		node *corev1.Node
		want bool
	}{
		{"ready", cond(corev1.ConditionTrue), true},
		{"not ready", cond(corev1.ConditionFalse), false},
		{"unknown", cond(corev1.ConditionUnknown), false},
		{"no conditions", &corev1.Node{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NodeReady(tt.node); got != tt.want {
				t.Errorf("NodeReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

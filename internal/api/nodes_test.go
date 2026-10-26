package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"aura-mngr/internal/gpu"
	"aura-mngr/internal/service/auth"
	"aura-mngr/internal/service/auth/authtest"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

type fakeUsage []gpu.Usage

func (f fakeUsage) Usage(context.Context) ([]gpu.Usage, error) { return f, nil }

type fakeQueue struct{ nodes []string }

func (q *fakeQueue) Enqueue(node string) { q.nodes = append(q.nodes, node) }

func gpuNode(name, ip string, ready bool) *corev1.Node {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: name}, {Type: corev1.NodeInternalIP, Address: ip}},
		},
	}
}

func newNodesServer(t *testing.T, usage fakeUsage, nodes ...*corev1.Node) (*testServer, *fakeQueue) {
	t.Helper()
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, n := range nodes {
		if err := idx.Add(n); err != nil {
			t.Fatal(err)
		}
	}
	users := authtest.NewMemUsers()
	a, err := auth.New(context.Background(), users, "admin-pass", "jwt-secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CreateUser(context.Background(), "dev1", "dev-pass", auth.RoleDeveloper, auth.EnvDev); err != nil {
		t.Fatal(err)
	}
	q := &fakeQueue{}
	srv := NewServer(Deps{Auth: a, Nodes: corelisters.NewNodeLister(idx), GPUs: usage, Discovery: q})
	return &testServer{h: srv.Router(), users: users}, q
}

func TestListNodes(t *testing.T) {
	usage := fakeUsage{
		{Record: gpu.Record{Node: "etu-pc-6", Index: 1, UUID: "GPU-b", Name: "NVIDIA RTX A5000", MemoryTotalMB: 24564, Slots: 4, State: gpu.StateActive}},
		{
			Record:    gpu.Record{Node: "etu-pc-6", Index: 0, UUID: "GPU-a", Name: "NVIDIA RTX A5000", MemoryTotalMB: 24564, Slots: 4, State: gpu.StateActive},
			Workloads: []placement.Workload{{Kind: "instance", ID: "a1b2c3d4", Name: "warehouse"}, {Kind: "job", ID: "e5f6a7b8", Name: "g1-flat"}},
		},
		{Record: gpu.Record{Node: "etu-pc-6", Index: 0, UUID: "GPU-old", Name: "NVIDIA RTX 3090", MemoryTotalMB: 24576, Slots: 4, State: gpu.StateMissing}},
		{Record: gpu.Record{Node: "removed-node", Index: 0, UUID: "GPU-x", Slots: 4, State: gpu.StateActive}},
	}
	s, _ := newNodesServer(t, usage, gpuNode("etu-pc-6", "100.120.128.106", true), gpuNode("etu-pc-7", "100.120.128.107", false))
	dev := s.login(t, "dev1", "dev-pass")

	req := httptest.NewRequest("GET", "/nodes", nil)
	req.Header.Set("Authorization", "Bearer "+dev)
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /nodes = %d %s", rec.Code, rec.Body)
	}
	var nodes []nodeJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &nodes); err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[0].Name != "etu-pc-6" || nodes[1].Name != "etu-pc-7" {
		t.Fatalf("nodes = %+v, want etu-pc-6 and etu-pc-7 only", nodes)
	}
	n := nodes[0]
	if !n.Ready || n.Address != "100.120.128.106" || len(n.GPUs) != 3 {
		t.Fatalf("etu-pc-6 = %+v", n)
	}
	if g := n.GPUs[0]; g.UUID != "GPU-a" || g.UsedSlots != 2 || g.Slots != 4 || len(g.Workloads) != 2 || g.Workloads[0].Name != "warehouse" {
		t.Errorf("first gpu = %+v, want GPU-a with 2 of 4 slots used", g)
	}
	if g := n.GPUs[1]; g.UUID != "GPU-old" || g.State != "missing" {
		t.Errorf("second gpu = %+v, want missing GPU-old at index 0", g)
	}
	if g := n.GPUs[2]; g.UUID != "GPU-b" || g.UsedSlots != 0 || g.Workloads == nil {
		t.Errorf("third gpu = %+v, want GPU-b, free, with empty workloads list", g)
	}
	if nodes[1].Ready || nodes[1].GPUs == nil || len(nodes[1].GPUs) != 0 {
		t.Errorf("etu-pc-7 = %+v, want not ready with empty gpus list", nodes[1])
	}
	if !json.Valid(rec.Body.Bytes()) {
		t.Error("response is not valid JSON")
	}
}

func TestDiscoverNode(t *testing.T) {
	s, q := newNodesServer(t, nil, gpuNode("etu-pc-6", "100.120.128.106", true))
	admin := s.login(t, "admin", "admin-pass")
	dev := s.login(t, "dev1", "dev-pass")

	tests := []struct {
		name, token, node string
		want              int
	}{
		{"admin", admin, "etu-pc-6", http.StatusAccepted},
		{"developer", dev, "etu-pc-6", http.StatusForbidden},
		{"unknown node", admin, "etu-pc-9", http.StatusNotFound},
		{"no token", "", "etu-pc-6", http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if code, out := s.do(t, "POST", "/nodes/"+tt.node+"/discover", tt.token, ""); code != tt.want {
				t.Errorf("status = %d %v, want %d", code, out, tt.want)
			}
		})
	}
	if len(q.nodes) != 1 || q.nodes[0] != "etu-pc-6" {
		t.Errorf("queued = %v, want only etu-pc-6", q.nodes)
	}
}

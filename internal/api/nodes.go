package api

import (
	"context"
	"log/slog"
	"net/http"
	"sort"

	"aura-mngr/internal/api/response"
	"aura-mngr/internal/gpu"
	"aura-mngr/internal/k8s"

	"github.com/go-chi/chi/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
)

// GPUUsage — занятость карт (gpu.Allocator).
type GPUUsage interface {
	Usage(ctx context.Context) ([]gpu.Usage, error)
}

// DiscoveryQueue ставит ноду на обнаружение карт (gpu.NodeDiscovery).
type DiscoveryQueue interface {
	Enqueue(node string)
}

type workloadJSON struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type gpuJSON struct {
	Index         int            `json:"index"`
	UUID          string         `json:"uuid"`
	Name          string         `json:"name"`
	MemoryTotalMB int            `json:"memory_total_mb"`
	Slots         int            `json:"slots"`
	UsedSlots     int            `json:"used_slots"`
	State         string         `json:"state"`
	Workloads     []workloadJSON `json:"workloads"`
}

type nodeJSON struct {
	Name    string    `json:"name"`
	Ready   bool      `json:"ready"`
	Address string    `json:"address"`
	GPUs    []gpuJSON `json:"gpus"`
}

// nodeAddress — адрес ноды в сети машин (у k3s поверх NetBird — NetBird-адрес).
func nodeAddress(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

// listNodes — GET /nodes: GPU-ноды кластера с их картами и занятостью.
func (s *Server) listNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.nodes.List(labels.Everything())
	if err != nil {
		slog.Error("failed to list nodes", slog.Any("error", err))
		response.Error(w, "failed to list nodes", http.StatusInternalServerError)
		return
	}
	usage, err := s.gpus.Usage(r.Context())
	if err != nil {
		slog.Error("failed to get gpu usage", slog.Any("error", err))
		response.Error(w, "failed to get gpu usage", http.StatusInternalServerError)
		return
	}
	byNode := map[string][]gpuJSON{}
	for _, u := range usage {
		ws := make([]workloadJSON, 0, len(u.Workloads))
		for _, wl := range u.Workloads {
			ws = append(ws, workloadJSON{Kind: wl.Kind, ID: wl.ID, Name: wl.Name})
		}
		byNode[u.Node] = append(byNode[u.Node], gpuJSON{
			Index: u.Index, UUID: u.UUID, Name: u.Name, MemoryTotalMB: u.MemoryTotalMB,
			Slots: u.Slots, UsedSlots: len(u.Workloads), State: u.State, Workloads: ws,
		})
	}

	out := make([]nodeJSON, 0, len(nodes))
	for _, n := range nodes {
		gpus := byNode[n.Name]
		if gpus == nil {
			gpus = []gpuJSON{}
		}
		sort.Slice(gpus, func(i, j int) bool {
			if gpus[i].Index != gpus[j].Index {
				return gpus[i].Index < gpus[j].Index
			}
			return gpus[i].State < gpus[j].State // active раньше missing
		})
		out = append(out, nodeJSON{Name: n.Name, Ready: k8s.NodeReady(n), Address: nodeAddress(n), GPUs: gpus})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	response.JSON(w, out, http.StatusOK)
}

// discoverNode — POST /nodes/{node}/discover: повторное обнаружение карт.
func (s *Server) discoverNode(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "node")
	if _, err := s.nodes.Get(name); err != nil {
		if apierrors.IsNotFound(err) {
			response.Error(w, "gpu node not found: "+name, http.StatusNotFound)
			return
		}
		slog.Error("failed to get node", slog.String("node", name), slog.Any("error", err))
		response.Error(w, "failed to get node", http.StatusInternalServerError)
		return
	}
	s.discovery.Enqueue(name)
	slog.Info("gpu discovery requested", slog.String("node", name))
	response.JSON(w, map[string]string{"node": name, "status": "queued"}, http.StatusAccepted)
}

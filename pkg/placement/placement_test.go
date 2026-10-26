package placement

import (
	"errors"
	"testing"
)

// gpu строит карту с used занятыми слотами из slots.
func gpu(node string, index int, uuid string, memMB, slots, used int) GPU {
	g := GPU{Node: node, Index: index, UUID: uuid, Name: "RTX A5000", MemoryTotalMB: memMB, Slots: slots}
	for range used {
		g.Workloads = append(g.Workloads, Workload{Kind: "instance"})
	}
	return g
}

// Кластер для тестов: на pc-6 две карты, на pc-7 — одна с большей памятью.
func cluster(used6a, used6b, used7 int) []GPU {
	return []GPU{
		gpu("pc-6", 0, "GPU-6a", 24564, 4, used6a),
		gpu("pc-6", 1, "GPU-6b", 24564, 4, used6b),
		gpu("pc-7", 0, "GPU-7a", 49140, 4, used7),
	}
}

func TestPlace(t *testing.T) {
	tests := []struct {
		name     string
		gpus     []GPU
		req      Request
		wantUUID string
		wantErr  error
	}{
		{"exact by index", cluster(0, 0, 0), Request{Node: "pc-6", GPU: "1"}, "GPU-6b", nil},
		{"exact by uuid", cluster(0, 0, 0), Request{Node: "pc-6", GPU: "GPU-6b"}, "GPU-6b", nil},
		{"exact by uuid ignores case", cluster(0, 0, 0), Request{Node: "pc-6", GPU: "gpu-6B"}, "GPU-6b", nil},
		{"exact ignores load elsewhere", cluster(3, 0, 0), Request{Node: "pc-6", GPU: "0"}, "GPU-6a", nil},
		{"exact on full gpu", cluster(4, 0, 0), Request{Node: "pc-6", GPU: "0"}, "", ErrGPUFull},
		{"exact on unknown index", cluster(0, 0, 0), Request{Node: "pc-6", GPU: "2"}, "", ErrGPUNotFound},
		{"uuid of another node", cluster(0, 0, 0), Request{Node: "pc-6", GPU: "GPU-7a"}, "", ErrGPUNotFound},
		{"gpu without node", cluster(0, 0, 0), Request{GPU: "GPU-6a"}, "", ErrGPUWithoutNode},
		{"unknown node", cluster(0, 0, 0), Request{Node: "pc-9"}, "", ErrNodeNotFound},
		{"node only picks least loaded on node", cluster(2, 1, 0), Request{Node: "pc-6"}, "GPU-6b", nil},
		{"node only skips full gpu", cluster(1, 4, 0), Request{Node: "pc-6"}, "GPU-6a", nil},
		{"node only on full node", cluster(4, 4, 0), Request{Node: "pc-6"}, "", ErrNodeFull},
		{"any picks least loaded in cluster", cluster(1, 1, 2), Request{}, "GPU-6a", nil},
		{"any prefers more memory on tie", cluster(1, 1, 1), Request{}, "GPU-7a", nil},
		{"any on full cluster", cluster(4, 4, 4), Request{}, "", ErrNoCapacity},
		{"no gpus at all", nil, Request{}, "", ErrNoCapacity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := Place(tt.gpus, tt.req, LeastLoaded{})
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Place() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Place() error = %v", err)
			}
			if d.GPU.UUID != tt.wantUUID {
				t.Errorf("Place() = %s, want %s", d.GPU.UUID, tt.wantUUID)
			}
		})
	}
}

func TestPlace_decisionRecordsCandidates(t *testing.T) {
	d, err := Place(cluster(1, 4, 0), Request{}, LeastLoaded{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Strategy != "least-loaded" {
		t.Errorf("Strategy = %q, want least-loaded", d.Strategy)
	}
	got := map[string]bool{}
	for _, c := range d.Candidates {
		got[c.UUID] = true
	}
	if len(got) != 2 || !got["GPU-6a"] || !got["GPU-7a"] {
		t.Errorf("candidates = %v, want GPU-6a and GPU-7a (GPU-6b is full)", got)
	}

	d, err = Place(cluster(0, 0, 0), Request{Node: "pc-6", GPU: "0"}, LeastLoaded{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Strategy != "exact" || len(d.Candidates) != 1 {
		t.Errorf("exact decision = %+v, want strategy exact with one candidate", d)
	}
}

func TestLeastLoaded_order(t *testing.T) {
	tests := []struct {
		name       string
		candidates []GPU
		want       string
	}{
		{"fewer used slots first", []GPU{gpu("n", 0, "A", 24564, 4, 2), gpu("n", 1, "B", 24564, 4, 1)}, "B"},
		{"more memory on equal load", []GPU{gpu("n", 0, "A", 24564, 4, 1), gpu("n", 1, "B", 49140, 4, 1)}, "B"},
		{"lower index on equal load and memory", []GPU{gpu("n", 1, "B", 24564, 4, 0), gpu("n", 0, "A", 24564, 4, 0)}, "A"},
		{"node name breaks the last tie", []GPU{gpu("pc-7", 0, "B", 24564, 4, 0), gpu("pc-6", 0, "A", 24564, 4, 0)}, "A"},
		{"load wins over memory", []GPU{gpu("n", 0, "A", 49140, 4, 2), gpu("n", 1, "B", 24564, 4, 1)}, "B"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (LeastLoaded{}).Pick(tt.candidates, Request{}); got.UUID != tt.want {
				t.Errorf("Pick() = %s, want %s", got.UUID, tt.want)
			}
		})
	}
}

// SC-002: на ноде с двумя картами N нагрузок без указания карты
// распределяются с разницей в занятости не больше одного слота.
func TestLeastLoaded_spreadsAcrossGPUs(t *testing.T) {
	gpus := []GPU{gpu("pc-6", 0, "A", 24564, 4, 0), gpu("pc-6", 1, "B", 24564, 4, 0)}
	for n := 1; n <= 8; n++ {
		d, err := Place(gpus, Request{Node: "pc-6"}, LeastLoaded{})
		if err != nil {
			t.Fatalf("workload %d: %v", n, err)
		}
		for i := range gpus {
			if gpus[i].UUID == d.GPU.UUID {
				gpus[i].Workloads = append(gpus[i].Workloads, Workload{Kind: "instance"})
			}
		}
		if diff := gpus[0].Used() - gpus[1].Used(); diff > 1 || diff < -1 {
			t.Fatalf("after %d workloads used = %d/%d, want difference <= 1", n, gpus[0].Used(), gpus[1].Used())
		}
	}
	if _, err := Place(gpus, Request{Node: "pc-6"}, LeastLoaded{}); !errors.Is(err, ErrNodeFull) {
		t.Errorf("9th workload error = %v, want ErrNodeFull", err)
	}
}

func TestPlace_doesNotModifyInput(t *testing.T) {
	gpus := []GPU{gpu("n", 1, "B", 24564, 4, 0), gpu("n", 0, "A", 24564, 4, 0)}
	if _, err := Place(gpus, Request{}, LeastLoaded{}); err != nil {
		t.Fatal(err)
	}
	if gpus[0].UUID != "B" || gpus[1].UUID != "A" {
		t.Errorf("input order changed: %s, %s", gpus[0].UUID, gpus[1].UUID)
	}
}

func TestNew(t *testing.T) {
	if s, err := New("least-loaded"); err != nil || s.Name() != "least-loaded" {
		t.Errorf("New(least-loaded) = %v, %v", s, err)
	}
	if _, err := New("round-robin"); err == nil {
		t.Error("New(round-robin) = nil error")
	}
}

package gpu

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/k8s/podspec"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestParseSMI(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    []Card
		wantErr string
	}{
		{
			name: "one card from the stand",
			out:  "0, GPU-83138fc1-d198-e128-24e2-80d06cbf0749, NVIDIA RTX A5000, 24564\n",
			want: []Card{{0, "GPU-83138fc1-d198-e128-24e2-80d06cbf0749", "NVIDIA RTX A5000", 24564}},
		},
		{
			name: "two cards, blank lines and spaces",
			out:  "\n 0, GPU-a, NVIDIA RTX A5000, 24564 \n\n1,GPU-b,NVIDIA RTX 4090,24564\n",
			want: []Card{{0, "GPU-a", "NVIDIA RTX A5000", 24564}, {1, "GPU-b", "NVIDIA RTX 4090", 24564}},
		},
		{name: "no cards", out: "", want: nil},
		{name: "error text instead of csv", out: "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver.", wantErr: "want 4 fields"},
		{name: "bad index", out: "x, GPU-a, A5000, 24564", wantErr: "invalid index"},
		{name: "bad uuid", out: "0, 83138fc1, A5000, 24564", wantErr: "invalid uuid"},
		{name: "bad memory", out: "0, GPU-a, A5000, [N/A]", wantErr: "invalid memory"},
		{name: "duplicate index", out: "0, GPU-a, A5000, 1\n0, GPU-b, A5000, 1", wantErr: "duplicate gpu"},
		{name: "duplicate uuid", out: "0, GPU-a, A5000, 1\n1, GPU-a, A5000, 1", wantErr: "duplicate gpu"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseSMI(tt.out)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("cards = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("card %d = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

type fakeStore struct {
	node  string
	cards []Card
	err   error
}

func (s *fakeStore) ReplaceNode(_ context.Context, node string, cards []Card) error {
	s.node, s.cards = node, cards
	return s.err
}

// finishPod переводит под обнаружения в фазу phase, как только он появится.
func finishPod(t *testing.T, cs *fake.Clientset, name string, phase corev1.PodPhase) {
	t.Helper()
	go func() {
		for range 500 {
			p, err := cs.CoreV1().Pods("aura").Get(context.Background(), name, metav1.GetOptions{})
			if err == nil {
				p.Status.Phase = phase
				_, _ = cs.CoreV1().Pods("aura").UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

func discoverer(cs *fake.Clientset, store CardStore, logs string) *Discoverer {
	return &Discoverer{
		Kube: cs, Namespace: "aura", Image: "isaac-sim", Store: store,
		Logs: func(context.Context, string, string, string) (string, error) {
			return logs, nil
		},
		Timeout: 5 * time.Second, Interval: 5 * time.Millisecond,
	}
}

func TestDiscoverNode(t *testing.T) {
	// Под от прерванного обнаружения: DiscoverNode должен его заменить.
	stale := podspec.DiscoveryPod("aura", "etu-pc-6", "old-image")
	cs := fake.NewClientset(stale)
	store := &fakeStore{}
	d := discoverer(cs, store, "0, GPU-a, NVIDIA RTX A5000, 24564\n1, GPU-b, NVIDIA RTX A5000, 24564\n")
	finishPod(t, cs, "aura-gpu-discovery-etu-pc-6", corev1.PodSucceeded)

	cards, err := d.DiscoverNode(context.Background(), "etu-pc-6")
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 2 || store.node != "etu-pc-6" || len(store.cards) != 2 {
		t.Errorf("cards = %+v, stored %s %+v", cards, store.node, store.cards)
	}
	if _, err := cs.CoreV1().Pods("aura").Get(context.Background(), "aura-gpu-discovery-etu-pc-6", metav1.GetOptions{}); err == nil {
		t.Error("discovery pod is not deleted after discovery")
	}
	var created bool
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "pods" {
			created = true
		}
	}
	if !created {
		t.Error("discovery pod was not created")
	}
}

func TestDiscoverNode_failures(t *testing.T) {
	tests := []struct {
		name     string
		phase    corev1.PodPhase
		logs     string
		storeErr error
		wantErr  string
	}{
		{"pod failed", corev1.PodFailed, "nvidia-smi: not found", nil, "failed: nvidia-smi: not found"},
		{"unparsable output", corev1.PodSucceeded, "garbage", nil, "failed to parse"},
		{"store error", corev1.PodSucceeded, "0, GPU-a, A5000, 24564", errors.New("db down"), "failed to save"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fake.NewClientset()
			store := &fakeStore{err: tt.storeErr}
			finishPod(t, cs, "aura-gpu-discovery-n", tt.phase)
			_, err := discoverer(cs, store, tt.logs).DiscoverNode(context.Background(), "n")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
			if tt.storeErr == nil && store.node != "" {
				t.Error("cards were stored after a failed discovery")
			}
		})
	}
}

func TestDiscoverNode_timeout(t *testing.T) {
	cs := fake.NewClientset()
	d := discoverer(cs, &fakeStore{}, "")
	d.Timeout = 50 * time.Millisecond
	_, err := d.DiscoverNode(context.Background(), "n")
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("error = %v, want timeout", err)
	}
	if _, err := cs.CoreV1().Pods("aura").Get(context.Background(), "aura-gpu-discovery-n", metav1.GetOptions{}); err == nil {
		t.Error("discovery pod is not deleted after timeout")
	}
}

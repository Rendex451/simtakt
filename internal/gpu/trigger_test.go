package gpu

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/tools/cache"
)

type countingDiscoverer struct {
	mu    sync.Mutex
	calls map[string]int
	fail  int // сколько первых вызовов завершаются ошибкой
	done  chan string
}

func (c *countingDiscoverer) DiscoverNode(_ context.Context, node string) ([]Card, error) {
	c.mu.Lock()
	c.calls[node]++
	n := c.calls[node]
	c.mu.Unlock()
	c.done <- node
	if n <= c.fail {
		return nil, errors.New("pod did not finish")
	}
	return nil, nil
}

func newCounting(fail int) *countingDiscoverer {
	return &countingDiscoverer{calls: map[string]int{}, fail: fail, done: make(chan string, 100)}
}

func TestNodeDiscovery_handler(t *testing.T) {
	tests := []struct {
		name       string
		event      func(h cache.ResourceEventHandler)
		wantQueued int
	}{
		{"ready node added", func(h cache.ResourceEventHandler) { h.OnAdd(readyNode("pc-6", true), true) }, 1},
		{"not ready node added", func(h cache.ResourceEventHandler) { h.OnAdd(readyNode("pc-6", false), false) }, 0},
		{"node became ready", func(h cache.ResourceEventHandler) {
			h.OnUpdate(readyNode("pc-6", false), readyNode("pc-6", true))
		}, 1},
		{"ready node updated", func(h cache.ResourceEventHandler) {
			h.OnUpdate(readyNode("pc-6", true), readyNode("pc-6", true))
		}, 0},
		{"node went not ready", func(h cache.ResourceEventHandler) {
			h.OnUpdate(readyNode("pc-6", true), readyNode("pc-6", false))
		}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := NewNodeDiscovery(newCounting(0), 3)
			tt.event(n.Handler())
			if got := n.queue.Len(); got != tt.wantQueued {
				t.Errorf("queued = %d, want %d", got, tt.wantQueued)
			}
		})
	}
}

func TestNodeDiscovery_deduplicates(t *testing.T) {
	n := NewNodeDiscovery(newCounting(0), 3)
	n.Enqueue("pc-6")
	n.Enqueue("pc-6")
	n.Enqueue("pc-7")
	if got := n.queue.Len(); got != 2 {
		t.Errorf("queued = %d, want 2", got)
	}
}

func waitCalls(t *testing.T, c *countingDiscoverer, n int) {
	t.Helper()
	for range n {
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
			t.Fatal("discovery was not called")
		}
	}
}

func TestNodeDiscovery_retriesFailures(t *testing.T) {
	c := newCounting(2)
	n := NewNodeDiscovery(c, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	n.Enqueue("pc-6")
	waitCalls(t, c, 3) // две ошибки и успех
	select {
	case <-c.done:
		t.Fatal("discovery repeated after success")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestNodeDiscovery_givesUp(t *testing.T) {
	c := newCounting(100)
	n := NewNodeDiscovery(c, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)

	n.Enqueue("pc-6")
	waitCalls(t, c, 3) // первая попытка и два повтора
	select {
	case <-c.done:
		t.Fatal("discovery retried beyond maxRetries")
	case <-time.After(200 * time.Millisecond):
	}
}

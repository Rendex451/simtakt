package gpu

import (
	"context"
	"log/slog"

	"aura-mngr/internal/k8s"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

// NodeDiscoverer обнаруживает карты одной ноды.
type NodeDiscoverer interface {
	DiscoverNode(ctx context.Context, node string) ([]Card, error)
}

// NodeDiscovery ставит ноды в очередь на обнаружение карт и обрабатывает
// её. Очередь не держит одну ноду дважды и повторяет неудачные попытки с
// нарастающей паузой.
type NodeDiscovery struct {
	discoverer NodeDiscoverer
	queue      workqueue.TypedRateLimitingInterface[string]
	maxRetries int
}

func NewNodeDiscovery(d NodeDiscoverer, maxRetries int) *NodeDiscovery {
	return &NodeDiscovery{
		discoverer: d,
		queue:      workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		maxRetries: maxRetries,
	}
}

// Enqueue ставит ноду в очередь: при старте, при появлении ноды и по
// запросу администратора.
func (n *NodeDiscovery) Enqueue(node string) {
	n.queue.Add(node)
}

// Handler — обработчик informer GPU-нод. Подписанный до старта informer,
// он ставит в очередь и ноды, которые уже есть в кластере. Нода попадает в
// очередь, когда она готова: под обнаружения на неготовой ноде не запустится.
func (n *NodeDiscovery) Handler() cache.ResourceEventHandler {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if node, ok := obj.(*corev1.Node); ok && k8s.NodeReady(node) {
				n.Enqueue(node.Name)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			old, ok1 := oldObj.(*corev1.Node)
			cur, ok2 := newObj.(*corev1.Node)
			if ok1 && ok2 && !k8s.NodeReady(old) && k8s.NodeReady(cur) {
				n.Enqueue(cur.Name)
			}
		},
	}
}

// Run обрабатывает очередь, пока не отменён ctx.
func (n *NodeDiscovery) Run(ctx context.Context) {
	go func() {
		<-ctx.Done()
		n.queue.ShutDown()
	}()
	for n.process(ctx) {
	}
}

func (n *NodeDiscovery) process(ctx context.Context) bool {
	node, shutdown := n.queue.Get()
	if shutdown {
		return false
	}
	defer n.queue.Done(node)

	if _, err := n.discoverer.DiscoverNode(ctx, node); err != nil {
		if n.queue.NumRequeues(node) < n.maxRetries {
			slog.Warn("gpu discovery failed, will retry", slog.String("node", node), slog.Any("error", err))
			n.queue.AddRateLimited(node)
			return true
		}
		slog.Error("gpu discovery failed", slog.String("node", node), slog.Any("error", err))
	}
	n.queue.Forget(node)
	return true
}

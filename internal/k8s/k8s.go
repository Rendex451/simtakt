// Package k8s — клиент Kubernetes API, informers подов и Job SimTakt и GPU-нод.
package k8s

import (
	"context"
	"fmt"
	"time"

	"simtakt/internal/k8s/podspec"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

// LabelGPUNode — метка GPU-нод, её ставит установка агента k3s.
const LabelGPUNode = "aura.dev/gpu"

var (
	managedPods = labels.Set{podspec.LabelManagedBy: podspec.ManagedByAURA}.AsSelector()
	gpuNodes    = labels.Set{LabelGPUNode: "true"}.AsSelector()
)

// NewClient создаёт клиент Kubernetes. Пустой kubeconfig — конфигурация
// ServiceAccount пода (менеджер в кластере); иначе — файл kubeconfig
// (разработка вне кластера). rest.Config нужен для pods/exec.
func NewClient(kubeconfig string) (kubernetes.Interface, *rest.Config, error) {
	var (
		cfg *rest.Config
		err error
	)
	if kubeconfig == "" {
		cfg, err = rest.InClusterConfig()
	} else {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build kubernetes config: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}
	return cs, cfg, nil
}

// Cache держит в памяти поды и Job SimTakt в namespace менеджера и GPU-ноды кластера.
// Источник правды — Kubernetes; кэш восстанавливается из него при старте.
type Cache struct {
	pods  cache.SharedIndexInformer
	nodes cache.SharedIndexInformer
	jobs  cache.SharedIndexInformer

	podFactory  informers.SharedInformerFactory
	nodeFactory informers.SharedInformerFactory
}

// NewCache создаёт informers. Они начинают работать после Start.
func NewCache(cs kubernetes.Interface, namespace string, resync time.Duration) *Cache {
	podFactory := informers.NewSharedInformerFactoryWithOptions(cs, resync,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = managedPods.String() }),
	)
	nodeFactory := informers.NewSharedInformerFactoryWithOptions(cs, resync,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = gpuNodes.String() }),
	)
	return &Cache{
		pods:        podFactory.Core().V1().Pods().Informer(),
		jobs:        podFactory.Batch().V1().Jobs().Informer(),
		nodes:       nodeFactory.Core().V1().Nodes().Informer(),
		podFactory:  podFactory,
		nodeFactory: nodeFactory,
	}
}

// Start запускает informers и ждёт первичной синхронизации кэша.
func (c *Cache) Start(ctx context.Context) error {
	c.podFactory.Start(ctx.Done())
	c.nodeFactory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), c.pods.HasSynced, c.nodes.HasSynced, c.jobs.HasSynced) {
		return fmt.Errorf("failed to sync kubernetes cache: %w", ctx.Err())
	}
	return nil
}

// Pods — поды SimTakt из кэша.
func (c *Cache) Pods() corelisters.PodLister {
	return corelisters.NewPodLister(c.pods.GetIndexer())
}

// Nodes — GPU-ноды из кэша.
func (c *Cache) Nodes() corelisters.NodeLister {
	return corelisters.NewNodeLister(c.nodes.GetIndexer())
}

// OnPod подписывает обработчик на изменения подов SimTakt. Подписываться
// нужно до Start, чтобы обработчик увидел и поды, уже существующие в кластере.
func (c *Cache) OnPod(h cache.ResourceEventHandler) error {
	_, err := c.pods.AddEventHandler(h)
	return err
}

// OnNode подписывает обработчик на изменения GPU-нод.
func (c *Cache) OnNode(h cache.ResourceEventHandler) error {
	_, err := c.nodes.AddEventHandler(h)
	return err
}

// OnJob подписывает обработчик на Job SimTakt до запуска кэша.
func (c *Cache) OnJob(h cache.ResourceEventHandler) error {
	_, err := c.jobs.AddEventHandler(h)
	return err
}

// NodeReady сообщает, готова ли нода по условию Ready.
func NodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

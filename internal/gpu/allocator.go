package gpu

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"aura-mngr/internal/k8s"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
)

// ErrNodeNotReady — указанная нода есть, но не готова принимать нагрузку.
var ErrNodeNotReady = errors.New("node is not ready")

// ErrWorkloadExists — ID уже занят подом или резервом любого типа нагрузки.
var ErrWorkloadExists = errors.New("workload id already exists")

// Records — учёт карт (таблица gpus).
type Records interface {
	List(ctx context.Context) ([]Record, error)
}

// Reservation — слот карты, занятый до появления пода нагрузки.
type Reservation struct {
	Workload placement.Workload
	Node     string
	GPUUUID  string
	GPUIndex int
	Expires  time.Time
	// ReplacesPod — UID пода, который пересоздаётся на той же карте. Пока
	// резерв есть, этот под слота не занимает: его занимает резерв, и слот
	// не уходит другой нагрузке, пока старый под удаляется, а новый ещё не
	// создан.
	ReplacesPod types.UID
}

// Allocator выбирает карту для новой нагрузки и резервирует на ней слот.
// Занятость считается заново при каждом выборе: из подов AURA в кэше
// informer плюс резервы, ещё не ставшие подами. Поэтому учёт переживает
// перезапуск менеджера: после него резервов нет, а поды на месте.
type Allocator struct {
	records  Records
	pods     corelisters.PodLister
	nodes    corelisters.NodeLister
	strategy placement.Strategy
	ttl      time.Duration
	now      func() time.Time

	mu       sync.Mutex
	reserved map[string]Reservation // по ID нагрузки
}

func NewAllocator(records Records, pods corelisters.PodLister, nodes corelisters.NodeLister, strategy placement.Strategy, ttl time.Duration) *Allocator {
	return &Allocator{
		records:  records,
		pods:     pods,
		nodes:    nodes,
		strategy: strategy,
		ttl:      ttl,
		now:      time.Now,
		reserved: map[string]Reservation{},
	}
}

// Reserve выбирает карту по режиму размещения и стратегии и занимает на ней
// слот для нагрузки w. Выбор и резерв выполняются под одним мьютексом, поэтому
// параллельные запросы не занимают один слот дважды.
func (a *Allocator) Reserve(ctx context.Context, req placement.Request, w placement.Workload) (Reservation, placement.Decision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if _, dup := a.reserved[w.ID]; dup {
		return Reservation{}, placement.Decision{}, fmt.Errorf("%w: %s", ErrWorkloadExists, w.ID)
	}
	pods, err := a.pods.List(labels.Everything())
	if err != nil {
		return Reservation{}, placement.Decision{}, err
	}
	for _, p := range pods {
		if p.Labels[podspec.LabelID] == w.ID {
			return Reservation{}, placement.Decision{}, fmt.Errorf("%w: %s", ErrWorkloadExists, w.ID)
		}
	}
	s, err := a.state(ctx)
	if err != nil {
		return Reservation{}, placement.Decision{}, err
	}
	if req.Node != "" && s.notReady[req.Node] {
		return Reservation{}, placement.Decision{}, fmt.Errorf("%w: %s", ErrNodeNotReady, req.Node)
	}
	d, err := placement.Place(s.placeable, req, a.strategy)
	if err != nil {
		return Reservation{}, placement.Decision{}, err
	}
	r := Reservation{
		Workload: w,
		Node:     d.GPU.Node,
		GPUUUID:  d.GPU.UUID,
		GPUIndex: d.GPU.Index,
		Expires:  a.now().Add(a.ttl),
	}
	a.reserved[w.ID] = r
	return r, d, nil
}

// Release снимает резерв нагрузки, если он есть: под не создан или уже
// появился в кэше.
func (a *Allocator) Release(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.reserved, id)
}

// Retain держит выбранную карту Job до появления пода или явного Release.
// Выбор уже сохранён в jobs; резерв восстанавливается до приёма запросов API.
func (a *Allocator) Retain(r Reservation) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r.Expires = time.Time{}
	a.reserved[r.Workload.ID] = r
}

// ObservePod снимает резерв, ставший подом. Вызывается из обработчика
// событий informer подов.
func (a *Allocator) ObservePod(p *corev1.Pod) {
	id := p.Labels[podspec.LabelID]
	if id == "" || p.Annotations[podspec.AnnotationGPUUUID] == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.reserved[id]; ok && r.ReplacesPod != p.UID {
		delete(a.reserved, id)
	}
}

// Hold занимает слот на карте пода p, который будет пересоздан с тем же ID
// нагрузки (перезапуск инстанса). Слот держится, пока не появится новый под,
// и снимается по Release или TTL.
func (a *Allocator) Hold(p *corev1.Pod) (Reservation, error) {
	uuid := p.Annotations[podspec.AnnotationGPUUUID]
	if uuid == "" {
		return Reservation{}, fmt.Errorf("pod %s has no gpu annotation", p.Name)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	w := workloadOf(p)
	// Резерв создания мог ещё не сняться: обработчик informer вызывается
	// после обновления кэша. Под уже есть, и такой резерв заменяется.
	if prev, ok := a.reserved[w.ID]; ok && prev.ReplacesPod != "" {
		return Reservation{}, fmt.Errorf("workload %s is already being recreated", w.ID)
	}
	r := Reservation{
		Workload:    w,
		Node:        p.Spec.NodeSelector[corev1.LabelHostname],
		GPUUUID:     uuid,
		Expires:     a.now().Add(a.ttl),
		ReplacesPod: p.UID,
	}
	a.reserved[w.ID] = r
	return r, nil
}

// State — карты, доступные для размещения, с текущей занятостью.
func (a *Allocator) State(ctx context.Context) ([]placement.GPU, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, err := a.state(ctx)
	return s.placeable, err
}

// Usage — карта из учёта и нагрузки, занимающие её слоты.
type Usage struct {
	Record
	Workloads []placement.Workload
}

// Usage — все карты учёта, включая пропавшие и карты неготовых нод, с их
// занятостью (для GET /nodes).
func (a *Allocator) Usage(ctx context.Context) ([]Usage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, err := a.state(ctx)
	return s.usage, err
}

type snapshot struct {
	// placeable — активные карты готовых нод: в размещении участвуют только они.
	placeable []placement.GPU
	usage     []Usage
	notReady  map[string]bool
}

// state собирает занятость карт. Вызывается под a.mu.
func (a *Allocator) state(ctx context.Context) (snapshot, error) {
	records, err := a.records.List(ctx)
	if err != nil {
		return snapshot{}, fmt.Errorf("failed to list gpus: %w", err)
	}
	nodes, err := a.nodes.List(labels.Everything())
	if err != nil {
		return snapshot{}, fmt.Errorf("failed to list nodes: %w", err)
	}
	ready := map[string]bool{}
	notReady := map[string]bool{}
	for _, n := range nodes {
		if k8s.NodeReady(n) {
			ready[n.Name] = true
		} else {
			notReady[n.Name] = true
		}
	}

	workloads := map[string][]placement.Workload{}
	pods, err := a.pods.List(labels.Everything())
	if err != nil {
		return snapshot{}, fmt.Errorf("failed to list pods: %w", err)
	}
	replaced := map[types.UID]bool{}
	for _, r := range a.reserved {
		if r.ReplacesPod != "" {
			replaced[r.ReplacesPod] = true
		}
	}
	seen := map[string]bool{}
	for _, p := range pods {
		uuid := p.Annotations[podspec.AnnotationGPUUUID]
		if uuid == "" || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		// Слот пересоздаваемого пода считается по его резерву.
		if replaced[p.UID] {
			continue
		}
		w := workloadOf(p)
		seen[w.ID] = true
		workloads[uuid] = append(workloads[uuid], w)
	}

	now := a.now()
	for id, r := range a.reserved {
		if !r.Expires.IsZero() && !now.Before(r.Expires) {
			slog.Warn("gpu reservation expired without a pod",
				slog.String("workload_id", id), slog.String("gpu_uuid", r.GPUUUID))
			delete(a.reserved, id)
			continue
		}
		// Под уже есть, а событие informer ещё не обработано: слот
		// считается по поду, резерв больше не нужен.
		if seen[id] {
			delete(a.reserved, id)
			continue
		}
		workloads[r.GPUUUID] = append(workloads[r.GPUUUID], r.Workload)
	}

	s := snapshot{notReady: notReady}
	for _, r := range records {
		ws := workloads[r.UUID]
		sort.Slice(ws, func(i, j int) bool { return ws[i].ID < ws[j].ID })
		s.usage = append(s.usage, Usage{Record: r, Workloads: ws})
		// Карта участвует в размещении, только если она найдена последним
		// обнаружением и её нода есть в кластере и готова.
		if r.State != StateActive || !ready[r.Node] {
			continue
		}
		s.placeable = append(s.placeable, placement.GPU{
			Node: r.Node, Index: r.Index, UUID: r.UUID, Name: r.Name,
			MemoryTotalMB: r.MemoryTotalMB, Slots: r.Slots, Workloads: ws,
		})
	}
	return s, nil
}

func workloadOf(p *corev1.Pod) placement.Workload {
	id := p.Labels[podspec.LabelID]
	if id == "" {
		id = p.Namespace + "/" + p.Name
	}
	return placement.Workload{
		Kind:  p.Labels[podspec.LabelKind],
		ID:    id,
		Name:  p.Labels[podspec.LabelName],
		Class: p.Labels[podspec.LabelClass],
	}
}

// Package placement выбирает карту для нагрузки по стратегии размещения.
// Пакет не зависит от Kubernetes: его используют менеджер и, в будущем, плагин
// планировщика и симулятор.
package placement

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Ошибки размещения. Вызывающий переводит их в коды HTTP (contracts/api.md).
var (
	// ErrGPUWithoutNode — карта указана без ноды; запрос всегда называет
	// ноду явно (FR-026).
	ErrGPUWithoutNode = errors.New("gpu_id requires node_id")
	ErrNodeNotFound   = errors.New("node not found")
	ErrGPUNotFound    = errors.New("gpu not found on node")
	// ErrGPUFull — на указанной карте нет свободного слота. Нагрузка не
	// переносится молча на другую карту.
	ErrGPUFull = errors.New("gpu has no free slots")
	// ErrNodeFull — на указанной ноде нет карты со свободным слотом.
	ErrNodeFull = errors.New("node has no free slots")
	// ErrNoCapacity — свободных слотов нет во всём кластере.
	ErrNoCapacity = errors.New("no free slots in cluster")
)

// Workload — нагрузка, занимающая слот карты.
type Workload struct {
	Kind  string // instance, job
	ID    string
	Name  string
	Class string // session, training
}

// GPU — карта, доступная для размещения, с текущей занятостью.
type GPU struct {
	Node          string
	Index         int
	UUID          string
	Name          string
	MemoryTotalMB int
	Slots         int
	Workloads     []Workload
}

func (g GPU) Used() int { return len(g.Workloads) }
func (g GPU) Free() int { return g.Slots - g.Used() }

// Request — что указал пользователь. GPU — индекс карты на ноде или её UUID.
type Request struct {
	Node  string
	GPU   string
	Class string
}

// Strategy выбирает одну карту из кандидатов. Кандидатов всегда не меньше
// одного, и у каждого есть свободный слот.
type Strategy interface {
	Name() string
	Pick(candidates []GPU, req Request) GPU
}

// Decision — выбранная карта и кандидаты, из которых её выбирали (для
// журнала событий).
type Decision struct {
	GPU        GPU
	Candidates []GPU
	Strategy   string
}

// Place применяет режим размещения к картам кластера:
//   - Node и GPU — ровно эта карта или ошибка;
//   - только Node — лучшая карта этой ноды по стратегии;
//   - ничего — лучшая карта кластера по стратегии.
func Place(gpus []GPU, req Request, s Strategy) (Decision, error) {
	if req.GPU != "" && req.Node == "" {
		return Decision{}, ErrGPUWithoutNode
	}

	pool := gpus
	if req.Node != "" {
		pool = nil
		for _, g := range gpus {
			if g.Node == req.Node {
				pool = append(pool, g)
			}
		}
		if len(pool) == 0 {
			return Decision{}, fmt.Errorf("%w: %s", ErrNodeNotFound, req.Node)
		}
	}

	if req.GPU != "" {
		g, ok := findGPU(pool, req.GPU)
		if !ok {
			return Decision{}, fmt.Errorf("%w: %s/%s", ErrGPUNotFound, req.Node, req.GPU)
		}
		if g.Free() <= 0 {
			return Decision{}, fmt.Errorf("%w: %s/%s (%d of %d used)", ErrGPUFull, g.Node, g.UUID, g.Used(), g.Slots)
		}
		return Decision{GPU: g, Candidates: []GPU{g}, Strategy: "exact"}, nil
	}

	var candidates []GPU
	for _, g := range pool {
		if g.Free() > 0 {
			candidates = append(candidates, g)
		}
	}
	if len(candidates) == 0 {
		if req.Node != "" {
			return Decision{}, fmt.Errorf("%w: %s", ErrNodeFull, req.Node)
		}
		return Decision{}, ErrNoCapacity
	}
	return Decision{GPU: s.Pick(candidates, req), Candidates: candidates, Strategy: s.Name()}, nil
}

// findGPU ищет карту по индексу на ноде или по UUID.
func findGPU(pool []GPU, id string) (GPU, bool) {
	if idx, err := strconv.Atoi(id); err == nil {
		for _, g := range pool {
			if g.Index == idx {
				return g, true
			}
		}
		return GPU{}, false
	}
	for _, g := range pool {
		if strings.EqualFold(g.UUID, id) {
			return g, true
		}
	}
	return GPU{}, false
}

// LeastLoaded — карта с наименьшим числом занятых слотов; при равенстве —
// с большим объёмом памяти, затем с меньшим индексом. Последний ключ — имя
// ноды, чтобы выбор не зависел от порядка карт на входе.
type LeastLoaded struct{}

func (LeastLoaded) Name() string { return "least-loaded" }

func (LeastLoaded) Pick(candidates []GPU, _ Request) GPU {
	sorted := append([]GPU(nil), candidates...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Used() != b.Used() {
			return a.Used() < b.Used()
		}
		if a.MemoryTotalMB != b.MemoryTotalMB {
			return a.MemoryTotalMB > b.MemoryTotalMB
		}
		if a.Index != b.Index {
			return a.Index < b.Index
		}
		return a.Node < b.Node
	})
	return sorted[0]
}

// New возвращает стратегию по имени из конфигурации (PLACEMENT_STRATEGY).
func New(name string) (Strategy, error) {
	switch name {
	case LeastLoaded{}.Name():
		return LeastLoaded{}, nil
	}
	return nil, fmt.Errorf("unknown placement strategy %q", name)
}

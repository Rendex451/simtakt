package instance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aura-mngr/internal/gpu"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
)

var (
	ErrNotFound  = errors.New("instance not found")
	ErrForbidden = errors.New("only the owner or an admin may change this instance")
	ErrInvalid   = errors.New("invalid instance request")
	// ErrNotRunning — у инстанса нет пода, перезапускать нечего.
	ErrNotRunning = errors.New("instance has no pod")
	// ErrProdRequiresAdmin — инстанс в prod создаёт только admin.
	ErrProdRequiresAdmin = errors.New("forbidden: prod requires admin")
	ErrBusy              = errors.New("instance operation is already in progress")
)

var (
	requestedIDPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)
	// Имя хранится в метке и оканчивается буквой или цифрой.
	namePattern       = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,47}[A-Za-z0-9])?$`)
	assetPattern      = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*/$`)
	snapshotIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// Allocator резервирует слоты карт (gpu.Allocator).
type Allocator interface {
	Reserve(ctx context.Context, req placement.Request, w placement.Workload) (gpu.Reservation, placement.Decision, error)
	Hold(p *corev1.Pod) (gpu.Reservation, error)
	Release(id string)
}

// AssetChecker проверяет, что префиксы ассетов есть в S3 (asset.Service).
type AssetChecker interface {
	CheckPrefixes(ctx context.Context, prefixes []string) error
}

// SnapshotInfo — то, что инстанс берёт из снапшота, если запрос этого не задал.
type SnapshotInfo struct {
	Name     string
	Env      string
	Assets   []string
	HasScene bool
	// Warning — снапшот сделан на другой минорной версии Isaac Sim.
	Warning string
}

// SnapshotLookup находит снапшот и проверяет совместимость его версии
// (snapshot.Resolver).
type SnapshotLookup interface {
	Lookup(ctx context.Context, sid string) (SnapshotInfo, error)
}

// EventLog — журнал событий (repository.Events).
type EventLog interface {
	Record(ctx context.Context, e repository.Event) error
}

type Config struct {
	Namespace     string
	IsaacSimImage string
	RcloneImage   string
	IsaacSimUID   int
	KitCacheMode  string
	// PodTimeout — сколько ждать удаления старого пода при перезапуске.
	PodTimeout time.Duration
}

// Actor — пользователь, от имени которого выполняется действие.
type Actor struct {
	Username string
	Admin    bool
}

type CreateRequest struct {
	RequestedID    string
	InputSnapshot  string
	ProjectVersion string
	Name           string
	Env            string
	Owner          string
	// Admin — владелец admin: только он создаёт инстансы в prod.
	Admin      bool
	NodeID     string
	GPUID      string
	SnapshotID string
	Assets     []string
	Restart    string
	// snapshotHasScene приходит из метаданных снапшота, а не от клиента.
	snapshotHasScene bool
}

// Instance — инстанс, каким его отдаёт API.
type Instance struct {
	ID         string
	Name       string
	Env        string
	Owner      string
	Status     string
	Reason     string
	Node       string
	GPUUUID    string
	GPUIndex   int
	PodIP      string
	SnapshotID string
	Restarts   int32
	CreatedAt  time.Time
	// Warning — предупреждение о совместимости снапшота; только в ответе Create.
	Warning string
}

// pending — инстанс, у которого ещё нет пода в кэше: под создаётся или его
// создание не удалось.
type pending struct {
	inst Instance
	// override — удаление и его ошибки имеют приоритет над старым подом в кэше.
	override   bool
	deleted    bool
	deletedUID types.UID
}

// operation связывает фоновое создание/перезапуск с запросом удаления.
// Поля читаются под s.mu; done закрывается после завершения запроса к k8s.
type operation struct {
	done            chan struct{}
	deleting        bool
	pod             *corev1.Pod
	observedDeletes map[types.UID]bool
}

type Service struct {
	kube      kubernetes.Interface
	pods      corelisters.PodLister
	alloc     Allocator
	assets    AssetChecker
	snapshots SnapshotLookup
	events    EventLog
	cfg       Config
	now       func() time.Time
	newID     func() string
	// http и sceneURL — доступ к scene_server подов; в тестах подменяются.
	http     *http.Client
	sceneURL func(podIP string) string

	mu         sync.Mutex
	pending    map[string]*pending
	operations map[string]*operation

	bg sync.WaitGroup
}

func New(kube kubernetes.Interface, pods corelisters.PodLister, alloc Allocator, assets AssetChecker, snapshots SnapshotLookup,
	events EventLog, cfg Config) *Service {
	return &Service{
		kube: kube, pods: pods, alloc: alloc, assets: assets, snapshots: snapshots, events: events, cfg: cfg,
		now: time.Now, newID: randomID,
		http:       &http.Client{Timeout: 5 * time.Minute},
		sceneURL:   sceneServerURL,
		pending:    map[string]*pending{},
		operations: map[string]*operation{},
	}
}

func randomID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func validate(req CreateRequest) error {
	var errs []error
	if !namePattern.MatchString(req.Name) {
		errs = append(errs, fmt.Errorf("name %q must match %s", req.Name, namePattern))
	}
	if req.Env != "dev" && req.Env != "prod" {
		errs = append(errs, fmt.Errorf(`env must be "dev" or "prod", got %q`, req.Env))
	}
	if req.SnapshotID != "" && !snapshotIDPattern.MatchString(req.SnapshotID) {
		errs = append(errs, fmt.Errorf("snapshot_id %q must match %s", req.SnapshotID, snapshotIDPattern))
	}
	seen := map[string]bool{}
	for _, a := range req.Assets {
		if !assetPattern.MatchString(a) || strings.Contains("/"+a, "/../") || strings.Contains("/"+a, "/./") {
			errs = append(errs, fmt.Errorf("asset prefix %q must be a relative path ending with /", a))
		}
		if seen[a] {
			errs = append(errs, fmt.Errorf("asset prefix %q is listed twice", a))
		}
		seen[a] = true
	}
	if req.Restart != "" && req.Restart != podspec.RestartOnFailure && req.Restart != podspec.RestartAlways {
		errs = append(errs, fmt.Errorf("restart must be %q or %q, got %q", podspec.RestartOnFailure, podspec.RestartAlways, req.Restart))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

func (s *Service) session(id string, req CreateRequest, r gpu.Reservation) podspec.Session {
	return podspec.Session{
		InputSnapshot: req.InputSnapshot, ProjectVersion: req.ProjectVersion, Namespace: s.cfg.Namespace, ID: id, Name: req.Name, Env: req.Env, Owner: req.Owner,
		Node: r.Node, GPUUUID: r.GPUUUID, GPUIndex: r.GPUIndex,
		SnapshotID: req.SnapshotID, SnapshotHasScene: req.snapshotHasScene, Assets: req.Assets, Restart: req.Restart,
		CreatedAt:     s.now(),
		IsaacSimImage: s.cfg.IsaacSimImage, RcloneImage: s.cfg.RcloneImage,
		IsaacSimUID: s.cfg.IsaacSimUID, KitCacheMode: s.cfg.KitCacheMode,
	}
}

// Create резервирует карту и сразу возвращает инстанс в статусе creating;
// под создаётся в фоне (FR-002).
func (s *Service) Create(ctx context.Context, req CreateRequest) (Instance, error) {
	// Инстанс из снапшота открывается на любой ноде; пустые name, env и
	// assets запроса берутся из снапшота.
	var warning string
	if req.SnapshotID != "" && snapshotIDPattern.MatchString(req.SnapshotID) {
		info, err := s.snapshots.Lookup(ctx, req.SnapshotID)
		if err != nil {
			return Instance{}, err
		}
		if req.Name == "" {
			req.Name = info.Name
		}
		if req.Env == "" {
			req.Env = info.Env
		}
		if len(req.Assets) == 0 {
			req.Assets = info.Assets
		}
		warning = info.Warning
		req.snapshotHasScene = info.HasScene
	}
	if req.Env == "" {
		req.Env = "dev"
	}
	if req.Env == "prod" && !req.Admin {
		return Instance{}, ErrProdRequiresAdmin
	}
	if err := validate(req); err != nil {
		return Instance{}, err
	}
	id := req.RequestedID
	if id == "" {
		id = s.uniqueID()
	} else {
		if !requestedIDPattern.MatchString(id) {
			return Instance{}, ErrInvalid
		}
		if _, err := s.Get(ctx, id); err == nil {
			return Instance{}, ErrBusy
		} else if !errors.Is(err, ErrNotFound) {
			return Instance{}, err
		}
	}

	// Пробная сборка пода ловит значения, недопустимые в метках (например,
	// имя пользователя), до того как занят слот.
	if _, err := podspec.SessionPod(s.session(id, req, gpu.Reservation{Node: "node", GPUUUID: "GPU-0"})); err != nil {
		return Instance{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if req.InputSnapshot == "" {
		if err := s.assets.CheckPrefixes(ctx, req.Assets); err != nil {
			return Instance{}, err
		}
	}

	r, d, err := s.alloc.Reserve(ctx, placement.Request{Node: req.NodeID, GPU: req.GPUID, Class: podspec.ClassSession},
		placement.Workload{Kind: podspec.KindInstance, ID: id, Name: req.Name, Class: podspec.ClassSession})
	if err != nil {
		return Instance{}, err
	}
	sess := s.session(id, req, r)
	pod, err := podspec.SessionPod(sess)
	if err != nil {
		s.alloc.Release(id)
		return Instance{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	s.record(repository.Event{Kind: podspec.KindInstance, ObjectID: id, Type: "reserved", Node: r.Node, GPUUUID: r.GPUUUID,
		Payload: decisionPayload(d, req)})

	inst := Instance{
		ID: id, Name: req.Name, Env: req.Env, Owner: req.Owner, Status: StatusCreating,
		Node: r.Node, GPUUUID: r.GPUUUID, GPUIndex: r.GPUIndex, SnapshotID: req.SnapshotID, CreatedAt: sess.CreatedAt,
	}
	s.mu.Lock()
	s.pending[id] = &pending{inst: inst}
	op := &operation{done: make(chan struct{})}
	s.operations[id] = op
	s.mu.Unlock()

	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		defer s.finishOperation(id, op)
		s.createPod(inst, pod, op)
	}()
	slog.Info("instance creation started", slog.String("instance_id", id), slog.String("node", r.Node), slog.String("gpu_uuid", r.GPUUUID))
	out := inst
	out.Warning = warning
	return out, nil
}

func (s *Service) uniqueID() string {
	for {
		id := s.newID()
		s.mu.Lock()
		_, busy := s.pending[id]
		s.mu.Unlock()
		if !busy && s.podOf(id) == nil {
			return id
		}
	}
}

func decisionPayload(d placement.Decision, req CreateRequest) map[string]any {
	candidates := make([]map[string]any, 0, len(d.Candidates))
	for _, c := range d.Candidates {
		candidates = append(candidates, map[string]any{"node": c.Node, "uuid": c.UUID, "index": c.Index, "used": c.Used(), "slots": c.Slots})
	}
	return map[string]any{
		"strategy":   d.Strategy,
		"request":    map[string]string{"node_id": req.NodeID, "gpu_id": req.GPUID},
		"candidates": candidates,
		"chosen":     d.GPU.UUID,
	}
}

// createPod создаёт под; при ошибке снимает резерв и оставляет инстанс в
// failed с причиной.
func (s *Service) createPod(inst Instance, pod *corev1.Pod, op *operation) {
	if s.deleting(op) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	created, err := s.kube.CoreV1().Pods(s.cfg.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		if !s.deleting(op) {
			s.alloc.Release(inst.ID)
			s.fail(inst.ID, fmt.Sprintf("failed to create pod: %v", err))
		}
		slog.Error("failed to create instance pod", slog.String("instance_id", inst.ID), slog.Any("error", err))
		return
	}
	s.mu.Lock()
	op.pod = created
	s.mu.Unlock()
	s.record(repository.Event{Kind: podspec.KindInstance, ObjectID: inst.ID, Type: "created", Node: inst.Node, GPUUUID: inst.GPUUUID,
		Payload: map[string]any{"pod": pod.Name}})
}

func (s *Service) deleting(op *operation) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return op.deleting
}

func (s *Service) finishOperation(id string, op *operation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(op.done)
	if !op.deleting {
		delete(s.operations, id)
	}
}

func (s *Service) fail(id, reason string) {
	s.mu.Lock()
	var inst Instance
	if p, ok := s.pending[id]; ok {
		p.inst.Status, p.inst.Reason = StatusFailed, reason
		inst = p.inst
	}
	s.mu.Unlock()
	s.record(repository.Event{Kind: podspec.KindInstance, ObjectID: id, Type: StatusFailed, Node: inst.Node, GPUUUID: inst.GPUUUID,
		Payload: map[string]any{"reason": reason}})
}

// record пишет событие в фоне: журнал не задерживает ответ API.
func (s *Service) record(e repository.Event) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		s.write(e)
	}()
}

func (s *Service) write(e repository.Event) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.events.Record(ctx, e); err != nil {
		slog.Warn("failed to record event", slog.Any("error", err))
	}
}

var instanceSelector = labels.SelectorFromSet(labels.Set{podspec.LabelKind: podspec.KindInstance})

func (s *Service) podOf(id string) *corev1.Pod {
	pods, err := s.pods.Pods(s.cfg.Namespace).List(labels.SelectorFromSet(labels.Set{podspec.LabelKind: podspec.KindInstance, podspec.LabelID: id}))
	if err != nil || len(pods) == 0 {
		return nil
	}
	// При перезапуске старый и новый под могут недолго существовать вместе
	// под одним именем; берётся неудаляемый.
	for _, p := range pods {
		if p.DeletionTimestamp == nil {
			return p
		}
	}
	return pods[0]
}

func fromPod(p *corev1.Pod) Instance {
	st := PodStatus(p)
	idx, _ := strconv.Atoi(p.Annotations[podspec.AnnotationGPUIndex])
	created, _ := time.Parse(time.RFC3339, p.Annotations[podspec.AnnotationCreatedAt])
	return Instance{
		ID: p.Labels[podspec.LabelID], Name: p.Labels[podspec.LabelName], Env: p.Labels[podspec.LabelEnv], Owner: p.Labels[podspec.LabelOwner],
		Status: st.Status, Reason: st.Reason, Restarts: st.Restarts, PodIP: st.PodIP,
		Node: p.Spec.NodeSelector[corev1.LabelHostname], GPUUUID: p.Annotations[podspec.AnnotationGPUUUID], GPUIndex: idx,
		SnapshotID: p.Annotations[podspec.AnnotationSnapshot], CreatedAt: created,
	}
}

// List — все инстансы: поды из кэша и инстансы, чей под ещё не появился.
func (s *Service) List(context.Context) ([]Instance, error) {
	pods, err := s.pods.Pods(s.cfg.Namespace).List(instanceSelector)
	if err != nil {
		return nil, fmt.Errorf("failed to list instance pods: %w", err)
	}
	byID := map[string]Instance{}
	for _, p := range pods {
		inst := fromPod(p)
		if prev, ok := byID[inst.ID]; ok && p.DeletionTimestamp != nil && prev.Status != StatusStopped {
			continue
		}
		byID[inst.ID] = inst
	}
	s.mu.Lock()
	for id, p := range s.pending {
		if p.deleted {
			delete(byID, id)
			continue
		}
		if _, ok := byID[id]; ok {
			if !p.override {
				if s.operations[id] == nil {
					delete(s.pending, id)
				}
				continue
			}
		}
		byID[id] = p.inst
	}
	s.mu.Unlock()

	out := make([]Instance, 0, len(byID))
	for _, inst := range byID {
		out = append(out, inst)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (s *Service) Get(_ context.Context, id string) (Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pending[id]; p != nil && p.deleted {
		return Instance{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if p, ok := s.pending[id]; ok && p.override {
		return p.inst, nil
	}
	if p := s.podOf(id); p != nil {
		if s.operations[id] == nil {
			delete(s.pending, id)
		}
		return fromPod(p), nil
	}
	if p, ok := s.pending[id]; ok {
		return p.inst, nil
	}
	return Instance{}, fmt.Errorf("%w: %s", ErrNotFound, id)
}

// Pod — под инстанса из кэша (для логов и прокси к scene_server).
func (s *Service) Pod(id string) (*corev1.Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pending[id]; p != nil && p.deleted {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if p := s.podOf(id); p != nil {
		return p, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
}

func mayChange(inst Instance, a Actor) bool {
	return a.Admin || (a.Username != "" && a.Username == inst.Owner)
}

// Delete удаляет под инстанса. Удалить может владелец или admin.
func (s *Service) Delete(ctx context.Context, id string, a Actor) error {
	inst, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if !mayChange(inst, a) {
		return ErrForbidden
	}
	s.mu.Lock()
	if p := s.pending[id]; p != nil && p.deleted {
		s.mu.Unlock()
		return nil
	}
	op := s.operations[id]
	if op != nil && op.deleting {
		s.mu.Unlock()
		return nil
	}
	if op == nil {
		op = &operation{done: make(chan struct{})}
		close(op.done)
		s.operations[id] = op
	}
	op.deleting = true
	inst.Status, inst.Reason = StatusStopped, "deleting"
	s.pending[id] = &pending{inst: inst, override: true}
	s.mu.Unlock()
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		// Не отменяем Create HTTP-запрос: сервер мог принять его до отмены.
		// После его завершения прямой GET видит под даже раньше informer.
		<-op.done
		removed, err := s.deletePod(inst)
		if err != nil {
			s.fail(id, err.Error())
			s.mu.Lock()
			delete(s.operations, id)
			s.mu.Unlock()
			slog.Error("failed to delete instance", slog.String("instance_id", id), slog.Any("error", err))
			return
		}
		s.alloc.Release(id)
		s.mu.Lock()
		// Пока informer отдаёт старый под, надгробие не даёт ему снова
		// появиться в API или стать источником очередного перезапуска.
		if removed == nil {
			removed = op.pod
		}
		if removed == nil {
			removed = s.podOf(id)
		}
		if removed != nil && !op.observedDeletes[removed.UID] {
			s.pending[id] = &pending{inst: inst, override: true, deleted: true, deletedUID: removed.UID}
		} else {
			delete(s.pending, id)
		}
		delete(s.operations, id)
		s.mu.Unlock()
		s.record(repository.Event{Kind: podspec.KindInstance, ObjectID: id, Type: "deleted", Node: inst.Node, GPUUUID: inst.GPUUUID,
			Payload: map[string]any{"by": a.Username}})
		slog.Info("instance deleted", slog.String("instance_id", id), slog.String("by", a.Username))
	}()
	return nil
}

func (s *Service) deletePod(inst Instance) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.PodTimeout+time.Minute)
	defer cancel()
	pods := s.kube.CoreV1().Pods(s.cfg.Namespace)
	name := podspec.SessionPodName(inst.Name, inst.ID)
	p, err := pods.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find pod for deletion: %w", err)
	}
	if err := pods.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &p.UID}}); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to delete pod: %w", err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, s.cfg.PodTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := pods.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}); err != nil {
		return nil, fmt.Errorf("pod deletion did not finish: %w", err)
	}
	return p, nil
}

// Restart пересоздаёт под инстанса с той же спецификацией на той же карте.
// IP пода и адрес стрима меняются. Слот карты держится всё время пересоздания.
func (s *Service) Restart(ctx context.Context, id string, a Actor) error {
	inst, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if !mayChange(inst, a) {
		return ErrForbidden
	}
	s.mu.Lock()
	if p := s.pending[id]; p != nil && p.deleted {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if s.operations[id] != nil {
		s.mu.Unlock()
		return ErrBusy
	}
	op := &operation{done: make(chan struct{})}
	s.operations[id] = op
	s.mu.Unlock()
	old := s.podOf(id)
	if old == nil {
		s.finishOperation(id, op)
		return ErrNotRunning
	}
	if _, err := s.alloc.Hold(old); err != nil {
		s.finishOperation(id, op)
		return fmt.Errorf("%w: failed to hold gpu slot of %s: %v", ErrBusy, id, err)
	}
	s.mu.Lock()
	if !op.deleting {
		inst.Status, inst.Reason = StatusRestarting, ""
		s.pending[id] = &pending{inst: inst}
	}
	s.mu.Unlock()
	fresh := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: old.Name, Namespace: old.Namespace,
			Labels: old.Labels, Annotations: old.Annotations,
		},
		Spec: *old.Spec.DeepCopy(),
	}
	// Назначение на ноду делает планировщик по nodeSelector.
	fresh.Spec.NodeName = ""

	s.record(repository.Event{Kind: podspec.KindInstance, ObjectID: id, Type: "restarting", Node: inst.Node, GPUUUID: inst.GPUUUID,
		Payload: map[string]any{"by": a.Username, "old_pod_ip": inst.PodIP}})
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		defer s.finishOperation(id, op)
		if err := s.recreate(old, fresh, op); err != nil {
			if s.deleting(op) {
				return
			}
			s.alloc.Release(id)
			s.fail(id, err.Error())
			slog.Error("failed to restart instance", slog.String("instance_id", id), slog.Any("error", err))
		}
	}()
	return nil
}

func (s *Service) recreate(old, fresh *corev1.Pod, op *operation) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.PodTimeout+time.Minute)
	defer cancel()
	pods := s.kube.CoreV1().Pods(old.Namespace)
	if err := pods.Delete(ctx, old.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &old.UID}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete old pod: %w", err)
	}
	if err := wait.PollUntilContextTimeout(ctx, time.Second, s.cfg.PodTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := pods.Get(ctx, old.Name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		return fmt.Errorf("old pod was not deleted: %w", err)
	}
	if s.deleting(op) {
		return nil
	}
	created, err := pods.Create(ctx, fresh, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create new pod: %w", err)
	}
	s.mu.Lock()
	op.pod = created
	s.mu.Unlock()
	return nil
}

// OnPodDelete завершает защиту от устаревших записей informer. UID отличает
// удаление старого пода при restart от удаления последнего созданного пода.
func (s *Service) OnPodDelete(p *corev1.Pod) {
	if p.Labels[podspec.LabelKind] != podspec.KindInstance {
		return
	}
	id := p.Labels[podspec.LabelID]
	s.mu.Lock()
	defer s.mu.Unlock()
	if op := s.operations[id]; op != nil {
		if op.observedDeletes == nil {
			op.observedDeletes = map[types.UID]bool{}
		}
		op.observedDeletes[p.UID] = true
	}
	if pending := s.pending[id]; pending != nil && pending.deleted && pending.deletedUID == p.UID {
		delete(s.pending, id)
	}
}

// OnPodUpdate пишет в журнал смену статуса инстанса. Вызывается из
// обработчика событий informer подов.
func (s *Service) OnPodUpdate(oldPod, newPod *corev1.Pod) {
	if newPod.Labels[podspec.LabelKind] != podspec.KindInstance {
		return
	}
	before, after := PodStatus(oldPod), PodStatus(newPod)
	if before.Status == after.Status && before.Restarts == after.Restarts {
		return
	}
	payload := map[string]any{"from": before.Status, "restarts": after.Restarts}
	if after.Reason != "" {
		payload["reason"] = after.Reason
	}
	if after.PodIP != "" {
		payload["pod_ip"] = after.PodIP
	}
	// Обработчик informer не ждёт записи и не учитывается в s.bg: он
	// вызывается из горутины informer, независимо от запросов API.
	go s.write(repository.Event{
		Kind: podspec.KindInstance, ObjectID: newPod.Labels[podspec.LabelID], Type: after.Status,
		Node: newPod.Spec.NodeSelector[corev1.LabelHostname], GPUUUID: newPod.Annotations[podspec.AnnotationGPUUUID],
		Payload: payload,
	})
}

// wait ждёт фоновые операции (для тестов).
func (s *Service) wait() { s.bg.Wait() }

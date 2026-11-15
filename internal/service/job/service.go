package job

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"aura-mngr/internal/gpu"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/storage/s3"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

type Records interface {
	Create(context.Context, repository.Job) error
	Save(context.Context, repository.Job) error
	Get(context.Context, string) (repository.Job, error)
	List(context.Context) ([]repository.Job, error)
	Pending(context.Context) ([]repository.Job, error)
}
type Allocator interface {
	Reserve(context.Context, placement.Request, placement.Workload) (gpu.Reservation, placement.Decision, error)
	Retain(gpu.Reservation)
	Release(string)
}
type AssetChecker interface {
	CheckPrefixes(context.Context, []string) error
}
type EventLog interface {
	Record(context.Context, repository.Event) error
}
type Actor struct {
	Username string
	Admin    bool
}
type Config struct{ Namespace, IsaacLabImage, RcloneImage string }
type SecretRef = repository.SecretRef

type CreateRequest struct {
	ProjectID      string               `json:"-"`
	ProjectVersion string               `json:"-"`
	InputSnapshot  string               `json:"-"`
	SecretRefs     map[string]SecretRef `json:"-"`
	Name           string               `json:"name"`
	Env            string               `json:"env"`
	Image          string               `json:"image"`
	CodeSHA256     string               `json:"code_sha256"`
	Command        []string             `json:"command"`
	EnvVars        map[string]string    `json:"env_vars"`
	Assets         []string             `json:"assets"`
	Datasets       []string             `json:"datasets"`
	NodeID         string               `json:"node_id"`
	GPUID          string               `json:"gpu_id"`
	ResumeFrom     string               `json:"resume_from"`
	GraceSeconds   int64                `json:"stop_grace_seconds"`
}
type File struct {
	Key       string `json:"key"`
	SizeBytes int64  `json:"size_bytes"`
	URL       string `json:"url"`
}

// Service согласует durable-намерения в jobs с Kubernetes. Один worker и mu
// сериализуют изменения строк; HTTP-чтения не ждут Kubernetes или S3.
type Service struct {
	kube    kubernetes.Interface
	records Records
	alloc   Allocator
	assets  AssetChecker
	store   Store
	code    *Code
	events  EventLog
	cfg     Config
	mu      sync.Mutex
	queue   workqueue.TypedRateLimitingInterface[string]
}

func New(kube kubernetes.Interface, records Records, alloc Allocator, assets AssetChecker, store Store, events EventLog, cfg Config) *Service {
	return &Service{kube: kube, records: records, alloc: alloc, assets: assets, store: store, code: NewCode(store), events: events, cfg: cfg,
		queue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())}
}

func (s *Service) training(j repository.Job) podspec.Training {
	return podspec.Training{Namespace: s.cfg.Namespace, ID: j.ID, Name: j.Name, Env: j.Env, Owner: j.Owner,
		Node: j.Node, GPUUUID: j.GPUUUID, GPUIndex: j.GPUIndex, Image: j.Image, RcloneImage: s.cfg.RcloneImage,
		ProjectID: j.ProjectID, ProjectVersion: j.ProjectVersion, InputSnapshot: j.InputSnapshot, SecretRefs: j.SecretRefs, CodeSHA256: j.CodeSHA256, Command: j.Command, EnvVars: j.EnvVars, Assets: j.Assets, Datasets: j.Datasets,
		ResumeFrom: j.ResumeFrom, GraceSeconds: j.GraceSeconds, CreatedAt: j.CreatedAt}
}
func reservation(j repository.Job) gpu.Reservation {
	return gpu.Reservation{Workload: placement.Workload{Kind: podspec.KindJob, Class: podspec.ClassTraining, ID: j.ID, Name: j.Name}, Node: j.Node, GPUUUID: j.GPUUUID, GPUIndex: j.GPUIndex}
}

func (s *Service) Validate(req CreateRequest, a Actor) error {
	if req.Env == "prod" && !a.Admin {
		return fmt.Errorf("%w: prod requires admin", ErrForbidden)
	}
	if req.Image != "" && !a.Admin && req.Image != s.cfg.IsaacLabImage {
		return fmt.Errorf("%w: custom image requires admin", ErrForbidden)
	}
	if req.GPUID != "" && req.NodeID == "" {
		return placement.ErrGPUWithoutNode
	}
	if req.Env == "" {
		req.Env = "dev"
	}
	if req.Image == "" {
		req.Image = s.cfg.IsaacLabImage
	}
	j := repository.Job{ID: "00000000", Name: req.Name, Owner: a.Username, Env: req.Env, Image: req.Image, CodeSHA256: strings.Repeat("0", 64), Node: "validation", GPUUUID: "GPU-validation",
		ProjectID: req.ProjectID, ProjectVersion: req.ProjectVersion, InputSnapshot: req.InputSnapshot, SecretRefs: req.SecretRefs, Command: req.Command, EnvVars: req.EnvVars, Assets: req.Assets, Datasets: req.Datasets, ResumeFrom: req.ResumeFrom, GraceSeconds: req.GraceSeconds}
	if j.ID == req.ResumeFrom {
		j.ID = "ffffffff"
	}
	if req.CodeSHA256 != "" && !hashPattern.MatchString(req.CodeSHA256) {
		return fmt.Errorf("%w: invalid code_sha256", ErrInvalid)
	}
	if _, err := podspec.TrainingJob(s.training(j)); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}

func (s *Service) Create(ctx context.Context, req CreateRequest, a Actor) (repository.Job, error) {
	if err := s.Validate(req, a); err != nil {
		return repository.Job{}, err
	}
	if err := s.code.Exists(ctx, req.CodeSHA256); err != nil {
		return repository.Job{}, err
	}
	if req.InputSnapshot == "" {
		if err := s.assets.CheckPrefixes(ctx, append(slices.Clone(req.Assets), req.Datasets...)); err != nil {
			return repository.Job{}, err
		}
	} else if _, err := s.store.Head(ctx, s3.BucketCode, "inputs/"+req.InputSnapshot+"/.aura-inputs.json"); err != nil {
		return repository.Job{}, err
	}
	if req.ResumeFrom != "" {
		prev, err := s.Get(ctx, req.ResumeFrom)
		if err != nil {
			return repository.Job{}, err
		}
		if !IsTerminal(prev.Status) || prev.ArtifactsStatus != ArtifactsReady {
			return repository.Job{}, fmt.Errorf("%w: resume result is not ready", ErrConflict)
		}
		if err := s.checkMarker(ctx, prev); err != nil {
			if errors.Is(err, s3.ErrNotFound) {
				return repository.Job{}, fmt.Errorf("%w: resume completion marker is missing", ErrConflict)
			}
			return repository.Job{}, err
		}
		files, err := s.Files(ctx, prev.ID)
		if err != nil {
			return repository.Job{}, err
		}
		if len(files) == 0 {
			return repository.Job{}, fmt.Errorf("%w: resume result has no files", ErrConflict)
		}
	}
	if req.Env == "" {
		req.Env = "dev"
	}
	if req.Image == "" {
		req.Image = s.cfg.IsaacLabImage
	}
	if req.GraceSeconds == 0 {
		req.GraceSeconds = podspec.DefaultJobGrace
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for attempt := 0; attempt < 5; attempt++ {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			return repository.Job{}, err
		}
		id := hex.EncodeToString(b)
		// ID общий с allocator инстансов; коллизия резервов не приводит к его снятию.
		w := placement.Workload{ID: id, Name: req.Name, Kind: podspec.KindJob, Class: podspec.ClassTraining}
		r, d, err := s.alloc.Reserve(ctx, placement.Request{Node: req.NodeID, GPU: req.GPUID}, w)
		if err != nil {
			if errors.Is(err, gpu.ErrWorkloadExists) {
				continue
			}
			return repository.Job{}, err
		}
		j := repository.Job{ProjectID: req.ProjectID, ProjectVersion: req.ProjectVersion, InputSnapshot: req.InputSnapshot, SecretRefs: req.SecretRefs, ID: id, Name: req.Name, Owner: a.Username, Env: req.Env, Image: req.Image, CodeSHA256: req.CodeSHA256, Command: slices.Clone(req.Command), EnvVars: req.EnvVars,
			Assets: req.Assets, Datasets: req.Datasets, ResumeFrom: req.ResumeFrom, Node: r.Node, GPUUUID: r.GPUUUID, GPUIndex: r.GPUIndex, Status: Creating, CreatedAt: time.Now().UTC(), GraceSeconds: req.GraceSeconds,
			K8sName: podspec.TrainingJobName(req.Name, id), ArtifactsStatus: ArtifactsPending}
		if err := s.records.Create(ctx, j); err != nil {
			if errors.Is(err, repository.ErrJobExists) {
				s.alloc.Release(id)
				continue
			}
			// Таймаут записи не доказывает откат транзакции. Слот остаётся
			// занят до проверки строки worker-ом с новым контекстом.
			s.alloc.Retain(reservation(j))
			s.queue.Add(id)
			return repository.Job{}, err
		}
		s.alloc.Retain(reservation(j))
		s.event(ctx, j, "created", map[string]any{"placement": d})
		s.queue.Add(id)
		return j, nil
	}
	return repository.Job{}, errors.New("failed to allocate unique job id")
}

func (s *Service) Get(ctx context.Context, id string) (repository.Job, error) {
	if !idPattern.MatchString(id) {
		return repository.Job{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	j, err := s.records.Get(ctx, id)
	if errors.Is(err, repository.ErrJobNotFound) {
		return j, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return j, err
}
func (s *Service) List(ctx context.Context) ([]repository.Job, error) { return s.records.List(ctx) }
func mayChange(j repository.Job, a Actor) bool                        { return a.Admin || a.Username == j.Owner }

func (s *Service) Stop(ctx context.Context, id string, grace *int64, a Actor) error {
	if grace != nil && (*grace < 1 || *grace > podspec.MaxJobGrace) {
		return fmt.Errorf("%w: grace_seconds must be between 1 and 900", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if !mayChange(j, a) {
		return ErrForbidden
	}
	if j.StopRequested || j.Finalized {
		return nil
	}
	j.StopRequested = true
	if grace != nil {
		j.GraceSeconds = *grace
	}
	if err := s.records.Save(ctx, j); err != nil {
		return err
	}
	s.queue.Add(id)
	return nil
}

func (s *Service) Delete(ctx context.Context, id string, a Actor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if !mayChange(j, a) {
		return ErrForbidden
	}
	if j.ResourcesDeleted {
		return nil
	}
	if !j.Finalized {
		return fmt.Errorf("%w: job is still running or finalizing", ErrConflict)
	}
	j.DeleteRequested = true
	if err := s.records.Save(ctx, j); err != nil {
		return err
	}
	s.queue.Add(id)
	return nil
}

func (s *Service) Logs(ctx context.Context, id string, tail int64, follow bool) (io.ReadCloser, error) {
	return s.LogsContainer(ctx, id, tail, follow, podspec.TrainContainer)
}
func (s *Service) LogsContainer(ctx context.Context, id string, tail int64, follow bool, container string) (io.ReadCloser, error) {
	if container != podspec.TrainContainer && container != podspec.FetchContainer && container != podspec.UploadContainer {
		return nil, ErrInvalid
	}
	j, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if j.PodName == "" || j.ResourcesDeleted {
		return nil, fmt.Errorf("%w: job has no pod logs", ErrConflict)
	}
	p, err := s.kube.CoreV1().Pods(s.cfg.Namespace).Get(ctx, j.PodName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: job pod has been removed", ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	if string(p.UID) != j.PodUID {
		return nil, fmt.Errorf("%w: job pod identity changed", ErrConflict)
	}
	return s.kube.CoreV1().Pods(s.cfg.Namespace).GetLogs(j.PodName, &corev1.PodLogOptions{Container: container, TailLines: &tail, Follow: follow}).Stream(ctx)
}

func (s *Service) Files(ctx context.Context, id string) ([]File, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	prefix := id + "/"
	objects, err := s.store.List(ctx, s3.BucketRuns, prefix)
	if err != nil {
		return nil, err
	}
	files := []File{}
	for _, o := range objects {
		key := strings.TrimPrefix(o.Key, prefix)
		if key == o.Key || key == "" || key == ".aura" || strings.HasPrefix(key, ".aura/") || strings.HasSuffix(key, "/") {
			continue
		}
		url, _, err := s.store.PresignGet(ctx, s3.BucketRuns, o.Key, time.Hour)
		if err != nil {
			return nil, err
		}
		files = append(files, File{Key: key, SizeBytes: o.Size, URL: url})
	}
	return files, nil
}

func (s *Service) checkMarker(ctx context.Context, j repository.Job) error {
	r, err := s.store.Get(ctx, s3.BucketRuns, j.ID+"/"+podspec.CompleteMarker)
	if err != nil {
		return err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, 4097))
	if err != nil {
		return err
	}
	if len(b) > 4096 {
		return fmt.Errorf("%w: completion marker too large", ErrConflict)
	}
	if _, err := ParseCompletionMarker(b, j.ID, j.PodUID); err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	return nil
}

func (s *Service) event(ctx context.Context, j repository.Job, kind string, payload map[string]any) {
	if s.events == nil {
		return
	}
	if err := s.events.Record(ctx, repository.Event{Kind: podspec.KindJob, ObjectID: j.ID, Node: j.Node, GPUUUID: j.GPUUUID, Type: kind, Payload: payload}); err != nil {
		slog.Error("failed to record job event", "job_id", j.ID, "error", err)
	}
}

// Handler только ставит ID в очередь; сеть и БД не блокируют informer.
func (s *Service) Handler() cache.ResourceEventHandler {
	add := func(obj any) {
		if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = t.Obj
		}
		m, err := meta.Accessor(obj)
		if err == nil && m.GetLabels()[podspec.LabelKind] == podspec.KindJob {
			if id := m.GetLabels()[podspec.LabelID]; id != "" {
				s.queue.Add(id)
			}
		}
	}
	return cache.ResourceEventHandlerFuncs{AddFunc: add, UpdateFunc: func(_, obj any) { add(obj) }, DeleteFunc: add}
}

// Restore восстанавливает резервы до открытия HTTP API, включая Job без пода.
func (s *Service) Restore(ctx context.Context) error {
	jobs, err := s.records.Pending(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if !j.Finalized {
			s.alloc.Retain(reservation(j))
		}
		s.queue.Add(j.ID)
	}
	return nil
}

func (s *Service) Run(ctx context.Context) {
	go func() { <-ctx.Done(); s.queue.ShutDown() }()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				jobs, err := s.records.Pending(ctx)
				if err != nil {
					slog.Error("failed to list pending jobs", "error", err)
					continue
				}
				for _, j := range jobs {
					s.queue.Add(j.ID)
				}
			}
		}
	}()
	for {
		id, done := s.queue.Get()
		if done {
			return
		}
		func() {
			defer s.queue.Done(id)
			work, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := s.reconcile(work, id); err != nil {
				slog.Error("job reconciliation failed", "job_id", id, "error", err)
				s.queue.AddRateLimited(id)
			} else {
				s.queue.Forget(id)
			}
		}()
	}
}

// reconcile работает и после повторного события, и после перезапуска менеджера.
func (s *Service) reconcile(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		s.alloc.Release(id)
		return nil
	}
	if err != nil {
		return err
	}
	if j.ResourcesDeleted || (j.Finalized && !j.DeleteRequested) {
		return nil
	}
	before := j
	kjob, err := s.kube.BatchV1().Jobs(s.cfg.Namespace).Get(ctx, j.K8sName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		kjob = nil
	} else if err != nil {
		return err
	}
	if kjob != nil {
		if kjob.Labels[podspec.LabelID] != j.ID || kjob.Labels[podspec.LabelManagedBy] != podspec.ManagedByAURA || (j.JobUID != "" && j.JobUID != string(kjob.UID)) {
			return errors.New("job resource identity mismatch")
		}
		j.Submitted = true
		j.JobUID = string(kjob.UID)
	}
	pods, err := s.kube.CoreV1().Pods(s.cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{podspec.LabelManagedBy: podspec.ManagedByAURA, podspec.LabelKind: podspec.KindJob, podspec.LabelID: j.ID}.String()})
	if err != nil {
		return err
	}
	var p *corev1.Pod
	for i := range pods.Items {
		candidate := &pods.Items[i]
		if j.PodUID != "" && string(candidate.UID) != j.PodUID {
			return errors.New("multiple pod identities for one training run")
		}
		if p != nil {
			return errors.New("multiple pods for one training run")
		}
		p = candidate
	}
	if p != nil {
		j.PodName = p.Name
		j.PodUID = string(p.UID)
	}
	if p != nil {
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name == podspec.TrainContainer && cs.ImageID != "" {
				j.ImageID = cs.ImageID
			}
		}
	}
	if !j.Submitted && kjob == nil && p == nil && !j.StopRequested && !j.DeleteRequested && !IsTerminal(j.Status) {
		built, err := podspec.TrainingJob(s.training(j))
		if err != nil {
			return err
		}
		created, err := s.kube.BatchV1().Jobs(s.cfg.Namespace).Create(ctx, built, metav1.CreateOptions{})
		if err != nil {
			if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) {
				j.Status = Failed
				j.Reason = err.Error()
				j.ArtifactsStatus = ArtifactsFailed
				j.ArtifactsReason = "training did not start"
				j.Finalized = true
				now := time.Now().UTC()
				j.FinishedAt = &now
				if saveErr := s.records.Save(ctx, j); saveErr != nil {
					return saveErr
				}
				s.alloc.Release(id)
				return nil
			}
			return err
		}
		j.Submitted = true
		j.JobUID = string(created.UID)
		return s.records.Save(ctx, j)
	}
	if !j.Finalized {
		state := ObserveProcess(kjob, p, j.StopRequested)
		// Сохранённый точный результат train имеет приоритет над отсутствующим подом/Job.
		if !IsTerminal(j.Status) || (p != nil && trainTerminated(p)) {
			j.Status = state.Status
			j.Reason = state.Reason
			j.ExitCode = state.ExitCode
			j.OOMKilled = state.OOMKilled
			if state.StartedAt != nil {
				j.StartedAt = state.StartedAt
			}
			if state.FinishedAt != nil {
				j.FinishedAt = state.FinishedAt
			}
		}
		if p == nil && (j.StopRequested || j.PodUID != "" || (j.Submitted && kjob == nil) || IsTerminal(j.Status)) {
			if !IsTerminal(j.Status) {
				j.Status = Failed
				j.Reason = "training pod disappeared"
				if j.StopRequested && j.PodUID == "" {
					j.Status = Stopped
					j.Reason = "stopped before pod creation"
				}
			}
			j.ArtifactsStatus = ArtifactsFailed
			j.ArtifactsReason = "training pod is unavailable"
			j.Finalized = true
		}
		if p != nil {
			terminal := IsTerminal(j.Status)
			// Код выхода и идентичность пода сохраняются независимо от доступности S3.
			if err := s.records.Save(ctx, j); err != nil {
				return err
			}
			if before.Status != j.Status {
				s.event(ctx, j, j.Status, map[string]any{"reason": j.Reason, "exit_code": j.ExitCode})
				before.Status = j.Status
			}
			evidence := MarkerEvidence{}
			if terminal && j.ArtifactsStatus != ArtifactsReady && j.ArtifactsStatus != ArtifactsFailed {
				err := s.checkMarker(ctx, j)
				switch {
				case err == nil:
					evidence.Checked = true
					evidence.Valid = true
				case errors.Is(err, s3.ErrNotFound), errors.Is(err, ErrConflict):
					evidence.Checked = true
				default:
					return err
				}
				a := ObserveArtifacts(p, terminal, evidence)
				j.ArtifactsStatus = a.Status
				j.ArtifactsReason = a.Reason
			} else if !terminal {
				a := ObserveArtifacts(p, false, evidence)
				j.ArtifactsStatus = a.Status
				j.ArtifactsReason = a.Reason
			}
			if podFinished(p) && terminal && (j.ArtifactsStatus == ArtifactsReady || j.ArtifactsStatus == ArtifactsFailed) {
				j.Finalized = true
			}
		}
		if IsTerminal(j.Status) && j.FinishedAt == nil {
			now := time.Now().UTC()
			j.FinishedAt = &now
		}
	}
	// Сохраняем UID и результат до любых удалений и снятия finalizer.
	finalize := j.Finalized
	j.Finalized = before.Finalized
	if err := s.records.Save(ctx, j); err != nil {
		return err
	}
	if before.Status != j.Status {
		s.event(ctx, j, j.Status, map[string]any{"reason": j.Reason, "exit_code": j.ExitCode})
	}
	cleanup := j.StopRequested || j.DeleteRequested || (j.Status == Failed && p != nil && !trainTerminated(p)) || (p == nil && finalize)
	if cleanup && kjob != nil {
		uid := kjob.UID
		policy := metav1.DeletePropagationOrphan
		if err := s.kube.BatchV1().Jobs(s.cfg.Namespace).Delete(ctx, kjob.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		// Kubernetes удаляет ownerReference и tracking-finalizer асинхронно.
		s.queue.AddAfter(id, time.Second)
		return nil
	}
	if cleanup && p != nil && p.DeletionTimestamp == nil {
		for _, owner := range p.OwnerReferences {
			if owner.Kind == "Job" && owner.UID == types.UID(j.JobUID) {
				s.queue.AddAfter(id, time.Second)
				return nil
			}
		}
		uid := p.UID
		if err := s.kube.CoreV1().Pods(s.cfg.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, GracePeriodSeconds: &j.GraceSeconds}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	if finalize {
		if p != nil {
			if !podFinished(p) {
				return nil
			}
			if err := s.removeFinalizer(ctx, p); err != nil {
				return err
			}
		}
		j.Finalized = true
		if err := s.records.Save(ctx, j); err != nil {
			return err
		}
		s.alloc.Release(j.ID)
	} else {
		s.alloc.Retain(reservation(j))
	}
	if j.DeleteRequested {
		if p != nil {
			s.queue.AddAfter(id, time.Second)
			return nil
		}
		j.ResourcesDeleted = true
		j.DeleteRequested = false
		return s.records.Save(ctx, j)
	}
	return nil
}

func trainTerminated(p *corev1.Pod) bool {
	c := containerState(p.Status.ContainerStatuses, podspec.TrainContainer)
	return c != nil && c.State.Terminated != nil
}
func podFinished(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
		return false
	}
	for _, c := range append(slices.Clone(p.Status.ContainerStatuses), p.Status.InitContainerStatuses...) {
		if c.State.Running != nil {
			return false
		}
	}
	return true
}
func (s *Service) removeFinalizer(ctx context.Context, p *corev1.Pod) error {
	if !slices.Contains(p.Finalizers, podspec.PersistJobFinalizer) {
		return nil
	}
	finalizers := slices.DeleteFunc(slices.Clone(p.Finalizers), func(f string) bool { return f == podspec.PersistJobFinalizer })
	// Merge patch с resourceVersion не затирает параллельные изменения списка.
	if finalizers == nil {
		finalizers = []string{}
	}
	encoded, _ := json.Marshal(finalizers)
	body := fmt.Sprintf(`{"metadata":{"uid":%q,"resourceVersion":%q,"finalizers":%s}}`, p.UID, p.ResourceVersion, encoded)
	_, err := s.kube.CoreV1().Pods(s.cfg.Namespace).Patch(ctx, p.Name, types.MergePatchType, []byte(body), metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// CheckArtifacts проверяет готовность и идентичность финальной выгрузки.
func (s *Service) CheckArtifacts(ctx context.Context, j repository.Job) error {
	if !IsTerminal(j.Status) || j.ArtifactsStatus != ArtifactsReady {
		return fmt.Errorf("%w: artifacts are not ready", ErrConflict)
	}
	return s.checkMarker(ctx, j)
}

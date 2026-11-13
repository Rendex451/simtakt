package job

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"aura-mngr/internal/gpu"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/pkg/placement"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

type memoryRecords struct {
	mu            sync.Mutex
	jobs          map[string]repository.Job
	saveErr       error
	createErr     error
	commitOnError bool
}

func (r *memoryRecords) Create(_ context.Context, j repository.Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.jobs[j.ID]; ok {
		return repository.ErrJobExists
	}
	if r.createErr == nil || r.commitOnError {
		r.jobs[j.ID] = j
	}
	return r.createErr
}
func (r *memoryRecords) Save(_ context.Context, j repository.Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.saveErr != nil {
		return r.saveErr
	}
	r.jobs[j.ID] = j
	return nil
}
func (r *memoryRecords) Get(_ context.Context, id string) (repository.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return j, repository.ErrJobNotFound
	}
	return j, nil
}
func (r *memoryRecords) List(context.Context) ([]repository.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []repository.Job{}
	for _, j := range r.jobs {
		out = append(out, j)
	}
	return out, nil
}
func (r *memoryRecords) Pending(ctx context.Context) ([]repository.Job, error) {
	all, _ := r.List(ctx)
	return slices.DeleteFunc(all, func(j repository.Job) bool { return j.ResourcesDeleted || (j.Finalized && !j.DeleteRequested) }), nil
}

type testAllocator struct {
	held     map[string]gpu.Reservation
	reserves int
}

func (a *testAllocator) Reserve(_ context.Context, req placement.Request, w placement.Workload) (gpu.Reservation, placement.Decision, error) {
	a.reserves++
	r := gpu.Reservation{Node: "node-a", GPUUUID: "GPU-a", Workload: w}
	if req.Node != "" {
		r.Node = req.Node
	}
	a.held[w.ID] = r
	return r, placement.Decision{}, nil
}
func (a *testAllocator) Retain(r gpu.Reservation) { a.held[r.Workload.ID] = r }
func (a *testAllocator) Release(id string)        { delete(a.held, id) }

type testAssets struct{ err error }

func (a *testAssets) CheckPrefixes(context.Context, []string) error { return a.err }

type fixture struct {
	s     *Service
	r     *memoryRecords
	a     *testAllocator
	store *memoryStore
	k     *fake.Clientset
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{r: &memoryRecords{jobs: map[string]repository.Job{}}, a: &testAllocator{held: map[string]gpu.Reservation{}}, store: newStore(), k: fake.NewClientset()}
	f.store.objects["code/"+strings.Repeat("a", 64)+".tar.gz"] = []byte("trusted-code")
	f.s = New(f.k, f.r, f.a, &testAssets{}, f.store, nil, Config{Namespace: "aura", IsaacLabImage: "lab", RcloneImage: "rclone"})
	t.Cleanup(f.s.queue.ShutDown)
	return f
}
func (f *fixture) create(t *testing.T) repository.Job {
	t.Helper()
	j, err := f.s.Create(context.Background(), CreateRequest{Name: "cartpole", Command: []string{"python", "train.py"}, CodeSHA256: strings.Repeat("a", 64)}, Actor{Username: "dev1"})
	if err != nil {
		t.Fatal(err)
	}
	return j
}
func (f *fixture) reconcile(t *testing.T, id string) repository.Job {
	t.Helper()
	if err := f.s.reconcile(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	j, err := f.r.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}
func (f *fixture) pod(t *testing.T, j repository.Job, phase corev1.PodPhase, code *int32) *corev1.Pod {
	t.Helper()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "train-pod", Namespace: "aura", UID: "pod-uid", Labels: map[string]string{podspec.LabelManagedBy: podspec.ManagedByAURA, podspec.LabelKind: podspec.KindJob, podspec.LabelID: j.ID}, Finalizers: []string{podspec.PersistJobFinalizer, "other.dev/retain"}}, Status: corev1.PodStatus{Phase: phase}}
	if code == nil {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "train", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}}}
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "upload", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	} else {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "train", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: *code, FinishedAt: metav1.Now()}}}}
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "upload", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}
	}
	got, err := f.k.CoreV1().Pods("aura").Create(context.Background(), p, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCreateIsDurableAndRestoreHoldsPendingSlot(t *testing.T) {
	f := setup(t)
	j := f.create(t)
	if j.Status != Creating || j.GraceSeconds != 120 || len(f.k.Actions()) != 0 {
		t.Fatal("create must persist before Kubernetes")
	}
	clear(f.a.held)
	if err := f.s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.a.held) != 1 {
		t.Fatal("pending slot lost on restart")
	}
	j = f.reconcile(t, j.ID)
	if !j.Submitted {
		t.Fatal("not submitted")
	}
	f.reconcile(t, j.ID)
	jobs, _ := f.k.BatchV1().Jobs("aura").List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 1 {
		t.Fatal("duplicate Job")
	}
}
func TestCreateAmbiguousDatabaseResultRetainsSlot(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprint(commit), func(t *testing.T) {
			f := setup(t)
			f.r.createErr = errors.New("connection lost")
			f.r.commitOnError = commit
			_, err := f.s.Create(context.Background(), CreateRequest{Name: "train", Command: []string{"python", "train.py"}, CodeSHA256: strings.Repeat("a", 64)}, Actor{Username: "dev1"})
			if err == nil || len(f.a.held) != 1 {
				t.Fatal("uncertain insert released slot")
			}
			var id string
			for key := range f.a.held {
				id = key
			}
			if err := f.s.reconcile(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if (len(f.a.held) == 1) != commit {
				t.Fatal("wrong reservation after confirmation")
			}
		})
	}
}
func TestStopBeforeCreateAndPermissions(t *testing.T) {
	f := setup(t)
	j := f.create(t)
	ctx := context.Background()
	if err := f.s.Stop(ctx, j.ID, nil, Actor{Username: "other"}); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if err := f.s.Delete(ctx, j.ID, Actor{Username: "dev1"}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	grace := int64(300)
	if err := f.s.Stop(ctx, j.ID, &grace, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	grace = 400
	_ = f.s.Stop(ctx, j.ID, &grace, Actor{Username: "dev1"})
	j = f.reconcile(t, j.ID)
	if j.Status != Stopped || !j.Finalized || j.GraceSeconds != 300 || len(f.a.held) != 0 {
		t.Fatalf("stop: %+v", j)
	}
	for _, a := range f.k.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("Job created after stop")
		}
	}
}
func TestStopOrphansJobBeforeDeletingPod(t *testing.T) {
	f := setup(t)
	j := f.reconcile(t, f.create(t).ID)
	p := f.pod(t, j, corev1.PodRunning, nil)
	controller := true
	p.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: j.K8sName, UID: types.UID(j.JobUID), Controller: &controller}}
	_, _ = f.k.CoreV1().Pods("aura").Update(context.Background(), p, metav1.UpdateOptions{})
	f.reconcile(t, j.ID)
	_ = f.s.Stop(context.Background(), j.ID, nil, Actor{Username: "dev1"})
	f.k.ClearActions()
	f.reconcile(t, j.ID)
	for _, a := range f.k.Actions() {
		if a.GetVerb() == "delete" {
			d := a.(ktesting.DeleteAction)
			if a.GetResource().Resource != "jobs" || d.GetDeleteOptions().PropagationPolicy == nil || *d.GetDeleteOptions().PropagationPolicy != metav1.DeletePropagationOrphan {
				t.Fatal("must orphan Job first")
			}
		}
	}
	f.k.ClearActions()
	f.reconcile(t, j.ID)
	for _, a := range f.k.Actions() {
		if a.GetVerb() == "delete" {
			t.Fatal("pod deleted before ownerReference removed")
		}
	}
	p.OwnerReferences = nil
	_, _ = f.k.CoreV1().Pods("aura").Update(context.Background(), p, metav1.UpdateOptions{})
	f.k.ClearActions()
	f.reconcile(t, j.ID)
	found := false
	for _, a := range f.k.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "pods" {
			found = true
			if *a.(ktesting.DeleteAction).GetDeleteOptions().GracePeriodSeconds != 120 {
				t.Fatal("grace lost")
			}
		}
	}
	if !found {
		t.Fatal("pod not deleted")
	}
}

func TestResultPersistsBeforeFinalizerRemovalAndSurvivesDelete(t *testing.T) {
	f := setup(t)
	j := f.reconcile(t, f.create(t).ID)
	code := int32(75)
	p := f.pod(t, j, corev1.PodFailed, &code)
	f.store.objects["runs/"+j.ID+"/checkpoint.pt"] = []byte("model")
	f.store.objects["runs/"+j.ID+"/.aura/complete.json"] = []byte(fmt.Sprintf(`{"version":1,"job_id":%q,"pod_uid":%q}`, j.ID, p.UID))
	f.r.saveErr = errors.New("DB unavailable")
	if err := f.s.reconcile(context.Background(), j.ID); err == nil {
		t.Fatal("expected database error")
	}
	fresh, _ := f.k.CoreV1().Pods("aura").Get(context.Background(), p.Name, metav1.GetOptions{})
	if !slices.Contains(fresh.Finalizers, podspec.PersistJobFinalizer) {
		t.Fatal("finalizer removed without persistence")
	}
	f.r.saveErr = nil
	j = f.reconcile(t, j.ID)
	if j.Status != Checkpointed || j.ExitCode == nil || *j.ExitCode != 75 || j.ArtifactsStatus != ArtifactsReady || !j.Finalized {
		t.Fatalf("result: %+v", j)
	}
	fresh, _ = f.k.CoreV1().Pods("aura").Get(context.Background(), p.Name, metav1.GetOptions{})
	if slices.Contains(fresh.Finalizers, podspec.PersistJobFinalizer) || !slices.Contains(fresh.Finalizers, "other.dev/retain") {
		t.Fatal("wrong finalizers removed")
	}
	if err := f.s.Delete(context.Background(), j.ID, Actor{Username: "dev1"}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		j = f.reconcile(t, j.ID)
	}
	if !j.ResourcesDeleted || j.Status != Checkpointed || *j.ExitCode != 75 {
		t.Fatalf("history lost: %+v", j)
	}
	files, err := f.s.Files(context.Background(), j.ID)
	if err != nil || len(files) != 1 || files[0].Key != "checkpoint.pt" || !strings.HasPrefix(files[0].URL, "http://public-s3/") {
		t.Fatalf("files: %+v %v", files, err)
	}
	resumed, err := f.s.Create(context.Background(), CreateRequest{Name: "resumed", Command: []string{"python", "train.py"}, CodeSHA256: j.CodeSHA256, ResumeFrom: j.ID, NodeID: "node-b"}, Actor{Username: "dev2"})
	if err != nil || resumed.Node != "node-b" {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
}

func TestS3OutagePreservesExitCodeAndRetriesFinalization(t *testing.T) {
	f := setup(t)
	j := f.reconcile(t, f.create(t).ID)
	code := int32(0)
	p := f.pod(t, j, corev1.PodSucceeded, &code)
	f.store.err = errors.New("S3 unavailable")
	if err := f.s.reconcile(context.Background(), j.ID); err == nil {
		t.Fatal("expected S3 outage")
	}
	saved, _ := f.r.Get(context.Background(), j.ID)
	if saved.ExitCode == nil || *saved.ExitCode != 0 || saved.Finalized {
		t.Fatalf("process result lost: %+v", saved)
	}
	f.store.err = nil
	j = f.reconcile(t, j.ID)
	if j.ArtifactsStatus != ArtifactsFailed || !j.Finalized || j.Status != Succeeded {
		t.Fatalf("missing marker: %+v", j)
	}
	fresh, _ := f.k.CoreV1().Pods("aura").Get(context.Background(), p.Name, metav1.GetOptions{})
	if slices.Contains(fresh.Finalizers, podspec.PersistJobFinalizer) {
		t.Fatal("finalizer leaked")
	}
}
func TestFinalizerPatchFailureRemainsRecoverable(t *testing.T) {
	f := setup(t)
	j := f.reconcile(t, f.create(t).ID)
	code := int32(1)
	f.pod(t, j, corev1.PodFailed, &code)
	fail := true
	f.k.PrependReactor("patch", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("API unavailable")
		}
		return false, nil, nil
	})
	if err := f.s.reconcile(context.Background(), j.ID); err == nil {
		t.Fatal("expected patch failure")
	}
	saved, _ := f.r.Get(context.Background(), j.ID)
	if saved.Finalized {
		t.Fatal("finalization committed before patch")
	}
	fail = false
	clear(f.a.held)
	if err := f.s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	j = f.reconcile(t, j.ID)
	if !j.Finalized {
		t.Fatal("finalization not retried")
	}
}
func TestAmbiguousKubernetesCreateAdoptsExistingJob(t *testing.T) {
	f := setup(t)
	j := f.create(t)
	once := true
	f.k.PrependReactor("create", "jobs", func(a ktesting.Action) (bool, runtime.Object, error) {
		if !once {
			return false, nil, nil
		}
		once = false
		obj := a.(ktesting.CreateAction).GetObject()
		if err := f.k.Tracker().Create(a.GetResource(), obj, a.GetNamespace()); err != nil {
			t.Fatal(err)
		}
		return true, nil, errors.New("response lost")
	})
	if err := f.s.reconcile(context.Background(), j.ID); err == nil {
		t.Fatal("expected lost response")
	}
	j = f.reconcile(t, j.ID)
	if !j.Submitted {
		t.Fatal("existing Job not adopted")
	}
	jobs, _ := f.k.BatchV1().Jobs("aura").List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 1 {
		t.Fatal("duplicate Job")
	}
}
func TestObservedPodLossDoesNotRestartTraining(t *testing.T) {
	f := setup(t)
	j := f.reconcile(t, f.create(t).ID)
	p := f.pod(t, j, corev1.PodRunning, nil)
	f.reconcile(t, j.ID)
	_ = f.k.CoreV1().Pods("aura").Delete(context.Background(), p.Name, metav1.DeleteOptions{})
	for range 2 {
		j = f.reconcile(t, j.ID)
	}
	if j.Status != Failed || !j.Finalized {
		t.Fatalf("lost pod: %+v", j)
	}
	jobs, _ := f.k.BatchV1().Jobs("aura").List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 0 {
		t.Fatal("controller capable of replacement remains")
	}
}
func TestValidationBeforeReservation(t *testing.T) {
	f := setup(t)
	for _, req := range []CreateRequest{{Name: "bad name", Command: []string{"python"}}, {Name: "train", Env: "prod", Command: []string{"python"}}, {Name: "train", Image: "custom", Command: []string{"python"}}, {Name: "train", GPUID: "0", Command: []string{"python"}}, {Name: "train", Command: []string{"python"}, EnvVars: map[string]string{"NVIDIA_VISIBLE_DEVICES": "all"}}} {
		_, err := f.s.Create(context.Background(), req, Actor{Username: "dev1"})
		if err == nil {
			t.Fatalf("accepted %+v", req)
		}
	}
	if f.a.reserves != 0 {
		t.Fatal("invalid request reserved GPU")
	}
}

func TestCreateJobForbiddenMarksTerminalFailure(t *testing.T) {
	f := setup(t)
	j := f.create(t)
	f.k.PrependReactor("create", "jobs", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("jobs"), j.K8sName, errors.New("RBAC"))
	})
	j = f.reconcile(t, j.ID)
	if j.Status != Failed || !j.Finalized || len(f.a.held) != 0 {
		t.Fatalf("forbidden: %+v", j)
	}
}

func TestFetchFailureFinalizesWithoutStartingTrain(t *testing.T) {
	f := setup(t)
	j := f.reconcile(t, f.create(t).ID)
	p := f.pod(t, j, corev1.PodPending, nil)
	p.Status.Phase = corev1.PodFailed
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "train", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}}}
	p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "fetch", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}}
	if _, err := f.k.CoreV1().Pods("aura").UpdateStatus(context.Background(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		j = f.reconcile(t, j.ID)
	}
	if !j.Finalized || j.Status != Failed || j.ArtifactsStatus != ArtifactsFailed || len(f.a.held) != 0 {
		t.Fatalf("fetch failure: %+v", j)
	}
}

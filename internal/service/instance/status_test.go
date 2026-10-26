package instance

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Состояния контейнеров для сборки подов в тестах.
var (
	running    = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	creating   = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	podInit    = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}
	crashLoop  = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 10s"}}
	pullFailed = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImageNeverPull", Message: "image not present"}}
	fetchOK    = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
	fetchError = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", Message: "directory not found"}}
	exited0    = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
	killed     = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error"}}
	// Неверный UUID карты на стенде (research.md, T001).
	startError = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: 128, Reason: "StartError",
		Message: "failed to create containerd task: ... failed to get device handle from UUID: Not Found",
	}}
)

type podState struct {
	phase      corev1.PodPhase
	node       string
	podIP      string
	fetch      *corev1.ContainerState
	sync       *corev1.ContainerState
	main       *corev1.ContainerState
	mainLast   *corev1.ContainerState
	ready      bool
	restarts   int32
	deleting   bool
	scheduled  *corev1.PodCondition
	podReason  string
	podMessage string
}

func buildPod(s podState) *corev1.Pod {
	p := &corev1.Pod{
		Spec: corev1.PodSpec{NodeName: s.node},
		Status: corev1.PodStatus{
			Phase: s.phase, PodIP: s.podIP, Reason: s.podReason, Message: s.podMessage,
		},
	}
	if s.deleting {
		now := metav1.Now()
		p.DeletionTimestamp = &now
	}
	if s.scheduled != nil {
		p.Status.Conditions = append(p.Status.Conditions, *s.scheduled)
	}
	if s.fetch != nil {
		p.Status.InitContainerStatuses = append(p.Status.InitContainerStatuses, corev1.ContainerStatus{Name: "fetch", State: *s.fetch})
	}
	if s.sync != nil {
		p.Status.InitContainerStatuses = append(p.Status.InitContainerStatuses, corev1.ContainerStatus{Name: "sync", State: *s.sync})
	}
	if s.main != nil {
		cs := corev1.ContainerStatus{Name: "isaac-sim", State: *s.main, Ready: s.ready, RestartCount: s.restarts}
		if s.mainLast != nil {
			cs.LastTerminationState = *s.mainLast
		}
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, cs)
	}
	return p
}

func ptrState(s corev1.ContainerState) *corev1.ContainerState { return &s }

func TestPodStatus(t *testing.T) {
	unschedulable := &corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		Message: "0/2 nodes are available: 1 node(s) didn't match Pod's node affinity/selector",
	}
	tests := []struct {
		name         string
		pod          *corev1.Pod
		want         string
		wantReason   string
		wantRestarts int32
	}{
		{name: "no pod yet", pod: nil, want: StatusCreating},
		{name: "just created", pod: buildPod(podState{phase: corev1.PodPending}), want: StatusCreating},
		{name: "cannot be scheduled", pod: buildPod(podState{phase: corev1.PodPending, scheduled: unschedulable}),
			want: StatusCreating, wantReason: "Unschedulable"},
		{name: "fetch image is being prepared", pod: buildPod(podState{phase: corev1.PodPending, node: "pc-6",
			fetch: ptrState(podInit), main: ptrState(podInit)}), want: StatusFetching},
		{name: "fetch running", pod: buildPod(podState{phase: corev1.PodPending, node: "pc-6",
			fetch: ptrState(running), main: ptrState(podInit)}), want: StatusFetching},
		{name: "fetch failed", pod: buildPod(podState{phase: corev1.PodPending, node: "pc-6",
			fetch: ptrState(fetchError), main: ptrState(podInit)}), want: StatusFailed, wantReason: "fetch: exit code 1: Error: directory not found"},
		{name: "rclone image missing on node", pod: buildPod(podState{phase: corev1.PodPending, node: "pc-6",
			fetch: ptrState(pullFailed)}), want: StatusFailed, wantReason: "fetch: ErrImageNeverPull"},
		{name: "isaac sim container creating", pod: buildPod(podState{phase: corev1.PodPending, node: "pc-6",
			fetch: ptrState(fetchOK), sync: ptrState(running), main: ptrState(creating)}), want: StatusStarting},
		{name: "isaac sim image missing", pod: buildPod(podState{phase: corev1.PodPending, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(pullFailed)}), want: StatusFailed, wantReason: "isaac-sim: ErrImageNeverPull"},
		{name: "kit starting, probe not passed", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6", podIP: "10.142.1.21",
			fetch: ptrState(fetchOK), sync: ptrState(running), main: ptrState(running)}), want: StatusStarting},
		{name: "ready", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6", podIP: "10.142.1.21",
			fetch: ptrState(fetchOK), sync: ptrState(running), main: ptrState(running), ready: true}), want: StatusReady},
		{name: "ready after a crash", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6", podIP: "10.142.1.21",
			fetch: ptrState(fetchOK), main: ptrState(running), mainLast: ptrState(killed), ready: true, restarts: 1}),
			want: StatusReady, wantRestarts: 1},
		{name: "running again after a crash", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(running), mainLast: ptrState(killed), restarts: 1}),
			want: StatusRestarting, wantRestarts: 1},
		{name: "crashed, waiting for restart", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(killed), restarts: 0}), want: StatusRestarting},
		{name: "crash loop", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(crashLoop), mainLast: ptrState(killed), restarts: 3}),
			want: StatusRestarting, wantRestarts: 3},
		{name: "gpu uuid not found, retried", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(crashLoop), mainLast: ptrState(startError), restarts: 2}),
			want: StatusFailed, wantReason: "failed to get device handle from UUID", wantRestarts: 2},
		{name: "gpu uuid not found, first attempt", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(startError)}), want: StatusFailed, wantReason: "StartError"},
		{name: "user closed isaac sim", pod: buildPod(podState{phase: corev1.PodSucceeded, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(exited0)}), want: StatusStopped},
		{name: "pod failed", pod: buildPod(podState{phase: corev1.PodFailed, node: "pc-6",
			fetch: ptrState(fetchOK), main: ptrState(killed)}), want: StatusFailed, wantReason: "isaac-sim: exit code 137"},
		{name: "evicted", pod: buildPod(podState{phase: corev1.PodFailed, node: "pc-6", podReason: "Evicted", podMessage: "low on disk"}),
			want: StatusFailed, wantReason: "Evicted: low on disk"},
		{name: "being deleted", pod: buildPod(podState{phase: corev1.PodRunning, node: "pc-6", deleting: true,
			main: ptrState(running), ready: true}), want: StatusStopped, wantReason: "deleting"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PodStatus(tt.pod)
			if got.Status != tt.want {
				t.Errorf("status = %s (%s), want %s", got.Status, got.Reason, tt.want)
			}
			if !strings.Contains(got.Reason, tt.wantReason) {
				t.Errorf("reason = %q, want it to contain %q", got.Reason, tt.wantReason)
			}
			if got.Restarts != tt.wantRestarts {
				t.Errorf("restarts = %d, want %d", got.Restarts, tt.wantRestarts)
			}
		})
	}
}

func TestPodStatus_podIP(t *testing.T) {
	p := buildPod(podState{phase: corev1.PodRunning, node: "pc-6", podIP: "10.142.1.21",
		fetch: ptrState(fetchOK), main: ptrState(running), ready: true})
	if got := PodStatus(p).PodIP; got != "10.142.1.21" {
		t.Errorf("PodIP = %q", got)
	}
}

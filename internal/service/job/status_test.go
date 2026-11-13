package job

import (
	"errors"
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/k8s/podspec"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func terminated(code int32, reason string) *corev1.Pod {
	return &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: podspec.TrainContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Reason: reason, StartedAt: metav1.NewTime(time.Unix(10, 0)), FinishedAt: metav1.NewTime(time.Unix(20, 0))}}}}}}
}

func TestObserveExit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		code   int32
		reason string
		stop   bool
		want   string
		oom    bool
	}{
		{"success", 0, "Completed", false, Succeeded, false},
		{"checkpoint", 75, "Error", true, Checkpointed, false},
		{"voluntary checkpoint", 75, "Error", false, Checkpointed, false},
		{"OOM before stop mapping", 137, "OOMKilled", true, Failed, true},
		{"TERM API", 143, "Error", true, Stopped, false},
		{"KILL API", 137, "Error", true, Stopped, false},
		{"TERM not API", 143, "Error", false, Failed, false},
		{"KILL not API", 137, "Error", false, Failed, false},
		{"error", 1, "Error", false, Failed, false},
		{"start error", 128, "StartError", false, Failed, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := terminated(tt.code, tt.reason)
			now := metav1.Now()
			p.DeletionTimestamp = &now
			s := ObserveProcess(nil, p, tt.stop)
			if s.Status != tt.want || s.ExitCode == nil || *s.ExitCode != tt.code || s.OOMKilled != tt.oom {
				t.Fatalf("state = %+v", s)
			}
			if s.StartedAt == nil || s.FinishedAt == nil || s.StartedAt.Unix() != 10 || s.FinishedAt.Unix() != 20 {
				t.Error("timestamps lost")
			}
		})
	}
}

func TestObserveLifecycle(t *testing.T) {
	for _, tt := range []struct {
		name string
		p    *corev1.Pod
		j    *batchv1.Job
		stop bool
		want string
	}{
		{"no pod", nil, nil, false, Creating},
		{"pending", &corev1.Pod{}, nil, false, Creating},
		{"fetching", &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "fetch", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}, nil, false, Fetching},
		{"fetch failed", &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "fetch", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}}}}, nil, false, Failed},
		{"upload image", &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "upload", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}}, nil, false, Failed},
		{"running", &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "train", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}, nil, true, Running},
		{"evicted", &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}}, nil, false, Failed},
		{"job deadline", nil, &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded"}}}}, false, Failed},
		{"complete without invented code", nil, &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}}, false, Succeeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := ObserveProcess(tt.j, tt.p, tt.stop)
			if s.Status != tt.want {
				t.Errorf("state = %+v, want %s", s, tt.want)
			}
			if s.ExitCode != nil {
				t.Error("invented train exit code")
			}
		})
	}
}

func TestProcessResultIndependentFromUpload(t *testing.T) {
	p := terminated(0, "Completed")
	p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "upload", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}}
	if s := ObserveProcess(nil, p, false); s.Status != Succeeded || *s.ExitCode != 0 {
		t.Errorf("upload changed process result: %+v", s)
	}
	if s := ObserveArtifacts(p, true, MarkerEvidence{Checked: true}); s.Status != ArtifactsFailed {
		t.Errorf("failed upload reported as ready: %+v", s)
	}
}

func TestObserveArtifacts(t *testing.T) {
	for _, tt := range []struct {
		name     string
		upload   corev1.ContainerState
		terminal bool
		evidence MarkerEvidence
		want     string
	}{
		{"live upload", corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, false, MarkerEvidence{}, ArtifactsUploading},
		{"valid marker", corev1.ContainerState{}, true, MarkerEvidence{Checked: true, Valid: true}, ArtifactsReady},
		{"marker cannot finish running process", corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, false, MarkerEvidence{Checked: true, Valid: true}, ArtifactsUploading},
		{"upload zero no marker", corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}, true, MarkerEvidence{Checked: true}, ArtifactsFailed},
		{"upload zero marker not checked", corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}, true, MarkerEvidence{}, ArtifactsPending},
		{"S3 outage retry", corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}, true, MarkerEvidence{Error: errors.New("S3 unavailable")}, ArtifactsPending},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "upload", State: tt.upload}}}}
			got := ObserveArtifacts(p, tt.terminal, tt.evidence)
			if got.Status != tt.want {
				t.Errorf("state = %+v, want %s", got, tt.want)
			}
		})
	}
}

func TestCompletionMarkerIdentity(t *testing.T) {
	valid := `{"version":1,"job_id":"deadbeef","pod_uid":"pod-1"}`
	if _, err := ParseCompletionMarker([]byte(valid), "deadbeef", "pod-1"); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"", `null`, `"OK"`, valid + ` {}`, strings.Replace(valid, "pod-1", "old-pod", 1), strings.Replace(valid, "deadbeef", "cafebabe", 1), strings.Replace(valid, `"version":1`, `"version":2`, 1)} {
		if _, err := ParseCompletionMarker([]byte(body), "deadbeef", "pod-1"); err == nil {
			t.Errorf("bad marker accepted: %s", body)
		}
	}
}

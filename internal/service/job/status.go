package job

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"aura-mngr/internal/k8s/podspec"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	Creating           = "creating"
	Fetching           = "fetching"
	Running            = "running"
	Succeeded          = "succeeded"
	Checkpointed       = "checkpointed"
	Stopped            = "stopped"
	Failed             = "failed"
	ArtifactsPending   = "pending"
	ArtifactsUploading = "uploading"
	ArtifactsReady     = "ready"
	ArtifactsFailed    = "failed"
)

type ProcessState struct {
	Status                string
	Reason                string
	ExitCode              *int32
	OOMKilled             bool
	StartedAt, FinishedAt *time.Time
}

func IsTerminal(status string) bool {
	return status == Succeeded || status == Checkpointed || status == Stopped || status == Failed
}

func timestamp(t metav1.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t.Time
}

func containerState(states []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range states {
		if states[i].Name == name {
			return &states[i]
		}
	}
	return nil
}

var fatalWait = map[string]bool{"ErrImagePull": true, "ImagePullBackOff": true, "ErrImageNeverPull": true, "InvalidImageName": true, "CreateContainerConfigError": true, "CreateContainerError": true}

// ObserveProcess читает состояние train, а не код native sidecar. Удаление
// пода не считается остановкой, пока основной процесс действительно не вышел.
func ObserveProcess(j *batchv1.Job, p *corev1.Pod, stopRequested bool) ProcessState {
	state := ProcessState{Status: Creating}
	if p != nil {
		main := containerState(p.Status.ContainerStatuses, podspec.TrainContainer)
		if main != nil {
			if term := main.State.Terminated; term != nil {
				code := term.ExitCode
				state.ExitCode = &code
				state.StartedAt = timestamp(term.StartedAt)
				state.FinishedAt = timestamp(term.FinishedAt)
				state.OOMKilled = term.Reason == "OOMKilled"
				switch {
				case state.OOMKilled:
					state.Status = Failed
				case code == 0:
					state.Status = Succeeded
				case code == 75:
					state.Status = Checkpointed
				case stopRequested && (code == 137 || code == 143):
					state.Status = Stopped
				default:
					state.Status = Failed
				}
				if state.Status == Failed || state.Status == Stopped {
					state.Reason = fmt.Sprintf("train: exit code %d: %s %s", code, term.Reason, strings.TrimSpace(term.Message))
					state.Reason = strings.TrimSpace(state.Reason)
				}
				return state
			}
			if main.State.Running != nil {
				state.Status = Running
				state.StartedAt = timestamp(main.State.Running.StartedAt)
				if stopRequested {
					state.Reason = "stop requested"
				}
				return state
			}
			if wait := main.State.Waiting; wait != nil && fatalWait[wait.Reason] {
				return ProcessState{Status: Failed, Reason: "train: " + wait.Reason + ": " + wait.Message}
			}
		}
		for _, name := range []string{podspec.FetchContainer, podspec.UploadContainer} {
			init := containerState(p.Status.InitContainerStatuses, name)
			if init == nil {
				continue
			}
			if wait := init.State.Waiting; wait != nil && fatalWait[wait.Reason] {
				return ProcessState{Status: Failed, Reason: name + ": " + wait.Reason + ": " + wait.Message}
			}
			if name == podspec.FetchContainer {
				if term := init.State.Terminated; term != nil && term.ExitCode != 0 {
					return ProcessState{Status: Failed, Reason: fmt.Sprintf("fetch: exit code %d: %s %s", term.ExitCode, term.Reason, term.Message)}
				}
				if init.State.Running != nil {
					state.Status = Fetching
					return state
				}
			}
		}
		if p.Status.Phase == corev1.PodFailed {
			return ProcessState{Status: Failed, Reason: strings.TrimSpace(p.Status.Reason + ": " + p.Status.Message)}
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
				state.Reason = c.Reason + ": " + c.Message
			}
		}
	}
	if j != nil {
		for _, c := range j.Status.Conditions {
			if c.Status != corev1.ConditionTrue {
				continue
			}
			if c.Type == batchv1.JobFailed {
				return ProcessState{Status: Failed, Reason: strings.TrimSpace(c.Reason + ": " + c.Message)}
			}
			if c.Type == batchv1.JobComplete {
				return ProcessState{Status: Succeeded, Reason: "job complete; train exit code unavailable"}
			}
		}
	}
	if stopRequested {
		state.Reason = "stop requested"
	}
	return state
}

// MarkerEvidence.Checked означает, что проверка S3 завершена, в том числе
// отсутствующим/невалидным маркером. Сетевая ошибка оставляет Checked=false:
// это повод повторить запрос, а не объявить файлы окончательно утраченными.
type MarkerEvidence struct {
	Checked bool
	Valid   bool
	Error   error
}

type ArtifactState struct{ Status, Reason string }

func ObserveArtifacts(p *corev1.Pod, processTerminal bool, evidence MarkerEvidence) ArtifactState {
	state := ArtifactState{Status: ArtifactsPending}
	if processTerminal && evidence.Checked && evidence.Valid {
		return ArtifactState{Status: ArtifactsReady}
	}
	if evidence.Error != nil {
		state.Reason = evidence.Error.Error()
	}
	if p == nil {
		return state
	}
	upload := containerState(p.Status.InitContainerStatuses, podspec.UploadContainer)
	if upload == nil {
		if processTerminal {
			return ArtifactState{Status: ArtifactsFailed, Reason: "upload sidecar did not start"}
		}
		return state
	}
	if upload.State.Running != nil || upload.LastTerminationState.Terminated != nil {
		state.Status = ArtifactsUploading
	}
	if !processTerminal {
		return state
	}
	if term := upload.State.Terminated; term != nil {
		if term.ExitCode != 0 {
			return ArtifactState{Status: ArtifactsFailed, Reason: fmt.Sprintf("upload: exit code %d: %s", term.ExitCode, term.Message)}
		}
		if evidence.Checked {
			return ArtifactState{Status: ArtifactsFailed, Reason: "final upload has no valid completion marker"}
		}
		return state
	}
	if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
		return ArtifactState{Status: ArtifactsFailed, Reason: "pod finished without final upload confirmation"}
	}
	return state
}

type CompletionMarker struct {
	Version int    `json:"version"`
	JobID   string `json:"job_id"`
	PodUID  string `json:"pod_uid"`
}

// ParseCompletionMarker не принимает чужой запуск или старый под того же Job.
func ParseCompletionMarker(body []byte, jobID, podUID string) (CompletionMarker, error) {
	var marker CompletionMarker
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&marker); err != nil {
		return marker, fmt.Errorf("invalid completion marker: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return marker, errors.New("completion marker has trailing data")
	}
	if marker.Version != 1 || jobID == "" || podUID == "" || marker.JobID != jobID || marker.PodUID != podUID {
		return marker, errors.New("completion marker version or workload identity mismatch")
	}
	return marker, nil
}

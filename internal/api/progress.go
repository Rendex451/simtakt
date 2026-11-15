package api

import (
	"net/http"
	"strings"
	"time"

	"aura-mngr/internal/api/response"
	"aura-mngr/internal/k8s/podspec"
	"github.com/go-chi/chi/v5"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type preparationStage struct {
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

func containerStage(name string, status *corev1.ContainerStatus) preparationStage {
	stage := preparationStage{Name: name, Status: "pending"}
	if status == nil {
		return stage
	}
	switch {
	case status.State.Waiting != nil:
		stage.Status = "waiting"
		stage.Reason = status.State.Waiting.Reason + " " + status.State.Waiting.Message
	case status.State.Running != nil:
		stage.Status = "running"
		t := status.State.Running.StartedAt.Time
		stage.StartedAt = &t
		if status.Ready {
			stage.Status = "ready"
		}
	case status.State.Terminated != nil:
		t := status.State.Terminated
		stage.Status = "completed"
		if t.ExitCode != 0 {
			stage.Status = "failed"
		}
		stage.Reason = t.Reason + " " + t.Message
		started, finished := t.StartedAt.Time, t.FinishedAt.Time
		stage.StartedAt, stage.FinishedAt = &started, &finished
	}
	return stage
}
func podStages(p *corev1.Pod) []preparationStage {
	stages := []preparationStage{}
	for _, spec := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
		var status *corev1.ContainerStatus
		for _, cs := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
			if cs.Name == spec.Name {
				copy := cs
				status = &copy
				break
			}
		}
		stages = append(stages, containerStage(spec.Name, status))
	}
	return stages
}
func (s *Server) workloadProgress(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if s.pods == nil {
		response.JSON(w, []preparationStage{}, 200)
		return
	}
	kind := podspec.KindInstance
	if strings.HasPrefix(r.URL.Path, "/jobs/") {
		kind = podspec.KindJob
	}
	pods, err := s.pods.List(labels.SelectorFromSet(labels.Set{podspec.LabelID: id, podspec.LabelKind: kind}))
	if err != nil {
		response.Error(w, "failed to read workload progress", 500)
		return
	}
	if len(pods) == 0 {
		response.JSON(w, []preparationStage{}, 200)
		return
	}
	response.JSON(w, podStages(pods[0]), 200)
}

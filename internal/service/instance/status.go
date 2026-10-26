// Package instance — инстансы Isaac Sim поверх Kubernetes и учёта карт.
package instance

import (
	"fmt"
	"strings"

	"aura-mngr/internal/k8s/podspec"

	corev1 "k8s.io/api/core/v1"
)

// Статусы инстанса (contracts/api.md).
const (
	StatusCreating   = "creating"
	StatusFetching   = "fetching"
	StatusStarting   = "starting"
	StatusReady      = "ready"
	StatusRestarting = "restarting"
	StatusStopped    = "stopped"
	StatusFailed     = "failed"
)

// Status — состояние инстанса, вычисленное из его пода.
type Status struct {
	Status string
	// Reason — почему инстанс в failed (или почему он ещё не создан).
	Reason   string
	Restarts int32
	PodIP    string
}

// Причины ожидания контейнера, после которых он сам не запустится: образа
// нет на ноде (политика IfNotPresent, реестра нет) или спецификация неверна.
var fatalWaiting = map[string]bool{
	"ErrImagePull":               true,
	"ImagePullBackOff":           true,
	"ErrImageNeverPull":          true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
}

// Причины завершения, при которых перезапуск не поможет: например,
// nvidia-container-runtime не нашёл карту с UUID из аннотации.
var fatalTerminated = map[string]bool{
	"StartError":        true,
	"RunContainerError": true,
}

// PodStatus вычисляет статус инстанса из его пода (FR-009). Пода может не
// быть: инстанс создан, а под ещё нет.
func PodStatus(p *corev1.Pod) Status {
	if p == nil {
		return Status{Status: StatusCreating}
	}
	st := Status{PodIP: p.Status.PodIP}

	main := containerStatus(p.Status.ContainerStatuses, podspec.SessionContainer)
	if main != nil {
		st.Restarts = main.RestartCount
	}

	if p.DeletionTimestamp != nil {
		st.Status = StatusStopped
		st.Reason = "deleting"
		return st
	}

	switch p.Status.Phase {
	case corev1.PodSucceeded:
		// Isaac Sim завершился с кодом 0: пользователь закрыл приложение.
		st.Status = StatusStopped
		return st
	case corev1.PodFailed:
		st.Status = StatusFailed
		st.Reason = failedReason(p, main)
		return st
	}

	// Ошибка fetch — инстанс не стартует (contracts/workloads.md), даже если
	// kubelet повторяет init-контейнер.
	if fetch := containerStatus(p.Status.InitContainerStatuses, podspec.FetchContainer); fetch != nil {
		if t := lastTermination(fetch); t != nil && t.ExitCode != 0 {
			st.Status = StatusFailed
			st.Reason = terminationReason(podspec.FetchContainer, t)
			return st
		}
		if w := fetch.State.Waiting; w != nil && fatalWaiting[w.Reason] {
			st.Status = StatusFailed
			st.Reason = waitingReason(podspec.FetchContainer, w)
			return st
		}
		if fetch.State.Terminated == nil {
			if fetch.State.Running != nil || p.Spec.NodeName != "" {
				st.Status = StatusFetching
				return st
			}
		}
	}

	if main == nil {
		st.Status = StatusCreating
		st.Reason = pendingReason(p)
		return st
	}
	if t := lastTermination(main); t != nil && fatalTerminated[t.Reason] {
		st.Status = StatusFailed
		st.Reason = terminationReason(podspec.SessionContainer, t)
		return st
	}
	if w := main.State.Waiting; w != nil {
		if fatalWaiting[w.Reason] {
			st.Status = StatusFailed
			st.Reason = waitingReason(podspec.SessionContainer, w)
			return st
		}
		if main.RestartCount > 0 || w.Reason == "CrashLoopBackOff" {
			st.Status = StatusRestarting
			return st
		}
		st.Status = StatusStarting
		return st
	}
	if main.State.Terminated != nil {
		// Контейнер завершился с ошибкой, kubelet его перезапустит.
		st.Status = StatusRestarting
		return st
	}
	if main.Ready {
		st.Status = StatusReady
		return st
	}
	if main.RestartCount > 0 {
		st.Status = StatusRestarting
		return st
	}
	st.Status = StatusStarting
	return st
}

func containerStatus(list []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

// lastTermination — текущее завершение контейнера или предыдущее, если он
// уже ждёт перезапуска.
func lastTermination(cs *corev1.ContainerStatus) *corev1.ContainerStateTerminated {
	if cs.State.Terminated != nil {
		return cs.State.Terminated
	}
	return cs.LastTerminationState.Terminated
}

func terminationReason(container string, t *corev1.ContainerStateTerminated) string {
	parts := []string{fmt.Sprintf("%s: exit code %d", container, t.ExitCode)}
	if t.Reason != "" {
		parts = append(parts, t.Reason)
	}
	if t.Message != "" {
		parts = append(parts, strings.TrimSpace(t.Message))
	}
	return strings.Join(parts, ": ")
}

func waitingReason(container string, w *corev1.ContainerStateWaiting) string {
	if w.Message == "" {
		return container + ": " + w.Reason
	}
	return container + ": " + w.Reason + ": " + w.Message
}

func failedReason(p *corev1.Pod, main *corev1.ContainerStatus) string {
	if main != nil {
		if t := lastTermination(main); t != nil {
			return terminationReason(podspec.SessionContainer, t)
		}
	}
	if p.Status.Reason != "" {
		return strings.TrimSpace(p.Status.Reason + ": " + p.Status.Message)
	}
	return "pod failed"
}

// pendingReason — почему под ещё не запущен, например нода недоступна.
func pendingReason(p *corev1.Pod) string {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason != "" {
			return c.Reason + ": " + c.Message
		}
	}
	return ""
}

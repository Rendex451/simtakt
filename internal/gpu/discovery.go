// Package gpu ведёт учёт карт: обнаружение, занятость слотов и резервы.
package gpu

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"aura-mngr/internal/k8s/podspec"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

// Card — карта ноды, как её видит nvidia-smi.
type Card struct {
	Index         int
	UUID          string
	Name          string
	MemoryTotalMB int
}

// ParseSMI разбирает вывод
// nvidia-smi --query-gpu=index,uuid,name,memory.total --format=csv,noheader,nounits.
func ParseSMI(out string) ([]Card, error) {
	var cards []Card
	seenIndex := map[int]bool{}
	seenUUID := map[string]bool{}
	for n, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) != 4 {
			return nil, fmt.Errorf("line %d: want 4 fields, got %d: %q", n+1, len(f), line)
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		idx, err := strconv.Atoi(f[0])
		if err != nil || idx < 0 {
			return nil, fmt.Errorf("line %d: invalid index %q", n+1, f[0])
		}
		if !strings.HasPrefix(f[1], "GPU-") {
			return nil, fmt.Errorf("line %d: invalid uuid %q", n+1, f[1])
		}
		mem, err := strconv.Atoi(f[3])
		if err != nil || mem < 0 {
			return nil, fmt.Errorf("line %d: invalid memory %q", n+1, f[3])
		}
		if seenIndex[idx] || seenUUID[f[1]] {
			return nil, fmt.Errorf("line %d: duplicate gpu %d %s", n+1, idx, f[1])
		}
		seenIndex[idx], seenUUID[f[1]] = true, true
		cards = append(cards, Card{Index: idx, UUID: f[1], Name: f[2], MemoryTotalMB: mem})
	}
	return cards, nil
}

// CardStore сохраняет результат обнаружения карт ноды: найденные карты
// становятся активными, остальные карты ноды — пропавшими.
type CardStore interface {
	ReplaceNode(ctx context.Context, node string, cards []Card) error
}

// LogsFunc читает лог контейнера пода.
type LogsFunc func(ctx context.Context, namespace, pod, container string) (string, error)

// PodLogs — LogsFunc поверх Kubernetes API (pods/log).
func PodLogs(cs kubernetes.Interface) LogsFunc {
	return func(ctx context.Context, namespace, pod, container string) (string, error) {
		b, err := cs.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{Container: container}).DoRaw(ctx)
		return string(b), err
	}
}

// Discoverer обнаруживает карты ноды подом с nvidia-smi.
type Discoverer struct {
	Kube      kubernetes.Interface
	Namespace string
	Image     string
	Store     CardStore
	Logs      LogsFunc
	// Timeout — сколько ждать завершения пода обнаружения.
	Timeout time.Duration
	// Interval — как часто проверять его статус.
	Interval time.Duration
}

// DiscoverNode запускает под обнаружения на ноде, разбирает его вывод,
// сохраняет карты и удаляет под.
func (d *Discoverer) DiscoverNode(ctx context.Context, node string) ([]Card, error) {
	pods := d.Kube.CoreV1().Pods(d.Namespace)
	name := podspec.DiscoveryPodName(node)

	// Под от прошлого обнаружения мог остаться, если менеджер перезапустился.
	if err := d.deletePod(ctx, name); err != nil {
		return nil, err
	}
	if err := wait.PollUntilContextTimeout(ctx, d.Interval, d.Timeout, true, func(ctx context.Context) (bool, error) {
		_, err := pods.Get(ctx, name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	}); err != nil {
		return nil, fmt.Errorf("previous discovery pod %s was not deleted: %w", name, err)
	}

	if _, err := pods.Create(ctx, podspec.DiscoveryPod(d.Namespace, node, d.Image), metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("failed to create discovery pod on %s: %w", node, err)
	}
	defer func() {
		if err := d.deletePod(context.WithoutCancel(ctx), name); err != nil {
			slog.Warn("failed to delete discovery pod", slog.String("pod", name), slog.Any("error", err))
		}
	}()

	var phase corev1.PodPhase
	if err := wait.PollUntilContextTimeout(ctx, d.Interval, d.Timeout, true, func(ctx context.Context) (bool, error) {
		p, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		phase = p.Status.Phase
		return phase == corev1.PodSucceeded || phase == corev1.PodFailed, nil
	}); err != nil {
		return nil, fmt.Errorf("discovery pod on %s did not finish (phase %q): %w", node, phase, err)
	}

	out, err := d.Logs(ctx, d.Namespace, name, podspec.DiscoveryContainer)
	if err != nil {
		return nil, fmt.Errorf("failed to read discovery output on %s: %w", node, err)
	}
	if phase == corev1.PodFailed {
		return nil, fmt.Errorf("discovery pod on %s failed: %s", node, strings.TrimSpace(out))
	}
	cards, err := ParseSMI(out)
	if err != nil {
		return nil, fmt.Errorf("failed to parse discovery output on %s: %w", node, err)
	}
	if err := d.Store.ReplaceNode(ctx, node, cards); err != nil {
		return nil, fmt.Errorf("failed to save gpus of %s: %w", node, err)
	}
	slog.Info("gpus discovered", slog.String("node", node), slog.Int("gpus", len(cards)))
	return cards, nil
}

func (d *Discoverer) deletePod(ctx context.Context, name string) error {
	err := d.Kube.CoreV1().Pods(d.Namespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](0)})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete pod %s: %w", name, err)
	}
	return nil
}

// Состояния карты в учёте.
const (
	StateActive  = "active"
	StateMissing = "missing"
)

// Record — карта в учёте (таблица gpus).
type Record struct {
	UUID          string
	Node          string
	Index         int
	Name          string
	MemoryTotalMB int
	Slots         int
	State         string
	DiscoveredAt  time.Time
}

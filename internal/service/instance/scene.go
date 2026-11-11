package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"aura-mngr/internal/k8s/podspec"

	corev1 "k8s.io/api/core/v1"
)

var (
	// ErrNoPodIP — под ещё не получил IP: scene_server недоступен.
	ErrNoPodIP = errors.New("instance pod has no IP yet")
	// ErrUnreachable — scene_server не ответил.
	ErrUnreachable = errors.New("scene_server is unreachable")
)

// maxProxyBody ограничивает ответ scene_server, который менеджер держит в памяти.
const maxProxyBody = 16 << 20

func sceneServerURL(podIP string) string {
	return "http://" + podIP + ":" + strconv.Itoa(podspec.SceneServerPort)
}

// Proxy передаёт запрос в scene_server инстанса по IP его пода (FR-007,
// FR-008) и возвращает его ответ как есть.
func (s *Service) Proxy(ctx context.Context, id, method, path string, body []byte) (int, []byte, error) {
	p, err := s.Pod(id)
	if err != nil {
		return 0, nil, err
	}
	if p.Status.PodIP == "" {
		return 0, nil, fmt.Errorf("%w: %s", ErrNoPodIP, id)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.sceneURL(p.Status.PodIP)+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyBody))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return resp.StatusCode, out, nil
}

// Logs — последние tail строк лога Isaac Sim из Kubernetes API (FR-010).
func (s *Service) Logs(ctx context.Context, id string, tail int64) (io.ReadCloser, error) {
	p, err := s.Pod(id)
	if err != nil {
		return nil, err
	}
	return s.kube.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{
		Container: podspec.SessionContainer,
		TailLines: &tail,
	}).Stream(ctx)
}

// Health — состояние инстанса и ответ его scene_server /aura/health.
type Health struct {
	Instance          Instance
	SceneServerStatus string
}

func (s *Service) Health(ctx context.Context, id string) (Health, error) {
	inst, err := s.Get(ctx, id)
	if err != nil {
		return Health{}, err
	}
	h := Health{Instance: inst, SceneServerStatus: "starting_or_offline"}
	code, body, err := s.Proxy(ctx, id, http.MethodGet, podspec.SceneHealthPath, nil)
	var payload struct {
		Status string `json:"status"`
	}
	if err == nil && code == http.StatusOK && json.Unmarshal(body, &payload) == nil && payload.Status == "ok" {
		h.SceneServerStatus = "ok"
	}
	return h, nil
}

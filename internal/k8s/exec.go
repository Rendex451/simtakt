package k8s

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// Executor выполняет команды в контейнерах подов через pods/exec.
type Executor struct {
	cfg  *rest.Config
	kube kubernetes.Interface
}

func NewExecutor(cfg *rest.Config, kube kubernetes.Interface) *Executor {
	return &Executor{cfg: cfg, kube: kube}
}

// maxExecStderr — сколько конца stderr попадает в ошибку.
const maxExecStderr = 2048

// Exec выполняет cmd в контейнере и ждёт завершения. Ненулевой код выхода —
// ошибка с концом stderr. Сначала пробует WebSocket, при отказе в апгрейде
// соединения — SPDY.
func (e *Executor) Exec(ctx context.Context, namespace, pod, container string, cmd []string) error {
	req := e.kube.CoreV1().RESTClient().Post().
		Namespace(namespace).Resource("pods").Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: container, Command: cmd, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	ws, err := remotecommand.NewWebSocketExecutor(e.cfg, "GET", req.URL().String())
	if err != nil {
		return fmt.Errorf("failed to create websocket executor: %w", err)
	}
	spdy, err := remotecommand.NewSPDYExecutor(e.cfg, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("failed to create spdy executor: %w", err)
	}
	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return fmt.Errorf("failed to create executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > maxExecStderr {
			msg = msg[len(msg)-maxExecStderr:]
		}
		return fmt.Errorf("exec %q in %s/%s: %w: %s", strings.Join(cmd, " "), pod, container, err, msg)
	}
	return nil
}

package instance

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// runningInstance создаёт инстанс и выставляет его поду IP и статус.
func runningInstance(t *testing.T, f *fixture, podIP string) Instance {
	t.Helper()
	ctx := context.Background()
	inst, err := f.svc.Create(ctx, createReq("warehouse"))
	if err != nil {
		t.Fatal(err)
	}
	f.svc.wait()
	pod, err := f.kube.CoreV1().Pods("aura").Get(ctx, "aura-inst-warehouse-"+inst.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: podIP,
		ContainerStatuses: []corev1.ContainerStatus{{Name: "isaac-sim", State: running, Ready: podIP != ""}}}
	if _, err := f.kube.CoreV1().Pods("aura").UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pod status in cache", func() bool {
		p, err := f.svc.Pod(inst.ID)
		return err == nil && p.Status.Phase == corev1.PodRunning
	})
	return inst
}

func TestProxy(t *testing.T) {
	var got struct{ method, path, body, ctype string }
	scene := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.path, got.body, got.ctype = r.Method, r.URL.Path, string(b), r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"ok","restarted":["omni.kit.livestream.webrtc"]}`))
	}))
	defer scene.Close()

	f := newFixture(t, 4)
	f.svc.sceneURL = func(podIP string) string {
		if podIP != "10.142.1.21" {
			t.Errorf("proxy to %s, want the pod IP", podIP)
		}
		return scene.URL
	}
	inst := runningInstance(t, f, "10.142.1.21")

	code, body, err := f.svc.Proxy(context.Background(), inst.ID, http.MethodPost, "/stream/reset", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusAccepted || !strings.Contains(string(body), "restarted") {
		t.Errorf("Proxy = %d %s, want scene_server response as is", code, body)
	}
	if got.method != "POST" || got.path != "/stream/reset" || got.body != "{}" || got.ctype != "application/json" {
		t.Errorf("scene_server got %+v", got)
	}

	h, err := f.svc.Health(context.Background(), inst.ID)
	if err != nil || h.SceneServerStatus != "starting_or_offline" {
		t.Errorf("Health with a non-200 scene_server = %+v, %v", h, err)
	}
}

func TestProxy_errors(t *testing.T) {
	f := newFixture(t, 4)
	if _, _, err := f.svc.Proxy(context.Background(), "deadbeef", "GET", "/health", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown instance error = %v", err)
	}

	noIP := runningInstance(t, f, "")
	if _, _, err := f.svc.Proxy(context.Background(), noIP.ID, "GET", "/health", nil); !errors.Is(err, ErrNoPodIP) {
		t.Errorf("pod without IP error = %v, want ErrNoPodIP", err)
	}

	f2 := newFixture(t, 4)
	f2.svc.sceneURL = func(string) string { return "http://127.0.0.1:1" }
	down := runningInstance(t, f2, "10.142.1.22")
	if _, _, err := f2.svc.Proxy(context.Background(), down.ID, "GET", "/health", nil); !errors.Is(err, ErrUnreachable) {
		t.Errorf("unreachable scene_server error = %v, want ErrUnreachable", err)
	}
	if h, err := f2.svc.Health(context.Background(), down.ID); err != nil || h.SceneServerStatus != "starting_or_offline" || h.Instance.Status != StatusReady {
		t.Errorf("Health = %+v, %v", h, err)
	}
}

func TestHealth_ok(t *testing.T) {
	scene := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer scene.Close()
	f := newFixture(t, 4)
	f.svc.sceneURL = func(string) string { return scene.URL }
	inst := runningInstance(t, f, "10.142.1.21")
	if h, err := f.svc.Health(context.Background(), inst.ID); err != nil || h.SceneServerStatus != "ok" {
		t.Errorf("Health = %+v, %v", h, err)
	}
}

func TestHealthChecksJSONStatus(t *testing.T) {
	for _, body := range []string{`{"status":"starting"}`, `{"status":"error","reason":"restore failed"}`, `{}`, `not JSON`, `"OK"`} {
		t.Run(body, func(t *testing.T) {
			scene := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer scene.Close()
			f := newFixture(t, 4)
			f.svc.sceneURL = func(string) string { return scene.URL }
			inst := runningInstance(t, f, "10.142.1.21")
			if h, err := f.svc.Health(context.Background(), inst.ID); err != nil || h.SceneServerStatus != "starting_or_offline" {
				t.Errorf("health = %+v, %v", h, err)
			}
		})
	}
}

func TestHealthUsesSceneRouteNotKitHealth(t *testing.T) {
	for _, state := range []string{"ok", "starting", "error"} {
		t.Run(state, func(t *testing.T) {
			var path string
			scene := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/health", "/ready":
					// Ответ встроенных маршрутов Kit не описывает сцену.
					_, _ = w.Write([]byte(`"OK"`))
				case "/aura/health":
					_, _ = w.Write([]byte(`{"status":"` + state + `"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer scene.Close()
			f := newFixture(t, 4)
			f.svc.sceneURL = func(string) string { return scene.URL }
			inst := runningInstance(t, f, "10.142.1.21")
			h, err := f.svc.Health(context.Background(), inst.ID)
			if err != nil {
				t.Fatal(err)
			}
			if path != "/aura/health" {
				t.Errorf("health used %q, want scene-specific route", path)
			}
			want := "starting_or_offline"
			if state == "ok" {
				want = "ok"
			}
			if h.SceneServerStatus != want {
				t.Errorf("status = %q, want %q", h.SceneServerStatus, want)
			}
		})
	}
}

func TestLogs(t *testing.T) {
	f := newFixture(t, 4)
	inst := runningInstance(t, f, "10.142.1.21")
	r, err := f.svc.Logs(context.Background(), inst.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, _ := io.ReadAll(r)
	if len(b) == 0 {
		t.Error("empty logs")
	}
	if _, err := f.svc.Logs(context.Background(), "deadbeef", 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("logs of unknown instance error = %v", err)
	}
}

package podspec

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

func baseSession() Session {
	return Session{
		Namespace:     "aura",
		ID:            "a1b2c3d4",
		Name:          "warehouse",
		Env:           "dev",
		Owner:         "dubrovin_d",
		Node:          "etu-pc-6",
		GPUUUID:       "GPU-83138fc1-d198-e128-24e2-80d06cbf0749",
		GPUIndex:      1,
		CreatedAt:     time.Date(2026, 10, 26, 12, 0, 0, 0, time.FixedZone("MSK", 3*3600)),
		IsaacSimImage: "nvcr.io/nvidia/isaac-sim:5.1.0",
		RcloneImage:   "rclone/rclone:1.75.2",
		IsaacSimUID:   1234,
		KitCacheMode:  KitCachePerGPU,
	}
}

func mustPod(t *testing.T, s Session) *corev1.Pod {
	t.Helper()
	p, err := SessionPod(s)
	if err != nil {
		t.Fatalf("SessionPod: %v", err)
	}
	return p
}

func container(p *corev1.Pod, name string) *corev1.Container {
	for i := range p.Spec.InitContainers {
		if p.Spec.InitContainers[i].Name == name {
			return &p.Spec.InitContainers[i]
		}
	}
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == name {
			return &p.Spec.Containers[i]
		}
	}
	return nil
}

func volume(p *corev1.Pod, name string) *corev1.Volume {
	for i := range p.Spec.Volumes {
		if p.Spec.Volumes[i].Name == name {
			return &p.Spec.Volumes[i]
		}
	}
	return nil
}

func TestSessionPod_metadata(t *testing.T) {
	p := mustPod(t, baseSession())

	if p.Name != "aura-inst-warehouse-a1b2c3d4" || p.Namespace != "aura" {
		t.Errorf("name = %s/%s", p.Namespace, p.Name)
	}
	wantLabels := map[string]string{
		"app.kubernetes.io/managed-by": "aura",
		"aura.dev/kind":                "instance",
		"aura.dev/class":               "session",
		"aura.dev/id":                  "a1b2c3d4",
		"aura.dev/name":                "warehouse",
		"aura.dev/env":                 "dev",
		"aura.dev/owner":               "dubrovin_d",
	}
	for k, v := range wantLabels {
		if p.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, p.Labels[k], v)
		}
	}
	if _, ok := p.Labels[LabelProfile]; ok {
		t.Error("profile label set without a profile")
	}
	wantAnn := map[string]string{
		"aura.dev/gpu-uuid":   "GPU-83138fc1-d198-e128-24e2-80d06cbf0749",
		"aura.dev/gpu-index":  "1",
		"aura.dev/created-at": "2026-10-26T09:00:00Z",
	}
	for k, v := range wantAnn {
		if p.Annotations[k] != v {
			t.Errorf("annotation %s = %q, want %q", k, p.Annotations[k], v)
		}
	}
	if _, ok := p.Annotations[AnnotationSnapshot]; ok {
		t.Error("snapshot annotation set without a snapshot")
	}
}

func TestSessionPod_assetsAnnotation(t *testing.T) {
	tests := []struct {
		name   string
		assets []string
		want   string
	}{
		{"none", nil, ""},
		{"several", []string{"g1_29dof/", "nvidia/isaac/5.1/Isaac/Robots/"}, `["g1_29dof/","nvidia/isaac/5.1/Isaac/Robots/"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := baseSession()
			s.Assets = tt.assets
			p := mustPod(t, s)
			if got := p.Annotations[AnnotationAssets]; got != tt.want {
				t.Errorf("assets annotation = %q, want %q", got, tt.want)
			}
			if got := PodAssets(p); !slices.Equal(got, tt.assets) {
				t.Errorf("PodAssets = %v, want %v", got, tt.assets)
			}
		})
	}
}

func TestSessionPod_gpu(t *testing.T) {
	p := mustPod(t, baseSession())
	if p.Spec.NodeSelector[corev1.LabelHostname] != "etu-pc-6" || len(p.Spec.NodeSelector) != 1 {
		t.Errorf("nodeSelector = %v", p.Spec.NodeSelector)
	}
	if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName != "nvidia" {
		t.Error("runtimeClassName is not nvidia")
	}
	c := container(p, SessionContainer)
	var visible *corev1.EnvVar
	env := map[string]string{}
	for i, e := range c.Env {
		env[e.Name] = e.Value
		if e.Name == "NVIDIA_VISIBLE_DEVICES" {
			visible = &c.Env[i]
		}
	}
	if visible == nil || visible.Value != "" || visible.ValueFrom == nil || visible.ValueFrom.FieldRef == nil ||
		visible.ValueFrom.FieldRef.FieldPath != "metadata.annotations['aura.dev/gpu-uuid']" {
		t.Errorf("NVIDIA_VISIBLE_DEVICES = %+v, want Downward API from aura.dev/gpu-uuid", visible)
	}
	if env["NVIDIA_DRIVER_CAPABILITIES"] != "all" || env["ACCEPT_EULA"] != "Y" || env["PRIVACY_CONSENT"] != "Y" {
		t.Errorf("env = %v", env)
	}
	// FR-020: device plugin не используется.
	for _, cc := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
		if len(cc.Resources.Limits) != 0 || len(cc.Resources.Requests) != 0 {
			t.Errorf("container %s requests resources %+v", cc.Name, cc.Resources)
		}
	}
}

func TestSessionPod_isaacSimArgs(t *testing.T) {
	c := container(mustPod(t, baseSession()), SessionContainer)
	if !slices.Equal(c.Command, []string{"/isaac-sim/runheadless.sh"}) {
		t.Errorf("command = %v", c.Command)
	}
	for _, want := range []string{
		"--/exts/omni.services.transport.server.http/port=8111",
		"--/app/livestream/port=49100",
		"--/app/livestream/publicEndpointAddress=$(POD_IP)",
		"--/persistent/isaac/asset_root/default=/data/assets/nvidia/isaac/5.1",
		"--/persistent/isaac/asset_root/cloud=/data/assets/nvidia/isaac/5.1",
	} {
		if !slices.Contains(c.Args, want) {
			t.Errorf("args %v do not contain %s", c.Args, want)
		}
	}
	i := slices.Index(c.Args, "--exec")
	if i < 0 || i+1 >= len(c.Args) || c.Args[i+1] != "/workspace/scripts/scene_server.py" {
		t.Errorf("args %v: want --exec /workspace/scripts/scene_server.py", c.Args)
	}
	var podIP bool
	for _, e := range c.Env {
		if e.Name == "POD_IP" && e.ValueFrom != nil && e.ValueFrom.FieldRef.FieldPath == "status.podIP" {
			podIP = true
		}
	}
	if !podIP {
		t.Error("POD_IP is not taken from status.podIP")
	}
	for _, a := range c.Args {
		if strings.HasPrefix(a, "--/aura/snapshotId") {
			t.Errorf("snapshot argument %s without a snapshot", a)
		}
	}
}

func TestSessionPod_restartPolicy(t *testing.T) {
	tests := []struct {
		restart string
		want    corev1.RestartPolicy
	}{
		{"", corev1.RestartPolicyOnFailure},
		{RestartOnFailure, corev1.RestartPolicyOnFailure},
		{RestartAlways, corev1.RestartPolicyAlways},
	}
	for _, tt := range tests {
		s := baseSession()
		s.Restart = tt.restart
		if got := mustPod(t, s).Spec.RestartPolicy; got != tt.want {
			t.Errorf("restart %q → %s, want %s", tt.restart, got, tt.want)
		}
	}
}

func TestSessionPod_probes(t *testing.T) {
	c := container(mustPod(t, baseSession()), SessionContainer)
	for name, p := range map[string]*corev1.Probe{"startup": c.StartupProbe, "readiness": c.ReadinessProbe} {
		if p == nil || p.HTTPGet == nil || p.HTTPGet.Path != "/aura/ready" || p.HTTPGet.Port.IntValue() != 8111 || p.TimeoutSeconds != 5 {
			t.Errorf("%s probe = %+v, want GET :8111/aura/ready with 5s timeout", name, p)
		}
	}
	if total := c.StartupProbe.InitialDelaySeconds + c.StartupProbe.PeriodSeconds*c.StartupProbe.FailureThreshold; total < 900 {
		t.Errorf("startup probe allows %ds, want at least 15 minutes", total)
	}
	if c.LivenessProbe != nil {
		t.Error("liveness probe would restart a busy session")
	}
}

func TestSessionPod_kitCache(t *testing.T) {
	tests := []struct {
		mode, want string
	}{
		{KitCachePerGPU, "/var/lib/aura/kit-cache/GPU-83138fc1-d198-e128-24e2-80d06cbf0749/session"},
		{KitCachePerInstance, "/var/lib/aura/kit-cache/GPU-83138fc1-d198-e128-24e2-80d06cbf0749/session/a1b2c3d4"},
	}
	for _, tt := range tests {
		s := baseSession()
		s.KitCacheMode = tt.mode
		p := mustPod(t, s)
		v := volume(p, "kit-cache")
		if v == nil || v.HostPath == nil || v.HostPath.Path != tt.want || *v.HostPath.Type != corev1.HostPathDirectoryOrCreate {
			t.Errorf("mode %s: kit-cache = %+v, want hostPath %s", tt.mode, v, tt.want)
		}
	}
}

func TestSessionPod_volumes(t *testing.T) {
	p := mustPod(t, baseSession())
	if v := volume(p, "scripts"); v == nil || v.ConfigMap == nil || v.ConfigMap.Name != "aura-scene-server" {
		t.Errorf("scripts volume = %+v", v)
	}
	if v := volume(p, "assets-cache"); v == nil || v.HostPath == nil || v.HostPath.Path != "/var/lib/aura/cache/assets" {
		t.Errorf("assets-cache volume = %+v", v)
	}
	if v := volume(p, "snapshots"); v == nil || v.EmptyDir == nil {
		t.Errorf("snapshots volume = %+v", v)
	}

	mounts := func(c *corev1.Container) map[string]corev1.VolumeMount {
		m := map[string]corev1.VolumeMount{}
		for _, vm := range c.VolumeMounts {
			m[vm.Name] = vm
		}
		return m
	}
	sim := mounts(container(p, SessionContainer))
	if m := sim["assets-cache"]; m.MountPath != "/data/assets" || !m.ReadOnly {
		t.Errorf("isaac-sim assets mount = %+v, want read-only /data/assets", m)
	}
	if m := sim["scripts"]; m.MountPath != "/workspace/scripts" || !m.ReadOnly {
		t.Errorf("isaac-sim scripts mount = %+v", m)
	}
	if m := sim["kit-cache"]; m.MountPath != "/isaac-sim/kit/cache" || m.ReadOnly {
		t.Errorf("isaac-sim kit-cache mount = %+v", m)
	}
	fetch := mounts(container(p, FetchContainer))
	if fetch["kit-cache"].MountPath != "/cache/kit" || fetch["assets-cache"].MountPath != "/cache/assets" || fetch["snapshots"].MountPath != "/snapshots" {
		t.Errorf("fetch mounts = %+v", fetch)
	}
	if sync := mounts(container(p, SyncContainer)); sync["snapshots"].MountPath != "/snapshots" {
		t.Errorf("sync mounts = %+v", sync)
	}
}

func TestSessionPod_initContainers(t *testing.T) {
	p := mustPod(t, baseSession())
	if len(p.Spec.InitContainers) != 2 || p.Spec.InitContainers[0].Name != FetchContainer || p.Spec.InitContainers[1].Name != SyncContainer {
		t.Fatalf("init containers = %v, want fetch then sync", p.Spec.InitContainers)
	}
	fetch, sync := &p.Spec.InitContainers[0], &p.Spec.InitContainers[1]
	if fetch.RestartPolicy != nil {
		t.Error("fetch must be a regular init container")
	}
	if sync.RestartPolicy == nil || *sync.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Error("sync must be a native sidecar (restartPolicy: Always)")
	}
	for _, c := range []*corev1.Container{fetch, sync} {
		if c.Image != "rclone/rclone:1.75.2" || len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != "aura-s3" {
			t.Errorf("%s: image %s, envFrom %+v", c.Name, c.Image, c.EnvFrom)
		}
	}
}

func TestSessionPod_snapshot(t *testing.T) {
	s := baseSession()
	s.SnapshotID = "warehouse-v3"
	p := mustPod(t, s)
	if p.Annotations[AnnotationSnapshot] != "warehouse-v3" {
		t.Errorf("snapshot annotation = %q", p.Annotations[AnnotationSnapshot])
	}
	if !slices.Contains(container(p, SessionContainer).Args, "--/aura/snapshotId=warehouse-v3") {
		t.Error("snapshot argument is missing")
	}
	fetchScript := container(p, FetchContainer).Args[0]
	if !strings.Contains(fetchScript, "rclone copy 's3:snapshots/warehouse-v3' '/snapshots/warehouse-v3'") ||
		!strings.Contains(fetchScript, "test -s '/snapshots/warehouse-v3/config.json'") ||
		!strings.HasSuffix(fetchScript, "chown -R 1234:1234 /snapshots") {
		t.Errorf("fetch script does not download the snapshot or chown it:\n%s", fetchScript)
	}
}

func TestSessionPod_requiredSnapshotScene(t *testing.T) {
	s := baseSession()
	s.SnapshotID, s.SnapshotHasScene = "saved", true
	p := mustPod(t, s)
	if !slices.Contains(container(p, SessionContainer).Args, "--/aura/snapshotHasScene=true") {
		t.Error("missing required-scene flag")
	}
	script := container(p, FetchContainer).Args[0]
	if !strings.Contains(script, "test -s '/snapshots/saved/scene.usd'") {
		t.Error("fetch does not require the snapshot scene")
	}
	s.SnapshotHasScene = false
	p = mustPod(t, s)
	if !slices.Contains(container(p, SessionContainer).Args, "--/aura/snapshotHasScene=false") || strings.Contains(container(p, FetchContainer).Args[0], "test -s '/snapshots/saved/scene.usd'") {
		t.Error("config-only snapshot requires a scene")
	}
}

func TestSessionPod_invalid(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(*Session)
		wantErr string
	}{
		{"no gpu", func(s *Session) { s.GPUUUID = "" }, "gpu uuid is required"},
		{"no node", func(s *Session) { s.Node = "" }, "node is required"},
		{"no id", func(s *Session) { s.ID = "" }, "id is required"},
		{"bad restart", func(s *Session) { s.Restart = "never" }, "restart must be"},
		{"bad cache mode", func(s *Session) { s.KitCacheMode = "shared" }, "unknown kit cache mode"},
		{"owner not usable as label", func(s *Session) { s.Owner = "Ivan Petrov" }, "aura.dev/owner"},
		{"name ends with dash", func(s *Session) { s.Name = "scene-" }, "aura.dev/name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := baseSession()
			tt.modify(&s)
			_, err := SessionPod(s)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestSessionPodName(t *testing.T) {
	tests := []struct {
		name, want string
	}{
		{"warehouse", "aura-inst-warehouse-a1b2c3d4"},
		{"My_Scene.v2", "aura-inst-my-scene-v2-a1b2c3d4"},
		{"__x__", "aura-inst-x-a1b2c3d4"},
		{"___", "aura-inst-a1b2c3d4"},
		{strings.Repeat("a", 49), "aura-inst-" + strings.Repeat("a", 40) + "-a1b2c3d4"},
	}
	for _, tt := range tests {
		got := SessionPodName(tt.name, "a1b2c3d4")
		if got != tt.want {
			t.Errorf("SessionPodName(%q) = %q, want %q", tt.name, got, tt.want)
		}
		if errs := validation.IsDNS1123Label(got); len(errs) != 0 {
			t.Errorf("SessionPodName(%q) = %q is not a valid pod name: %v", tt.name, got, errs)
		}
	}
}

func TestFetchScript(t *testing.T) {
	got := FetchScript(1234, []string{"g1_29dof/", "nvidia/isaac/5.1/Isaac/Robots/"}, "", false)
	want := strings.Join([]string{
		"set -eu",
		"chown 1234:1234 /cache/kit",
		"chown -R 1234:1234 /snapshots",
		"echo 'AURA_STAGE assets: synchronizing asset prefixes'",
		"flock '/cache/assets/.aura-sync.lock' rclone sync 's3:assets/g1_29dof/' '/cache/assets/g1_29dof/'",
		"flock '/cache/assets/.aura-sync.lock' rclone sync 's3:assets/nvidia/isaac/5.1/Isaac/Robots/' '/cache/assets/nvidia/isaac/5.1/Isaac/Robots/'",
	}, "\n")
	if got != want {
		t.Errorf("FetchScript =\n%s\nwant\n%s", got, want)
	}
	if q := shellQuote("it's"); q != `'it'\''s'` {
		t.Errorf("shellQuote = %s", q)
	}
}

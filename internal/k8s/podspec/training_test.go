package podspec

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func baseTraining() Training {
	return Training{Namespace: "aura", ID: "deadbeef", Name: "Cartpole_Check", Env: "dev", Owner: "dev1", Node: "pc-1", GPUUUID: "GPU-a", GPUIndex: 1,
		Image: "nvcr.io/nvidia/isaac-lab:2.3.2", RcloneImage: "rclone/rclone:1.75.2", CodeSHA256: strings.Repeat("a", 64), Command: []string{"python", "train.py", "argument with spaces"}, CreatedAt: time.Unix(1794390000, 0)}
}

func TestTrainingJob(t *testing.T) {
	s := baseTraining()
	s.Assets = []string{"robot/"}
	s.Datasets = []string{"robot/", "dataset/"}
	s.EnvVars = map[string]string{"Z_VALUE": "last", "NUM_ENVS": "512"}
	j, err := TrainingJob(s)
	if err != nil {
		t.Fatal(err)
	}
	if j.Name != "aura-job-cartpole-check-deadbeef" || j.Namespace != "aura" {
		t.Errorf("metadata = %+v", j.ObjectMeta)
	}
	if *j.Spec.BackoffLimit != 0 || *j.Spec.TTLSecondsAfterFinished != 86400 {
		t.Errorf("Job policies = %+v", j.Spec)
	}
	p := &corev1.Pod{ObjectMeta: j.Spec.Template.ObjectMeta, Spec: j.Spec.Template.Spec}
	if !slices.Contains(p.Finalizers, PersistJobFinalizer) {
		t.Error("missing history finalizer")
	}
	if p.Labels[LabelManagedBy] != ManagedByAURA || p.Labels[LabelKind] != KindJob || p.Labels[LabelClass] != ClassTraining || p.Labels[LabelOwner] != s.Owner || p.Labels[LabelID] != s.ID {
		t.Errorf("pod labels = %v", p.Labels)
	}
	if p.Annotations[AnnotationGPUUUID] != s.GPUUUID || p.Annotations[AnnotationGPUIndex] != "1" {
		t.Errorf("gpu annotations = %v", p.Annotations)
	}
	if p.Spec.NodeSelector[corev1.LabelHostname] != s.Node || *p.Spec.RuntimeClassName != RuntimeClassNVIDIA || p.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("placement = %+v", p.Spec)
	}
	if *p.Spec.TerminationGracePeriodSeconds != DefaultJobGrace || *p.Spec.EnableServiceLinks || *p.Spec.AutomountServiceAccountToken {
		t.Error("incorrect lifecycle or service account settings")
	}
	if len(p.Spec.InitContainers) != 2 || p.Spec.InitContainers[0].Name != FetchContainer || p.Spec.InitContainers[1].Name != UploadContainer {
		t.Fatal("expected fetch then native upload sidecar")
	}
	train, upload, fetch := container(p, TrainContainer), container(p, UploadContainer), container(p, FetchContainer)
	if !reflect.DeepEqual(train.Command, s.Command) || train.WorkingDir != "/workspace/code" || train.Image != s.Image {
		t.Errorf("train config = %+v", train)
	}
	if len(train.EnvFrom) != 0 {
		t.Error("S3 credentials exposed to user code")
	}
	if upload.RestartPolicy == nil || *upload.RestartPolicy != corev1.ContainerRestartPolicyAlways || fetch.RestartPolicy != nil {
		t.Error("upload must be a native sidecar, fetch must not restart")
	}
	if upload.StartupProbe == nil || upload.StartupProbe.Exec == nil || !slices.Contains(upload.StartupProbe.Exec.Command, "test -f /tmp/aura-upload-ready") {
		t.Error("train must wait for the upload TERM handler")
	}
	if !reflect.DeepEqual(upload.Command, []string{"/bin/sh", "/aura/bin/train-upload"}) {
		t.Errorf("upload command = %v", upload.Command)
	}
	for _, c := range []*corev1.Container{fetch, upload} {
		if c.Image != s.RcloneImage || len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != S3Secret {
			t.Errorf("%s: incorrect S3 config", c.Name)
		}
	}
	for _, c := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
		if len(c.Resources.Limits) != 0 || len(c.Resources.Requests) != 0 || c.ImagePullPolicy != corev1.PullIfNotPresent {
			t.Errorf("%s requests a device plugin or pulls an unavailable image", c.Name)
		}
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range train.Env {
		if _, dup := env[e.Name]; dup {
			t.Errorf("duplicate env %s", e.Name)
		}
		env[e.Name] = e
	}
	if env["NVIDIA_VISIBLE_DEVICES"].ValueFrom.FieldRef.FieldPath != "metadata.annotations['aura.dev/gpu-uuid']" || env["NVIDIA_DRIVER_CAPABILITIES"].Value != "all" {
		t.Error("GPU must be assigned through Downward API")
	}
	if env["PATH"].Value != "/aura/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" || env["AURA_OUTPUT_DIR"].Value != "/output" || env["AURA_JOB_ID"].Value != s.ID || env["NUM_ENVS"].Value != "512" {
		t.Errorf("env = %v", env)
	}
	if _, ok := env["AURA_RESUME_FROM"]; ok {
		t.Error("resume env without a source")
	}
	for _, name := range []string{"code", "assets-cache", "resume", "train-bin"} {
		found := false
		for _, m := range train.VolumeMounts {
			if m.Name == name {
				found = true
				if !m.ReadOnly {
					t.Errorf("%s is writable", name)
				}
			}
		}
		if !found {
			t.Errorf("missing mount %s", name)
		}
	}
	if volume(p, "kit-cache").HostPath.Path != "/var/lib/aura/kit-cache/GPU-a/training" || *volume(p, "train-bin").ConfigMap.DefaultMode != 0755 {
		t.Error("incorrect cache or executable script mode")
	}
	if strings.Count(fetch.Args[0], "s3:assets/robot/") != 1 || !strings.Contains(fetch.Args[0], "s3:assets/dataset/") {
		t.Error("asset and dataset prefixes must share the cache and be deduplicated")
	}
	j2, err := TrainingJob(s)
	if err != nil || !reflect.DeepEqual(j, j2) {
		t.Error("builder must be deterministic")
	}
}

func TestTrainingJobResume(t *testing.T) {
	s := baseTraining()
	s.ResumeFrom = "cafebabe"
	s.GraceSeconds = 300
	j, err := TrainingJob(s)
	if err != nil {
		t.Fatal(err)
	}
	p := &corev1.Pod{Spec: j.Spec.Template.Spec}
	if *p.Spec.TerminationGracePeriodSeconds != 300 {
		t.Error("grace was not preserved")
	}
	train := container(p, TrainContainer)
	if !slices.ContainsFunc(train.Env, func(e corev1.EnvVar) bool { return e.Name == "AURA_RESUME_FROM" && e.Value == "/resume" }) {
		t.Error("missing resume env")
	}
	script := container(p, FetchContainer).Args[0]
	for _, text := range []string{"s3:runs/cafebabe/.aura/complete.json", "test -s /tmp/aura-resume-complete.json", "rclone copy 's3:runs/cafebabe' /resume --exclude '/.aura/**'", "resume has no files"} {
		if !strings.Contains(script, text) {
			t.Errorf("missing resume guard %q", text)
		}
	}
}

func TestTrainingJobInvalid(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Training)
	}{
		{"empty gpu", func(s *Training) { s.GPUUUID = "" }}, {"gpu traversal", func(s *Training) { s.GPUUUID = "GPU-a/../../etc" }},
		{"empty node", func(s *Training) { s.Node = "" }}, {"negative index", func(s *Training) { s.GPUIndex = -1 }},
		{"id", func(s *Training) { s.ID = "wrong" }}, {"hash", func(s *Training) { s.CodeSHA256 = "../code" }},
		{"empty command", func(s *Training) { s.Command = nil }}, {"blank executable", func(s *Training) { s.Command = []string{" "} }}, {"NUL", func(s *Training) { s.Command = []string{"python", "a\x00b"} }},
		{"image", func(s *Training) { s.Image = "" }}, {"rclone", func(s *Training) { s.RcloneImage = "" }}, {"name", func(s *Training) { s.Name = "bad name" }}, {"owner", func(s *Training) { s.Owner = "bad owner" }},
		{"env", func(s *Training) { s.Env = "stage" }}, {"grace", func(s *Training) { s.GraceSeconds = 901 }}, {"negative grace", func(s *Training) { s.GraceSeconds = -1 }},
		{"resume id", func(s *Training) { s.ResumeFrom = "../abc" }}, {"self resume", func(s *Training) { s.ResumeFrom = s.ID }},
		{"asset traversal", func(s *Training) { s.Assets = []string{"robot/../"} }}, {"absolute dataset", func(s *Training) { s.Datasets = []string{"/dataset/"} }}, {"duplicate", func(s *Training) { s.Assets = []string{"robot/", "robot/"} }},
		{"AURA_JOB_ID", func(s *Training) { s.EnvVars = map[string]string{"AURA_JOB_ID": "override"} }}, {"NVIDIA", func(s *Training) { s.EnvVars = map[string]string{"NVIDIA_VISIBLE_DEVICES": "all"} }},
		{"PATH", func(s *Training) { s.EnvVars = map[string]string{"PATH": "/tmp"} }}, {"env key", func(s *Training) { s.EnvVars = map[string]string{"bad-key": "x"} }}, {"env NUL", func(s *Training) { s.EnvVars = map[string]string{"KEY": "\x00"} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := baseTraining()
			tt.change(&s)
			if _, err := TrainingJob(s); err == nil {
				t.Fatal("invalid job accepted")
			}
		})
	}
}

func TestTrainingFetchVerifiesCodeBeforeExtraction(t *testing.T) {
	script := TrainingFetchScript(baseTraining())
	if !(strings.Index(script, "rclone copyto") < strings.Index(script, "sha256sum -c -") && strings.Index(script, "sha256sum -c -") < strings.Index(script, "tar -xzf")) {
		t.Errorf("unsafe code extraction order:\n%s", script)
	}
	if strings.Contains(script, "chown") {
		t.Error("training must not chown the session shader cache")
	}
}

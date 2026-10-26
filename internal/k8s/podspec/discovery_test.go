package podspec

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestDiscoveryPod(t *testing.T) {
	p := DiscoveryPod("aura", "etu-pc-6", "nvcr.io/nvidia/isaac-sim:5.1.0")

	if p.Name != "aura-gpu-discovery-etu-pc-6" || p.Namespace != "aura" {
		t.Errorf("name = %s/%s", p.Namespace, p.Name)
	}
	if p.Labels[LabelManagedBy] != "aura" || p.Labels[LabelKind] != "gpu-discovery" {
		t.Errorf("labels = %v", p.Labels)
	}
	if p.Spec.NodeSelector[corev1.LabelHostname] != "etu-pc-6" {
		t.Errorf("nodeSelector = %v", p.Spec.NodeSelector)
	}
	if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName != "nvidia" {
		t.Errorf("runtimeClassName = %v, want nvidia", p.Spec.RuntimeClassName)
	}
	if p.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy = %s, want Never", p.Spec.RestartPolicy)
	}
	if len(p.Spec.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(p.Spec.Containers))
	}
	c := p.Spec.Containers[0]
	if c.Name != DiscoveryContainer || c.Image != "nvcr.io/nvidia/isaac-sim:5.1.0" || c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("container = %s %s %s", c.Name, c.Image, c.ImagePullPolicy)
	}
	wantCmd := []string{"nvidia-smi", "--query-gpu=index,uuid,name,memory.total", "--format=csv,noheader,nounits"}
	if !slices.Equal(c.Command, wantCmd) {
		t.Errorf("command = %v, want %v", c.Command, wantCmd)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["NVIDIA_VISIBLE_DEVICES"] != "all" || env["NVIDIA_DRIVER_CAPABILITIES"] != "utility" {
		t.Errorf("env = %v", env)
	}
	// Поду обнаружения не нужны ресурсы nvidia.com/gpu: device plugin не
	// используется (FR-020).
	if len(c.Resources.Limits) != 0 || len(c.Resources.Requests) != 0 {
		t.Errorf("resources = %+v, want none", c.Resources)
	}
}

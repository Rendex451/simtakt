// Package podspec строит спецификации подов инстансов, Job обучения и подов
// обнаружения карт (contracts/workloads.md). Функции пакета чистые: они не
// обращаются к Kubernetes API.
package podspec

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// Метки и аннотации подов AURA (data-model.md).
const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedByAURA  = "aura"
	LabelKind      = "aura.dev/kind"

	KindGPUDiscovery = "gpu-discovery"

	RuntimeClassNVIDIA = "nvidia"
)

// DiscoveryContainer — имя контейнера пода обнаружения; из него читается лог.
const DiscoveryContainer = "smi"

// DiscoveryPodName — имя пода обнаружения карт ноды.
func DiscoveryPodName(node string) string {
	return "aura-gpu-discovery-" + node
}

// DiscoveryPod — под, который печатает карты ноды в формате CSV. nvidia-smi
// приходит в контейнер от nvidia-container-runtime, поэтому подходит образ,
// который уже есть на ноде.
func DiscoveryPod(namespace, node, image string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DiscoveryPodName(node),
			Namespace: namespace,
			Labels: map[string]string{
				LabelManagedBy: ManagedByAURA,
				LabelKind:      KindGPUDiscovery,
			},
		},
		Spec: corev1.PodSpec{
			NodeSelector:                  map[string]string{corev1.LabelHostname: node},
			RuntimeClassName:              ptr.To(RuntimeClassNVIDIA),
			RestartPolicy:                 corev1.RestartPolicyNever,
			EnableServiceLinks:            ptr.To(false),
			TerminationGracePeriodSeconds: ptr.To[int64](0),
			Containers: []corev1.Container{{
				Name:            DiscoveryContainer,
				Image:           image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"nvidia-smi", "--query-gpu=index,uuid,name,memory.total", "--format=csv,noheader,nounits"},
				Env: []corev1.EnvVar{
					{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"},
					{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "utility"},
				},
			}},
		},
	}
}

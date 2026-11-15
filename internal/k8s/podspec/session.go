package podspec

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

// Порты и пути сессии Isaac Sim (FR-006, contracts/workloads.md).
const (
	SceneServerPort = 8111
	SceneHealthPath = "/aura/health"
	SceneReadyPath  = "/aura/ready"
	LivestreamPort  = 49100
	MediaPort       = 47998

	SessionContainer = "isaac-sim"
	FetchContainer   = "fetch"
	SyncContainer    = "sync"

	SceneServerConfigMap = "aura-scene-server"
	S3Secret             = "aura-s3"

	// NVIDIAAssetRoot — корень ассетов NVIDIA в кэше ноды (FR-046).
	NVIDIAAssetRoot = "/data/assets/nvidia/isaac/5.1"

	hostAssetsCache = "/var/lib/aura/cache/assets"
	hostKitCache    = "/var/lib/aura/kit-cache"
)

// Режимы кэша шейдеров (FR-045).
const (
	KitCachePerGPU      = "per-gpu"
	KitCachePerInstance = "per-instance"
)

// Политики перезапуска инстанса в запросе (FR-003).
const (
	RestartOnFailure = "on-failure"
	RestartAlways    = "always"
)

// Session — всё, что нужно для пода инстанса.
type Session struct {
	InputSnapshot  string
	ProjectVersion string
	Namespace      string
	ID             string
	Name           string
	Env            string
	Owner          string
	Profile        string

	Node     string
	GPUUUID  string
	GPUIndex int

	SnapshotID       string
	SnapshotHasScene bool
	// Assets — префиксы бакета assets, каждый оканчивается на «/».
	Assets  []string
	Restart string

	CreatedAt time.Time

	IsaacSimImage string
	RcloneImage   string
	IsaacSimUID   int
	KitCacheMode  string
}

var inputSnapshotPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

var invalidPodNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// SessionPodName — имя пода инстанса. Имя инстанса допускает заглавные
// буквы, «_» и «.», а имя пода — нет, поэтому оно нормализуется; исходное
// имя хранится в метке aura.dev/name.
func SessionPodName(name, id string) string {
	n := invalidPodNameChars.ReplaceAllString(strings.ToLower(name), "-")
	n = strings.Trim(n, "-")
	if len(n) > 40 {
		n = strings.TrimRight(n[:40], "-")
	}
	if n == "" {
		return "aura-inst-" + id
	}
	return "aura-inst-" + n + "-" + id
}

// PodAssets — префиксы ассетов пода из аннотации aura.dev/assets.
func PodAssets(p *corev1.Pod) []string {
	var assets []string
	if v := p.Annotations[AnnotationAssets]; v != "" {
		_ = json.Unmarshal([]byte(v), &assets)
	}
	return assets
}

// KitCacheHostPath — каталог кэша шейдеров сессии на ноде (FR-045).
func KitCacheHostPath(mode, gpuUUID, id string) string {
	p := hostKitCache + "/" + gpuUUID + "/session"
	if mode == KitCachePerInstance {
		p += "/" + id
	}
	return p
}

// FetchScript — команда init-контейнера fetch: передаёт кэш шейдеров и
// каталог снапшотов пользователю образа Isaac Sim, синхронизирует префиксы
// ассетов в кэш ноды под блокировкой и скачивает снапшот. Любая ошибка
// завершает контейнер с ненулевым кодом, и под не стартует.
func FetchScript(uid int, assets []string, snapshotID string, hasScene bool) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf("chown %d:%d /cache/kit", uid, uid),
		fmt.Sprintf("chown -R %d:%d /snapshots", uid, uid),
	}
	lines = append(lines, "echo 'AURA_STAGE assets: synchronizing asset prefixes'")
	lines = append(lines, assetSyncCommands(assets)...)
	if snapshotID != "" {
		lines = append(lines,
			fmt.Sprintf("rclone copy %s %s", shellQuote("s3:snapshots/"+snapshotID), shellQuote("/snapshots/"+snapshotID)),
			fmt.Sprintf("test -s %s || { echo 'snapshot config.json is missing or empty' >&2; exit 1; }", shellQuote("/snapshots/"+snapshotID+"/config.json")),
		)
		if hasScene {
			lines = append(lines, fmt.Sprintf("test -s %s || { echo 'snapshot scene.usd is missing or empty' >&2; exit 1; }", shellQuote("/snapshots/"+snapshotID+"/scene.usd")))
		}
		lines = append(lines, fmt.Sprintf("chown -R %d:%d /snapshots", uid, uid))
	}
	return strings.Join(lines, "\n")
}

func assetSyncCommands(prefixes []string) []string {
	var lines []string
	for _, prefix := range prefixes {
		lines = append(lines, fmt.Sprintf("flock %s rclone sync %s %s",
			shellQuote("/cache/assets/.aura-sync.lock"), shellQuote("s3:assets/"+prefix), shellQuote("/cache/assets/"+prefix)))
	}
	return lines
}

// syncScript держит контейнер sync живым до остановки пода: менеджер
// выгружает снапшоты, выполняя в нём rclone через pods/exec.
const syncScript = `trap 'exit 0' TERM; while true; do sleep 3600 & wait $!; done`

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func labelValue(errs []error, key, value string) []error {
	for _, msg := range validation.IsValidLabelValue(value) {
		errs = append(errs, fmt.Errorf("label %s=%q: %s", key, value, msg))
	}
	return errs
}

// SessionPod строит под инстанса по contracts/workloads.md. Под без карты
// не строится: пустая аннотация aura.dev/gpu-uuid не даёт ошибки при
// запуске, и под стартовал бы молча без карты.
func SessionPod(s Session) (*corev1.Pod, error) {
	var errs []error
	if s.InputSnapshot != "" && !inputSnapshotPattern.MatchString(s.InputSnapshot) {
		errs = append(errs, errors.New("invalid input snapshot"))
	}
	if s.GPUUUID == "" {
		errs = append(errs, errors.New("gpu uuid is required"))
	}
	if s.Node == "" {
		errs = append(errs, errors.New("node is required"))
	}
	if s.ID == "" {
		errs = append(errs, errors.New("id is required"))
	}
	var restart corev1.RestartPolicy
	switch s.Restart {
	case "", RestartOnFailure:
		restart = corev1.RestartPolicyOnFailure
	case RestartAlways:
		restart = corev1.RestartPolicyAlways
	default:
		errs = append(errs, fmt.Errorf("restart must be %q or %q, got %q", RestartOnFailure, RestartAlways, s.Restart))
	}
	if s.KitCacheMode != KitCachePerGPU && s.KitCacheMode != KitCachePerInstance {
		errs = append(errs, fmt.Errorf("unknown kit cache mode %q", s.KitCacheMode))
	}

	labels := map[string]string{
		LabelManagedBy: ManagedByAURA,
		LabelKind:      KindInstance,
		LabelClass:     ClassSession,
		LabelID:        s.ID,
		LabelName:      s.Name,
		LabelEnv:       s.Env,
		LabelOwner:     s.Owner,
	}
	if s.Profile != "" {
		labels[LabelProfile] = s.Profile
	}
	for k, v := range labels {
		errs = labelValue(errs, k, v)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("invalid session pod: %w", err)
	}

	annotations := map[string]string{
		AnnotationGPUUUID:   s.GPUUUID,
		AnnotationGPUIndex:  strconv.Itoa(s.GPUIndex),
		AnnotationCreatedAt: s.CreatedAt.UTC().Format(time.RFC3339),
	}
	if s.InputSnapshot != "" {
		annotations["aura.dev/input-snapshot"] = s.InputSnapshot
	}
	if s.ProjectVersion != "" {
		annotations["aura.dev/project-version"] = s.ProjectVersion
	}
	args := []string{
		fmt.Sprintf("--/exts/omni.services.transport.server.http/port=%d", SceneServerPort),
		fmt.Sprintf("--/app/livestream/port=%d", LivestreamPort),
		"--/app/livestream/publicEndpointAddress=$(POD_IP)",
		"--exec",
		"/workspace/scripts/scene_server.py",
		"--/persistent/isaac/asset_root/default=" + NVIDIAAssetRoot,
		"--/persistent/isaac/asset_root/cloud=" + NVIDIAAssetRoot,
	}
	if len(s.Assets) > 0 {
		b, _ := json.Marshal(s.Assets)
		annotations[AnnotationAssets] = string(b)
	}
	if s.SnapshotID != "" {
		annotations[AnnotationSnapshot] = s.SnapshotID
		args = append(args, "--/aura/snapshotId="+s.SnapshotID)
		args = append(args, "--/aura/snapshotHasScene="+strconv.FormatBool(s.SnapshotHasScene))
	}

	healthProbe := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: SceneReadyPath, Port: intstr.FromInt32(SceneServerPort)}}
	s3 := []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: S3Secret}}}}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        SessionPodName(s.Name, s.ID),
			Namespace:   s.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			NodeSelector:       map[string]string{corev1.LabelHostname: s.Node},
			RuntimeClassName:   ptr.To(RuntimeClassNVIDIA),
			RestartPolicy:      restart,
			EnableServiceLinks: ptr.To(false),
			InitContainers: []corev1.Container{
				{
					Name:            FetchContainer,
					Image:           s.RcloneImage,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"/bin/sh", "-c"},
					Args:            []string{sessionFetchScript(s)},
					EnvFrom:         s3,
					VolumeMounts: []corev1.VolumeMount{
						{Name: "assets-cache", MountPath: "/cache/assets"},
						{Name: "snapshots", MountPath: "/snapshots"},
						{Name: "kit-cache", MountPath: "/cache/kit"},
					},
				},
				{
					Name:            SyncContainer,
					Image:           s.RcloneImage,
					ImagePullPolicy: corev1.PullIfNotPresent,
					// Нативный sidecar: работает всё время жизни пода.
					RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
					Command:       []string{"/bin/sh", "-c", syncScript},
					EnvFrom:       s3,
					VolumeMounts:  []corev1.VolumeMount{{Name: "snapshots", MountPath: "/snapshots"}},
				},
			},
			Containers: []corev1.Container{{
				Name:            SessionContainer,
				Image:           s.IsaacSimImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"/isaac-sim/runheadless.sh"},
				Args:            args,
				Env: []corev1.EnvVar{
					{Name: "POD_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"}}},
					{Name: "NVIDIA_VISIBLE_DEVICES", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "metadata.annotations['" + AnnotationGPUUUID + "']",
					}}},
					{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "all"},
					{Name: "ACCEPT_EULA", Value: "Y"},
					{Name: "PRIVACY_CONSENT", Value: "Y"},
				},
				Ports: []corev1.ContainerPort{
					{ContainerPort: LivestreamPort, Protocol: corev1.ProtocolTCP},
					{ContainerPort: MediaPort, Protocol: corev1.ProtocolUDP},
					{ContainerPort: SceneServerPort, Protocol: corev1.ProtocolTCP},
				},
				// Зависший старт перезапускает kubelet; IP пода сохраняется.
				// Первый старт с пустым кэшем шейдеров долгий — до 15 минут.
				StartupProbe: &corev1.Probe{
					ProbeHandler:        healthProbe,
					InitialDelaySeconds: 30,
					PeriodSeconds:       10,
					TimeoutSeconds:      5,
					FailureThreshold:    90,
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler:     healthProbe,
					PeriodSeconds:    10,
					TimeoutSeconds:   5,
					FailureThreshold: 3,
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "scripts", MountPath: "/workspace/scripts", ReadOnly: true},
					{Name: "assets-cache", MountPath: "/data/assets", ReadOnly: true},
					{Name: "snapshots", MountPath: "/snapshots"},
					{Name: "kit-cache", MountPath: "/isaac-sim/kit/cache"},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "scripts", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: SceneServerConfigMap},
				}}},
				{Name: "assets-cache", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: inputCachePath(s.InputSnapshot), Type: ptr.To(corev1.HostPathDirectoryOrCreate),
				}}},
				{Name: "snapshots", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "kit-cache", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: KitCacheHostPath(s.KitCacheMode, s.GPUUUID, s.ID), Type: ptr.To(corev1.HostPathDirectoryOrCreate),
				}}},
			},
		},
	}, nil
}

func inputCachePath(snapshot string) string {
	if snapshot == "" {
		return hostAssetsCache
	}
	return "/var/lib/aura/cache/project-inputs/" + snapshot
}
func pinnedInputCommands(snapshot string) []string {
	return []string{
		"echo 'AURA_STAGE inputs: downloading pinned assets and datasets'",
		fmt.Sprintf("flock /cache/assets/.aura-sync.lock rclone sync %s /cache/assets --exclude '/.aura-sync.lock'", shellQuote("s3:code/inputs/"+snapshot)),
		"test -s /cache/assets/.aura-inputs.json",
	}
}
func sessionFetchScript(s Session) string {
	script := FetchScript(s.IsaacSimUID, s.Assets, s.SnapshotID, s.SnapshotHasScene)
	if s.InputSnapshot != "" {
		script = FetchScript(s.IsaacSimUID, nil, s.SnapshotID, s.SnapshotHasScene) + "\n" + strings.Join(pinnedInputCommands(s.InputSnapshot), "\n")
	}
	return script
}

package podspec

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

const (
	TrainContainer      = "train"
	UploadContainer     = "upload"
	TrainConfigMap      = "aura-train-bin"
	PersistJobFinalizer = "aura.dev/persist-job"
	DefaultJobGrace     = int64(120)
	MaxJobGrace         = int64(900)
	JobTTLSeconds       = int32(86400)
	// CompleteMarker — служебный ключ относительно runs/<job-id>/.
	CompleteMarker = ".aura/complete.json"
)

var (
	workloadIDPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)
	codeHashPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	envKeyPattern     = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	prefixPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*/$`)
	gpuUUIDPattern    = regexp.MustCompile(`^GPU-[A-Za-z0-9-]+$`)
)

// SecretRef задаёт источник переменной окружения в Kubernetes Secret.
type SecretRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// Training описывает один запуск. Command передаётся без shell.
// Assets и Datasets доступны в /data/assets.
type Training struct {
	ProjectID                       string
	ProjectVersion                  string
	InputSnapshot                   string
	SecretRefs                      map[string]SecretRef
	Namespace, ID, Name, Env, Owner string
	Node, GPUUUID                   string
	GPUIndex                        int
	Image, RcloneImage              string
	CodeSHA256                      string
	Command                         []string
	EnvVars                         map[string]string
	Assets, Datasets                []string
	ResumeFrom                      string
	GraceSeconds                    int64
	CreatedAt                       time.Time
}

func TrainingJobName(name, id string) string {
	return "aura-job-" + strings.TrimPrefix(SessionPodName(name, id), "aura-inst-")
}

// ValidatePrefixes не допускает выхода из каталога кэша ноды.
func ValidatePrefixes(prefixes []string) error {
	seen := map[string]bool{}
	for _, p := range prefixes {
		if len(p) > 1024 || !prefixPattern.MatchString(p) || strings.Contains("/"+p, "/../") || strings.Contains("/"+p, "/./") {
			return fmt.Errorf("invalid asset prefix %q", p)
		}
		if seen[p] {
			return fmt.Errorf("duplicate asset prefix %q", p)
		}
		seen[p] = true
	}
	return nil
}

func (s Training) validate() error {
	var errs []error
	if !workloadIDPattern.MatchString(s.ID) {
		errs = append(errs, errors.New("id must be 8 lowercase hex characters"))
	}
	if !codeHashPattern.MatchString(s.CodeSHA256) {
		errs = append(errs, errors.New("code_sha256 must be 64 lowercase hex characters"))
	}
	if s.Node == "" {
		errs = append(errs, errors.New("node is required"))
	}
	if !gpuUUIDPattern.MatchString(s.GPUUUID) {
		errs = append(errs, errors.New("valid gpu uuid is required"))
	}
	if s.GPUIndex < 0 {
		errs = append(errs, errors.New("gpu index must not be negative"))
	}
	if strings.TrimSpace(s.Image) == "" || strings.TrimSpace(s.RcloneImage) == "" {
		errs = append(errs, errors.New("training and rclone images are required"))
	}
	if s.Env != "dev" && s.Env != "prod" {
		errs = append(errs, errors.New("env must be dev or prod"))
	}
	if s.Name == "" || len(s.Name) > 49 {
		errs = append(errs, errors.New("name must contain 1 to 49 characters"))
	}
	if len(s.Command) == 0 || strings.TrimSpace(s.Command[0]) == "" {
		errs = append(errs, errors.New("command must be a nonempty array"))
	}
	for _, arg := range s.Command {
		if strings.ContainsRune(arg, '\x00') {
			errs = append(errs, errors.New("command contains NUL"))
		}
	}
	if s.ResumeFrom != "" && (!workloadIDPattern.MatchString(s.ResumeFrom) || s.ResumeFrom == s.ID) {
		errs = append(errs, errors.New("resume_from must reference another job id"))
	}
	if s.GraceSeconds < 0 || s.GraceSeconds > MaxJobGrace {
		errs = append(errs, fmt.Errorf("grace must be between 1 and %d, or 0 for default", MaxJobGrace))
	}
	errs = append(errs, ValidatePrefixes(s.Assets), ValidatePrefixes(s.Datasets))
	for k, v := range s.EnvVars {
		if !envKeyPattern.MatchString(k) || strings.HasPrefix(k, "AURA_") || strings.HasPrefix(k, "NVIDIA_") || k == "PATH" || strings.ContainsRune(v, '\x00') {
			errs = append(errs, fmt.Errorf("invalid or reserved env key %q", k))
		}
	}
	if s.ProjectVersion != "" && (!inputSnapshotPattern.MatchString(s.ProjectVersion) || !inputSnapshotPattern.MatchString(s.ProjectID)) {
		errs = append(errs, errors.New("invalid project identity"))
	}
	if s.InputSnapshot != "" && !inputSnapshotPattern.MatchString(s.InputSnapshot) {
		errs = append(errs, errors.New("invalid input snapshot"))
	}
	for k, ref := range s.SecretRefs {
		if !envKeyPattern.MatchString(k) || k == "PATH" || strings.HasPrefix(k, "AURA_") || strings.HasPrefix(k, "NVIDIA_") || len(validation.IsDNS1123Subdomain(ref.Name)) > 0 || len(validation.IsConfigMapKey(ref.Key)) > 0 {
			errs = append(errs, fmt.Errorf("invalid secret reference %s", k))
		}
		if _, ok := s.EnvVars[k]; ok {
			errs = append(errs, fmt.Errorf("duplicate variable %s", k))
		}
	}
	return errors.Join(errs...)
}

// TrainingFetchScript скачивает только проверенный сервером архив. Хэш
// проверяется повторно, чтобы tar не распаковал изменённый объект S3.
func TrainingFetchScript(s Training) string {
	lines := []string{
		"set -eu",
		"umask 022",
		"echo 'AURA_STAGE code: downloading and verifying code archive'",
		fmt.Sprintf("rclone copyto %s /tmp/aura-code.tar.gz", shellQuote("s3:code/"+s.CodeSHA256+".tar.gz")),
		fmt.Sprintf("printf '%%s  /tmp/aura-code.tar.gz\\n' %s | sha256sum -c -", shellQuote(s.CodeSHA256)),
		"tar -xzf /tmp/aura-code.tar.gz -C /workspace/code",
		"rm -f /tmp/aura-code.tar.gz",
	}
	if s.ProjectVersion != "" {
		lines = append(lines, fmt.Sprintf("rclone copyto %s /workspace/code/aura.yaml", shellQuote("s3:code/projects/"+s.ProjectVersion+"/aura.yaml")))
	}
	prefixes := slices.Clone(s.Assets)
	for _, p := range s.Datasets {
		if !slices.Contains(prefixes, p) {
			prefixes = append(prefixes, p)
		}
	}
	if s.InputSnapshot != "" {
		lines = append(lines, pinnedInputCommands(s.InputSnapshot)...)
	} else {
		lines = append(lines, assetSyncCommands(prefixes)...)
	}
	if s.ResumeFrom != "" {
		lines = append(lines,
			fmt.Sprintf("rclone copyto %s /tmp/aura-resume-complete.json", shellQuote("s3:runs/"+s.ResumeFrom+"/"+CompleteMarker)),
			"test -s /tmp/aura-resume-complete.json || { echo 'resume marker is empty' >&2; exit 1; }",
			fmt.Sprintf("rclone copy %s /resume --exclude '/.aura/**'", shellQuote("s3:runs/"+s.ResumeFrom)),
			"test -n \"$(find /resume -type f -print -quit)\" || { echo 'resume has no files' >&2; exit 1; }",
		)
	}
	return strings.Join(lines, "\n")
}

// TrainingJob — чистый построитель Job по contracts/workloads.md.
func TrainingJob(s Training) (*batchv1.Job, error) {
	if err := s.validate(); err != nil {
		return nil, fmt.Errorf("invalid training job: %w", err)
	}
	labels := map[string]string{LabelManagedBy: ManagedByAURA, LabelKind: KindJob, LabelClass: ClassTraining, LabelID: s.ID, LabelName: s.Name, LabelEnv: s.Env, LabelOwner: s.Owner}
	var errs []error
	for k, v := range labels {
		errs = labelValue(errs, k, v)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("invalid training labels: %w", err)
	}
	grace := s.GraceSeconds
	if grace == 0 {
		grace = DefaultJobGrace
	}
	annotations := map[string]string{
		AnnotationGPUUUID:   s.GPUUUID,
		AnnotationGPUIndex:  strconv.Itoa(s.GPUIndex),
		AnnotationCreatedAt: s.CreatedAt.UTC().Format(time.RFC3339),
	}
	if len(s.Assets) > 0 {
		b, _ := json.Marshal(s.Assets)
		annotations[AnnotationAssets] = string(b)
	}
	if len(s.Datasets) > 0 {
		b, _ := json.Marshal(s.Datasets)
		annotations["aura.dev/datasets"] = string(b)
	}
	annotations["aura.dev/code-sha256"] = s.CodeSHA256
	if s.ResumeFrom != "" {
		annotations["aura.dev/resume-from"] = s.ResumeFrom
	}
	s3env := []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: S3Secret}}}}
	trainBin := corev1.VolumeMount{Name: "train-bin", MountPath: "/aura/bin", ReadOnly: true}
	env := []corev1.EnvVar{
		{Name: "NVIDIA_VISIBLE_DEVICES", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + AnnotationGPUUUID + "']"}}},
		{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "all"}, {Name: "ACCEPT_EULA", Value: "Y"}, {Name: "PRIVACY_CONSENT", Value: "Y"},
		{Name: "AURA_JOB_ID", Value: s.ID}, {Name: "AURA_OUTPUT_DIR", Value: "/output"},
		{Name: "PATH", Value: "/aura/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		{Name: "PYTHONUNBUFFERED", Value: "1"},
	}
	if s.ProjectVersion != "" {
		env = append(env, corev1.EnvVar{Name: "AURA_PROJECT_ID", Value: s.ProjectID}, corev1.EnvVar{Name: "AURA_PROJECT_VERSION", Value: s.ProjectVersion})
	}
	if s.ResumeFrom != "" {
		env = append(env, corev1.EnvVar{Name: "AURA_RESUME_FROM", Value: "/resume"})
	}
	keys := make([]string, 0, len(s.EnvVars))
	for k := range s.EnvVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Пользовательские ключи заменяют допустимые значения по умолчанию без
	// дубликатов: PATH и привилегированные префиксы уже проверены выше.
	for _, k := range keys {
		i := slices.IndexFunc(env, func(v corev1.EnvVar) bool { return v.Name == k })
		v := corev1.EnvVar{Name: k, Value: s.EnvVars[k]}
		if i >= 0 {
			env[i] = v
		} else {
			env = append(env, v)
		}
	}
	secretKeys := make([]string, 0, len(s.SecretRefs))
	for k := range s.SecretRefs {
		secretKeys = append(secretKeys, k)
	}
	sort.Strings(secretKeys)
	for _, k := range secretKeys {
		ref := s.SecretRefs[k]
		env = append(env, corev1.EnvVar{Name: k, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: ref.Name}, Key: ref.Key}}})
	}
	fetch := corev1.Container{
		Name: FetchContainer, Image: s.RcloneImage, ImagePullPolicy: corev1.PullIfNotPresent,
		Command: []string{"/bin/sh", "-c"}, Args: []string{TrainingFetchScript(s)}, EnvFrom: s3env,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "code", MountPath: "/workspace/code"},
			{Name: "assets-cache", MountPath: "/cache/assets"},
			{Name: "resume", MountPath: "/resume"},
		},
	}
	upload := corev1.Container{
		Name: UploadContainer, Image: s.RcloneImage, ImagePullPolicy: corev1.PullIfNotPresent,
		RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
		Command:       []string{"/bin/sh", "/aura/bin/train-upload"}, EnvFrom: s3env,
		Env: []corev1.EnvVar{
			{Name: "AURA_JOB_ID", Value: s.ID},
			{Name: "AURA_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
		},
		// Native sidecar не выпускает train, пока обработчик TERM не готов.
		StartupProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"/bin/sh", "-c", "test -f /tmp/aura-upload-ready"}}},
			PeriodSeconds: 1, TimeoutSeconds: 1, FailureThreshold: 30,
		},
		VolumeMounts: []corev1.VolumeMount{{Name: "output", MountPath: "/output"}, trainBin},
	}
	train := corev1.Container{
		Name: TrainContainer, Image: s.Image, ImagePullPolicy: corev1.PullIfNotPresent,
		Command: slices.Clone(s.Command), WorkingDir: "/workspace/code", Env: env,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "code", MountPath: "/workspace/code", ReadOnly: true},
			{Name: "assets-cache", MountPath: "/data/assets", ReadOnly: true},
			{Name: "output", MountPath: "/output"},
			{Name: "resume", MountPath: "/resume", ReadOnly: true},
			{Name: "kit-cache", MountPath: "/isaac-sim/kit/cache"}, trainBin,
		},
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: TrainingJobName(s.Name, s.ID), Namespace: s.Namespace, Labels: maps.Clone(labels)},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To[int32](0), TTLSecondsAfterFinished: ptr.To(JobTTLSeconds),
			PodReplacementPolicy: ptr.To(batchv1.Failed),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations, Finalizers: []string{PersistJobFinalizer}},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{corev1.LabelHostname: s.Node}, RuntimeClassName: ptr.To(RuntimeClassNVIDIA),
					RestartPolicy: corev1.RestartPolicyNever, EnableServiceLinks: ptr.To(false),
					AutomountServiceAccountToken: ptr.To(false), TerminationGracePeriodSeconds: ptr.To(grace),
					InitContainers: []corev1.Container{fetch, upload}, Containers: []corev1.Container{train},
					Volumes: []corev1.Volume{
						{Name: "code", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "output", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "resume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "assets-cache", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
							Path: inputCachePath(s.InputSnapshot), Type: ptr.To(corev1.HostPathDirectoryOrCreate),
						}}},
						{Name: "kit-cache", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
							Path: hostKitCache + "/" + s.GPUUUID + "/training", Type: ptr.To(corev1.HostPathDirectoryOrCreate),
						}}},
						{Name: "train-bin", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: TrainConfigMap}, DefaultMode: ptr.To[int32](0755),
						}}},
					},
				},
			},
		},
	}, nil
}

package podspec

// Метки и аннотации подов SimTakt (data-model.md).
const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedByAURA  = "aura"

	LabelKind    = "aura.dev/kind"
	LabelID      = "aura.dev/id"
	LabelName    = "aura.dev/name"
	LabelEnv     = "aura.dev/env"
	LabelOwner   = "aura.dev/owner"
	LabelClass   = "aura.dev/class"
	LabelProfile = "aura.dev/profile"

	// AnnotationGPUUUID — карта пода; из неё Downward API берёт
	// NVIDIA_VISIBLE_DEVICES, и по ней считается занятость карт.
	AnnotationGPUUUID   = "aura.dev/gpu-uuid"
	AnnotationGPUIndex  = "aura.dev/gpu-index"
	AnnotationSnapshot  = "aura.dev/snapshot-id"
	AnnotationCreatedAt = "aura.dev/created-at"
	// AnnotationAssets — префиксы ассетов пода (JSON-массив); снапшот
	// запоминает их, чтобы открыть сцену с теми же ассетами.
	AnnotationAssets = "aura.dev/assets"
)

// Значения aura.dev/kind и aura.dev/class.
const (
	KindInstance     = "instance"
	KindJob          = "job"
	KindGPUDiscovery = "gpu-discovery"

	ClassSession  = "session"
	ClassTraining = "training"
)

const RuntimeClassNVIDIA = "nvidia"

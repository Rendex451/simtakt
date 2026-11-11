// Package snapshot — снапшоты сцен инстансов: файлы в S3, метаданные в PostgreSQL.
package snapshot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/storage/s3"

	corev1 "k8s.io/api/core/v1"
)

var (
	ErrNotFound  = errors.New("snapshot not found")
	ErrInvalidID = errors.New("invalid snapshot id")
	ErrForbidden = errors.New("only the owner or an admin may delete this snapshot")
	// ErrIncompatible — снапшот сделан на другой мажорной версии Isaac Sim.
	ErrIncompatible = errors.New("incompatible snapshot version")
	ErrIncomplete   = errors.New("snapshot has an empty required file")
)

// idPattern — как в v1: id попадает в пути (/snapshots/<id>/) и в аргументы
// Kit (--/aura/snapshotId=<id>), поэтому ".", "/" и пробелы недопустимы.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const (
	// Timeout — сколько отводится на экспорт и выгрузку снапшота.
	Timeout    = 10 * time.Minute
	ScriptPath = "/workspace/scripts/scene_server.py"
	configFile = "config.json"
	sceneFile  = "scene.usd"
)

func ValidateID(sid string) error {
	if !idPattern.MatchString(sid) {
		return fmt.Errorf("%w: %q", ErrInvalidID, sid)
	}
	return nil
}

// Instances — сервис инстансов (instance.Service).
type Instances interface {
	Get(ctx context.Context, id string) (instance.Instance, error)
	Pod(id string) (*corev1.Pod, error)
	Proxy(ctx context.Context, id, method, path string, body []byte) (int, []byte, error)
}

// Executor выполняет команду в контейнере пода (k8s.Executor).
type Executor interface {
	Exec(ctx context.Context, namespace, pod, container string, cmd []string) error
}

// Store — бакет snapshots в S3 (s3.Client).
type Store interface {
	Put(ctx context.Context, bucket, key string, body io.ReadSeeker, size int64) error
	List(ctx context.Context, bucket, prefix string) ([]s3.Object, error)
	Delete(ctx context.Context, bucket, key string) error
	Head(ctx context.Context, bucket, key string) (s3.Object, error)
}

// Repo — метаданные снапшотов (repository.Snapshots).
type Repo interface {
	Create(ctx context.Context, s repository.Snapshot) error
	Get(ctx context.Context, id string) (repository.Snapshot, error)
	List(ctx context.Context) ([]repository.Snapshot, error)
	Delete(ctx context.Context, id string) error
}

// EventLog — журнал событий (repository.Events).
type EventLog interface {
	Record(ctx context.Context, e repository.Event) error
}

type Config struct {
	Namespace       string
	IsaacSimVersion string
}

// InstanceMetadata — инстанс, из которого сделан снапшот.
type InstanceMetadata struct {
	Env        string `json:"env"`
	ScriptPath string `json:"script_path"`
}

// Metadata — снапшот в API и в config.json рядом со сценой.
type Metadata struct {
	SnapshotID      string           `json:"snapshot_id"`
	Name            string           `json:"name"`
	Description     string           `json:"description"`
	CreatedAt       int64            `json:"created_at"`
	HasScene        bool             `json:"has_scene"`
	IsaacSimVersion string           `json:"isaac_sim_version"`
	Instance        InstanceMetadata `json:"instance"`
	InstanceID      string           `json:"instance_id"`
	Owner           string           `json:"owner"`
	Image           string           `json:"image"`
	Assets          []string         `json:"assets"`
	SizeBytes       int64            `json:"size_bytes"`
}

func fromRecord(r repository.Snapshot) Metadata {
	return Metadata{
		SnapshotID: r.ID, Name: r.Name, Description: r.Description, CreatedAt: r.CreatedAt.Unix(),
		HasScene: r.HasScene, IsaacSimVersion: r.IsaacVersion,
		Instance:   InstanceMetadata{Env: r.Env, ScriptPath: ScriptPath},
		InstanceID: r.InstanceID, Owner: r.Owner, Image: r.Image, Assets: nonNil(r.Assets), SizeBytes: r.SizeBytes,
	}
}

// nonNil — пустой список ассетов в JSON — [], а не null.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

type Service struct {
	instances Instances
	exec      Executor
	store     Store
	repo      Repo
	events    EventLog
	cfg       Config
	now       func() time.Time
	newID     func() string
}

func New(instances Instances, exec Executor, store Store, repo Repo, events EventLog, cfg Config) *Service {
	return &Service{
		instances: instances, exec: exec, store: store, repo: repo, events: events, cfg: cfg,
		now: time.Now, newID: randomID,
	}
}

// randomID — 12 hex-символов, как в v1.
func randomID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Create снимает снапшот инстанса: экспорт сцены в emptyDir пода, выгрузка
// каталога в S3 из контейнера sync, config.json и строка в базе. Неудачный
// экспорт даёт снапшот только с конфигурацией; неудачная выгрузка или запись
// метаданных — ошибку, и выгруженное удаляется. Операция не прерывается,
// если клиент закрыл соединение.
func (s *Service) Create(ctx context.Context, instanceID, name, description string, a instance.Actor) (Metadata, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), Timeout)
	defer cancel()

	inst, err := s.instances.Get(ctx, instanceID)
	if err != nil {
		return Metadata{}, err
	}
	pod, err := s.instances.Pod(instanceID)
	if err != nil {
		return Metadata{}, fmt.Errorf("%w: %s", instance.ErrNotRunning, instanceID)
	}

	sid := s.newID()
	prefix := sid + "/"
	hasScene := s.export(ctx, instanceID, sid)
	if hasScene {
		cmd := []string{"rclone", "move", "/snapshots/" + sid, "s3:" + s3.BucketSnapshots + "/" + sid, "--delete-empty-src-dirs"}
		if err := s.exec.Exec(ctx, s.cfg.Namespace, pod.Name, podspec.SyncContainer, cmd); err != nil {
			s.cleanup(sid)
			return Metadata{}, fmt.Errorf("failed to upload snapshot %s: %w", sid, err)
		}
		obj, err := s.store.Head(ctx, s3.BucketSnapshots, prefix+sceneFile)
		if err != nil || obj.Size <= 0 {
			s.cleanup(sid)
			return Metadata{}, fmt.Errorf("uploaded snapshot %s has no nonempty scene.usd (head error: %v)", sid, err)
		}
	}

	objs, err := s.store.List(ctx, s3.BucketSnapshots, prefix)
	if err != nil {
		s.cleanup(sid)
		return Metadata{}, err
	}
	var size int64
	for _, o := range objs {
		size += o.Size
	}

	md := Metadata{
		SnapshotID: sid, Name: name, Description: description, CreatedAt: s.now().Unix(),
		HasScene: hasScene, IsaacSimVersion: s.cfg.IsaacSimVersion,
		Instance:   InstanceMetadata{Env: inst.Env, ScriptPath: ScriptPath},
		InstanceID: instanceID, Owner: a.Username, Image: containerImage(pod), Assets: nonNil(podspec.PodAssets(pod)), SizeBytes: size,
	}
	body, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return Metadata{}, err
	}
	if err := s.store.Put(ctx, s3.BucketSnapshots, prefix+configFile, bytes.NewReader(body), int64(len(body))); err != nil {
		s.cleanup(sid)
		return Metadata{}, err
	}
	if err := s.repo.Create(ctx, repository.Snapshot{
		ID: sid, InstanceID: instanceID, Name: name, Description: description, Owner: a.Username, Env: inst.Env,
		HasScene: hasScene, IsaacVersion: md.IsaacSimVersion, Image: md.Image, Assets: podspec.PodAssets(pod),
		S3Prefix: s3.BucketSnapshots + "/" + prefix, SizeBytes: size, CreatedAt: time.Unix(md.CreatedAt, 0),
	}); err != nil {
		s.cleanup(sid)
		return Metadata{}, err
	}
	s.record(ctx, repository.Event{Kind: "snapshot", ObjectID: sid, Type: "created", Node: inst.Node, GPUUUID: inst.GPUUUID,
		Payload: map[string]any{"instance_id": instanceID, "has_scene": hasScene, "size_bytes": size}})
	slog.Info("snapshot created", slog.String("snapshot_id", sid), slog.String("instance_id", instanceID), slog.Bool("has_scene", hasScene))
	return md, nil
}

// sceneExportResponse — ответ scene_server на POST /scene/export.
type sceneExportResponse struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// export просит scene_server выгрузить сцену и сообщает, записан ли файл.
// Признак успеха — поле status в теле: scene_server отвечает 200 и на отказ
// («сцена не загружена»), так что по коду HTTP снапшот без сцены не отличить.
func (s *Service) export(ctx context.Context, instanceID, sid string) bool {
	payload, _ := json.Marshal(map[string]string{"export_path": "/snapshots/" + sid + "/" + sceneFile})
	log := slog.With(slog.String("instance_id", instanceID), slog.String("snapshot_id", sid))
	code, body, err := s.instances.Proxy(ctx, instanceID, http.MethodPost, "/scene/export", payload)
	if err != nil {
		log.Warn("scene export request failed, saving config-only snapshot", slog.Any("error", err))
		return false
	}
	if code != http.StatusOK {
		log.Warn("scene_server rejected scene export, saving config-only snapshot", slog.Int("status_code", code), slog.String("response", string(body)))
		return false
	}
	var resp sceneExportResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		log.Warn("unparsable scene export response, saving config-only snapshot", slog.String("response", string(body)), slog.Any("error", err))
		return false
	}
	if resp.Status != "ok" {
		log.Warn("scene export failed, saving config-only snapshot", slog.String("status", resp.Status), slog.String("detail", resp.Detail))
		return false
	}
	return true
}

func containerImage(p *corev1.Pod) string {
	for _, c := range p.Spec.Containers {
		if c.Name == podspec.SessionContainer {
			return c.Image
		}
	}
	return ""
}

// cleanup удаляет выгруженное для снапшота, который не создан. Контекст
// свой: исходный мог истечь, из-за чего создание и не удалось.
func (s *Service) cleanup(sid string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.deleteObjects(ctx, sid); err != nil {
		slog.Error("failed to clean up snapshot objects", slog.String("snapshot_id", sid), slog.Any("error", err))
	}
}

func (s *Service) deleteObjects(ctx context.Context, sid string) error {
	objs, err := s.store.List(ctx, s3.BucketSnapshots, sid+"/")
	if err != nil {
		return err
	}
	for _, o := range objs {
		if err := s.store.Delete(ctx, s3.BucketSnapshots, o.Key); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) record(ctx context.Context, e repository.Event) {
	if err := s.events.Record(ctx, e); err != nil {
		slog.Warn("failed to record event", slog.String("object_id", e.ObjectID), slog.String("type", e.Type), slog.Any("error", err))
	}
}

func (s *Service) List(ctx context.Context) ([]Metadata, error) {
	recs, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Metadata, 0, len(recs))
	for _, r := range recs {
		out = append(out, fromRecord(r))
	}
	return out, nil
}

// Get возвращает снапшот; невалидный id — ErrNotFound, как в v1.
func (s *Service) Get(ctx context.Context, sid string) (Metadata, error) {
	if err := ValidateID(sid); err != nil {
		return Metadata{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	r, err := s.repo.Get(ctx, sid)
	if errors.Is(err, repository.ErrSnapshotNotFound) {
		return Metadata{}, fmt.Errorf("%w: %s", ErrNotFound, sid)
	}
	if err != nil {
		return Metadata{}, err
	}
	return fromRecord(r), nil
}

// Delete удаляет файлы снапшота из S3 и его строку из базы. Удалить может
// владелец или admin; несуществующий снапшот — не ошибка, как в v1.
func (s *Service) Delete(ctx context.Context, sid string, a instance.Actor) error {
	if err := ValidateID(sid); err != nil {
		return err
	}
	r, err := s.repo.Get(ctx, sid)
	if errors.Is(err, repository.ErrSnapshotNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !a.Admin && (a.Username == "" || a.Username != r.Owner) {
		return ErrForbidden
	}
	// Сначала файлы: если их удаление прервётся, строка остаётся, и
	// повторный DELETE доведёт дело до конца.
	if err := s.deleteObjects(ctx, sid); err != nil {
		return err
	}
	if err := s.repo.Delete(ctx, sid); err != nil {
		return err
	}
	s.record(ctx, repository.Event{Kind: "snapshot", ObjectID: sid, Type: "deleted", Payload: map[string]any{"by": a.Username}})
	slog.Info("snapshot deleted", slog.String("snapshot_id", sid))
	return nil
}

// Resolver отдаёт инстансу то, что он берёт из снапшота (instance.SnapshotLookup).
type Resolver struct {
	repo    Repo
	store   Store
	version string
}

// NewResolver — version: текущая версия Isaac Sim (ISAAC_SIM_VERSION).
func NewResolver(repo Repo, store Store, version string) *Resolver {
	return &Resolver{repo: repo, store: store, version: version}
}

// Lookup находит снапшот и проверяет совместимость его версии с текущей.
func (r *Resolver) Lookup(ctx context.Context, sid string) (instance.SnapshotInfo, error) {
	if err := ValidateID(sid); err != nil {
		return instance.SnapshotInfo{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	rec, err := r.repo.Get(ctx, sid)
	if errors.Is(err, repository.ErrSnapshotNotFound) {
		return instance.SnapshotInfo{}, fmt.Errorf("%w: %s", ErrNotFound, sid)
	}
	if err != nil {
		return instance.SnapshotInfo{}, err
	}
	warn, err := CheckVersion(rec.IsaacVersion, r.version)
	if err != nil {
		return instance.SnapshotInfo{}, err
	}
	files := []string{configFile}
	if rec.HasScene {
		files = append(files, sceneFile)
	}
	for _, file := range files {
		obj, err := r.store.Head(ctx, s3.BucketSnapshots, sid+"/"+file)
		if errors.Is(err, s3.ErrNotFound) {
			return instance.SnapshotInfo{}, fmt.Errorf("%w: %s/%s is missing", ErrNotFound, sid, file)
		}
		if err != nil {
			return instance.SnapshotInfo{}, fmt.Errorf("failed to check snapshot %s/%s: %w", sid, file, err)
		}
		if obj.Size <= 0 {
			return instance.SnapshotInfo{}, fmt.Errorf("%w: %s/%s", ErrIncomplete, sid, file)
		}
	}
	return instance.SnapshotInfo{Name: rec.Name, Env: rec.Env, Assets: rec.Assets, HasScene: rec.HasScene, Warning: warn}, nil
}

// CheckVersion сравнивает версию Isaac Sim снапшота с текущей, как в v1:
// другая мажорная версия — ErrIncompatible, другая минорная — предупреждение.
func CheckVersion(snapshot, current string) (string, error) {
	if snapshot == current {
		return "", nil
	}
	sp, cp := strings.Split(snapshot, "."), strings.Split(current, ".")
	if len(sp) < 2 || len(cp) < 2 {
		return "", fmt.Errorf("%w: invalid version format (snapshot: %s, current: %s)", ErrIncompatible, snapshot, current)
	}
	if sp[0] != cp[0] {
		return "", fmt.Errorf("%w: snapshot %s is incompatible with Isaac Sim %s", ErrIncompatible, snapshot, current)
	}
	if sp[1] != cp[1] {
		return fmt.Sprintf("minor version mismatch (snapshot: %s, current: %s), graph breakage is possible", snapshot, current), nil
	}
	return "", nil
}

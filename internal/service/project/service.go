package project

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"aura-mngr/examples"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/job"
	"aura-mngr/internal/storage/s3"
)

type Records interface {
	Create(context.Context, repository.Project) error
	Get(context.Context, string) (repository.Project, error)
	List(context.Context) ([]repository.Project, error)
	AddVersion(context.Context, repository.ProjectVersion) error
	Version(context.Context, string) (repository.ProjectVersion, error)
	Versions(context.Context, string) ([]repository.ProjectVersion, error)
	CreatePlayback(context.Context, repository.Playback) error
	SavePlayback(context.Context, repository.Playback) error
	Playback(context.Context, string) (repository.Playback, error)
	Playbacks(context.Context) ([]repository.Playback, error)
}
type Store interface {
	job.Store
	Copy(context.Context, string, string, string, string, string) error
}
type Jobs interface {
	Validate(job.CreateRequest, job.Actor) error
	Create(context.Context, job.CreateRequest, job.Actor) (repository.Job, error)
	Get(context.Context, string) (repository.Job, error)
	Files(context.Context, string) ([]job.File, error)
	CheckArtifacts(context.Context, repository.Job) error
}

type Service struct {
	records Records
	store   Store
	jobs    Jobs
	image   string
}

func New(records Records, store Store, jobs Jobs, image string) *Service {
	return &Service{records: records, store: store, jobs: jobs, image: image}
}
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func (s *Service) Create(ctx context.Context, name string, a job.Actor) (repository.Project, error) {
	p := repository.Project{ID: newID(), Name: name, Owner: a.Username, CreatedAt: time.Now().UTC()}
	if !projectName.MatchString(name) {
		return p, fmt.Errorf("%w: invalid project name", job.ErrInvalid)
	}
	return p, s.records.Create(ctx, p)
}
func (s *Service) List(ctx context.Context) ([]repository.Project, error) { return s.records.List(ctx) }
func (s *Service) Versions(ctx context.Context, id string) ([]repository.ProjectVersion, error) {
	return s.records.Versions(ctx, id)
}
func (s *Service) owned(ctx context.Context, id string, a job.Actor) (repository.Project, error) {
	p, err := s.records.Get(ctx, id)
	if err != nil {
		return p, err
	}
	if p.Owner != a.Username && !a.Admin {
		return p, job.ErrForbidden
	}
	return p, nil
}
func (s *Service) Version(ctx context.Context, id, version string) (repository.ProjectVersion, error) {
	v, err := s.records.Version(ctx, version)
	if err != nil {
		return v, err
	}
	if v.ProjectID != id {
		return v, repository.ErrProjectNotFound
	}
	return v, nil
}
func (s *Service) AddVersion(ctx context.Context, id string, body []byte, code io.Reader, sha string, a job.Actor) (repository.ProjectVersion, error) {
	var v repository.ProjectVersion
	if _, err := s.owned(ctx, id, a); err != nil {
		return v, err
	}
	c := job.NewCode(s.store)
	var err error
	if code != nil {
		sha, err = c.Upload(ctx, code, sha)
	} else {
		err = c.Exists(ctx, sha)
	}
	if err != nil {
		return v, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body, err = c.File(ctx, sha, "aura.yaml", 1<<20)
		if err != nil {
			return v, err
		}
	}
	m, err := ParseManifest(body)
	if err != nil {
		return v, err
	}
	if m.Image == "" {
		m.Image = s.image
	}
	if len(m.SecretRefs) > 0 && !a.Admin {
		return v, fmt.Errorf("%w: secret_refs require admin", job.ErrForbidden)
	}
	req := request(m)
	req.Name = m.Name
	if err := s.jobs.Validate(req, a); err != nil {
		return v, err
	}
	if err := s.checkEntrypoint(ctx, sha, m.Command); err != nil {
		return v, err
	}
	v = repository.ProjectVersion{ID: newID(), ProjectID: id, CodeSHA256: sha, InputSnapshot: newID(), CreatedAt: time.Now().UTC()}
	inputs, err := s.freezeInputs(ctx, m, v.InputSnapshot)
	if err != nil {
		return v, err
	}
	v.Inputs, err = json.Marshal(inputs)
	if err != nil {
		return v, err
	}
	v.Manifest, err = json.Marshal(m)
	if err != nil {
		return v, err
	}
	if err := s.store.Put(ctx, s3.BucketCode, "projects/"+v.ID+"/aura.yaml", bytes.NewReader(v.Manifest), int64(len(v.Manifest))); err != nil {
		return v, err
	}
	// Версия публикуется после полного сохранения данных.
	return v, s.records.AddVersion(ctx, v)
}
func request(m Manifest) job.CreateRequest {
	env := map[string]string{}
	for k, v := range m.EnvVars {
		env[k] = v
	}
	env["SEED"] = fmt.Sprint(m.Seed)
	refs := map[string]job.SecretRef{}
	for k, r := range m.SecretRefs {
		refs[k] = job.SecretRef{Name: r.Name, Key: r.Key}
	}
	return job.CreateRequest{Name: m.Name, Env: "dev", Image: m.Image, Command: m.Command, EnvVars: env, Assets: m.Assets, Datasets: m.Datasets, SecretRefs: refs}
}
func (s *Service) Launch(ctx context.Context, id, version string, options job.CreateRequest, a job.Actor) (repository.Job, error) {
	if _, err := s.owned(ctx, id, a); err != nil {
		return repository.Job{}, err
	}
	v, err := s.Version(ctx, id, version)
	if err != nil {
		return repository.Job{}, err
	}
	m, err := DecodeManifest(v.Manifest)
	if err != nil {
		return repository.Job{}, err
	}
	req := request(m)
	if options.Name != "" {
		req.Name = options.Name
	}
	if options.Env != "" {
		req.Env = options.Env
	}
	req.NodeID, req.GPUID, req.ResumeFrom = options.NodeID, options.GPUID, options.ResumeFrom
	req.CodeSHA256, req.ProjectID, req.ProjectVersion, req.InputSnapshot = v.CodeSHA256, id, v.ID, v.InputSnapshot
	if req.ResumeFrom != "" {
		previous, err := s.jobs.Get(ctx, req.ResumeFrom)
		if err != nil {
			return repository.Job{}, err
		}
		if previous.ProjectID != id || previous.CodeSHA256 != v.CodeSHA256 {
			return repository.Job{}, fmt.Errorf("%w: resume requires matching project and code", job.ErrConflict)
		}
	}
	return s.jobs.Create(ctx, req, a)
}
func (s *Service) CodeURL(ctx context.Context, id, version string) (string, error) {
	v, err := s.Version(ctx, id, version)
	if err != nil {
		return "", err
	}
	u, _, err := s.store.PresignGet(ctx, s3.BucketCode, v.CodeSHA256+".tar.gz", time.Hour)
	return u, err
}

func Template() ([]byte, []byte, error) {
	manifest, err := examples.Files.ReadFile("jobs/cartpole/aura.yaml")
	if err != nil {
		return nil, nil, err
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"train.py", "aura.yaml"} {
		content, err := examples.Files.ReadFile("jobs/cartpole/" + name)
		if err != nil {
			return nil, nil, err
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content))}); err != nil {
			return nil, nil, err
		}
		if _, err := tw.Write(content); err != nil {
			return nil, nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, nil, err
	}
	return manifest, b.Bytes(), nil
}

func (s *Service) checkEntrypoint(ctx context.Context, sha string, command []string) error {
	if len(command) < 2 || command[0] != "python" {
		return nil
	}
	target := command[1]
	if strings.HasPrefix(target, "-") {
		return nil
	}
	if err := asset.ValidateKey(target); err != nil {
		return fmt.Errorf("%w: invalid Python entrypoint", job.ErrInvalid)
	}
	r, err := s.store.Get(ctx, s3.BucketCode, sha+".tar.gz")
	if err != nil {
		return err
	}
	defer r.Close()
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if path.Clean(h.Name) == target && h.Typeflag == tar.TypeReg {
			return nil
		}
	}
	return fmt.Errorf("%w: code archive is missing %s", job.ErrInvalid, target)
}

type Input struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
	ETag string `json:"etag"`
}

func (s *Service) freezeInputs(ctx context.Context, m Manifest, snapshot string) ([]Input, error) {
	objects := map[string]s3.Object{}
	for _, prefix := range append(append([]string{}, m.Assets...), m.Datasets...) {
		files, err := s.store.List(ctx, s3.BucketAssets, prefix)
		if err != nil {
			return nil, err
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("%w: %s; select a prefix from the asset catalog", asset.ErrNotFound, prefix)
		}
		for _, o := range files {
			if strings.HasSuffix(o.Key, "/") {
				continue
			}
			if err := asset.ValidateKey(o.Key); err != nil {
				return nil, err
			}
			objects[o.Key] = o
		}
	}
	for _, key := range m.RequiredFiles {
		o, err := s.store.Head(ctx, s3.BucketAssets, key)
		if errors.Is(err, s3.ErrNotFound) {
			return nil, fmt.Errorf("%w: required file %s", asset.ErrNotFound, key)
		}
		if err != nil {
			return nil, err
		}
		if o.Size <= 0 {
			return nil, fmt.Errorf("%w: required file %s is empty", job.ErrInvalid, key)
		}
		objects[key] = o
	}
	if err := s.collectDependencies(ctx, objects); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	inputs := make([]Input, 0, len(keys))
	for _, key := range keys {
		o := objects[key]
		if o.ETag == "" {
			var err error
			o, err = s.store.Head(ctx, s3.BucketAssets, key)
			if err != nil {
				return nil, err
			}
		}
		if err := s.store.Copy(ctx, s3.BucketAssets, key, s3.BucketCode, "inputs/"+snapshot+"/"+key, o.ETag); err != nil {
			return nil, err
		}
		inputs = append(inputs, Input{Key: key, Size: o.Size, ETag: o.ETag})
	}
	b, err := json.Marshal(inputs)
	if err != nil {
		return nil, err
	}
	if err := s.store.Put(ctx, s3.BucketCode, "inputs/"+snapshot+"/.aura-inputs.json", bytes.NewReader(b), int64(len(b))); err != nil {
		return nil, err
	}
	return inputs, nil
}

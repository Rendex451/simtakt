package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/auth"
	"aura-mngr/internal/service/auth/authtest"
	"aura-mngr/internal/service/project"
	"aura-mngr/internal/storage/s3"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	corev1 "k8s.io/api/core/v1"
)

type projectRecordsHTTP struct {
	project.Records
	entries map[string]repository.Project
}

func (r *projectRecordsHTTP) Create(_ context.Context, p repository.Project) error {
	r.entries[p.ID] = p
	return nil
}
func (r *projectRecordsHTTP) List(context.Context) ([]repository.Project, error) {
	out := []repository.Project{}
	for _, p := range r.entries {
		out = append(out, p)
	}
	return out, nil
}
func (r *projectRecordsHTTP) Versions(context.Context, string) ([]repository.ProjectVersion, error) {
	return []repository.ProjectVersion{}, nil
}
func (r *projectRecordsHTTP) Get(_ context.Context, id string) (repository.Project, error) {
	p, ok := r.entries[id]
	if !ok {
		return p, repository.ErrProjectNotFound
	}
	return p, nil
}
func (r *projectRecordsHTTP) Playbacks(context.Context) ([]repository.Playback, error) {
	return []repository.Playback{}, nil
}

func TestProjectHTTPAccessAndTemplate(t *testing.T) {
	ctx := context.Background()
	a, err := auth.New(ctx, authtest.NewMemUsers(), "", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	records := &projectRecordsHTTP{entries: map[string]repository.Project{}}
	projects := project.New(records, nil, nil, "lab")
	playbacks := project.NewPlayback(projects, nil, nil, "5.1.0", "sim")
	h := NewServer(Deps{Auth: a, Projects: projects, Playbacks: playbacks}).Router()
	request := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	dev, err := a.GenerateToken(&repository.User{Username: "alice", Role: auth.RoleDeveloper, Env: auth.EnvDev})
	if err != nil {
		t.Fatal(err)
	}
	prod, err := a.GenerateToken(&repository.User{Username: "bob", Role: auth.RoleDeveloper, Env: auth.EnvProd})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		token string
		want  int
	}{{"", 401}, {prod, 403}, {dev, 201}} {
		rec := request("POST", "/projects", tt.token, `{"name":"cartpole"}`)
		if rec.Code != tt.want {
			t.Fatalf("create=%d %s", rec.Code, rec.Body.String())
		}
	}
	rec := request("GET", "/projects", dev, "")
	var entries []struct {
		repository.Project
		Versions []repository.ProjectVersion `json:"versions"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &entries) != nil || len(entries) != 1 || entries[0].Owner != "alice" {
		t.Fatalf("list=%d %s", rec.Code, rec.Body.String())
	}
	rec = request("GET", "/projects/templates/cartpole", dev, "")
	var template struct {
		Manifest string `json:"manifest"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &template) != nil {
		t.Fatal(rec.Body.String())
	}
	if _, err := project.ParseManifest([]byte(template.Manifest)); err != nil {
		t.Fatal(err)
	}
	rec = request("GET", "/projects/templates/cartpole/code", dev, "")
	gz, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	names := map[string]bool{}
	for {
		head, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[head.Name] = true
	}
	if !names["train.py"] || !names["aura.yaml"] {
		t.Fatal(names)
	}
	if rec := request("GET", "/diagnostics", dev, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "ui_sha256") {
		t.Fatal(rec.Body.String())
	}
	rec = request("GET", "/ui/projects.js", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "submitPlayback") || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("project script %d", rec.Code)
	}
}

func TestContainerPreparationStages(t *testing.T) {
	waiting := containerStage("fetch", nil)
	if waiting.Status != "pending" {
		t.Fatal(waiting)
	}
	failed := containerStage("fetch", &corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}})
	if failed.Status != "failed" || failed.StartedAt == nil || failed.FinishedAt == nil {
		t.Fatal(failed)
	}
}

func (f *fakeJobs) CheckArtifacts(context.Context, repository.Job) error { return f.err }

func TestProjectVersionHTTPIntegration(t *testing.T) {
	dsn, endpoint := os.Getenv("DATABASE_TEST_DSN"), os.Getenv("S3_TEST_ENDPOINT")
	if dsn == "" || endpoint == "" {
		t.Skip("set DATABASE_TEST_DSN and S3_TEST_ENDPOINT")
	}
	ctx := context.Background()
	pool, err := repository.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := repository.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	store, err := s3.New(s3.Options{Endpoint: endpoint, AccessKey: "ak", SecretKey: "sk"})
	if err != nil {
		t.Fatal(err)
	}
	apiS3 := awss3.New(awss3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, Credentials: credentials.NewStaticCredentialsProvider("ak", "sk", "")})
	for _, bucket := range []string{s3.BucketCode, s3.BucketAssets} {
		_, _ = apiS3.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)})
	}
	records := repository.NewProjects(pool)
	jobs := &fakeJobs{}
	projects := project.New(records, store, jobs, "lab")
	playbacks := project.NewPlayback(projects, nil, nil, "5.1.0", "sim")
	authService, err := auth.New(ctx, authtest.NewMemUsers(), "", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	token, err := authService.GenerateToken(&repository.User{Username: "alice", Role: auth.RoleDeveloper, Env: auth.EnvDev})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewServer(Deps{Auth: authService, Projects: projects, Playbacks: playbacks}).Router()
	request := func(method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	rec := request("POST", "/projects", "application/json", strings.NewReader(`{"name":"cartpole"}`))
	var p repository.Project
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &p) != nil {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM project_versions WHERE project_id=$1`, p.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM projects WHERE id=$1`, p.ID)
	})
	key := "project-test-" + p.ID + "/scene.usda"
	original := "#usda 1.0\n"
	if err := store.Put(ctx, s3.BucketAssets, key, strings.NewReader(original), int64(len(original))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Delete(ctx, s3.BucketAssets, key) })
	config, code, err := project.Template()
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := project.ParseManifest(config)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Assets = []string{"project-test-" + p.ID + "/"}
	manifest.RequiredFiles = []string{key}
	manifest.Datasets = []string{}
	manifest.Seed = 123
	spec, _ := json.Marshal(manifest)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("spec", string(spec)); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("code", "code.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(code); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	rec = request("POST", "/projects/"+p.ID+"/versions", writer.FormDataContentType(), &body)
	var version repository.ProjectVersion
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &version) != nil {
		t.Fatalf("version: %d %s", rec.Code, rec.Body.String())
	}
	t.Cleanup(func() {
		objects, _ := store.List(ctx, s3.BucketCode, "inputs/"+version.InputSnapshot+"/")
		for _, o := range objects {
			_ = store.Delete(ctx, s3.BucketCode, o.Key)
		}
		_ = store.Delete(ctx, s3.BucketCode, "projects/"+version.ID+"/aura.yaml")
	})
	if err := store.Put(ctx, s3.BucketAssets, key, strings.NewReader("changed"), 7); err != nil {
		t.Fatal(err)
	}
	r, err := store.Get(ctx, s3.BucketCode, "inputs/"+version.InputSnapshot+"/"+key)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := io.ReadAll(r)
	r.Close()
	if err != nil || string(pinned) != original {
		t.Fatalf("pinned input %q %v", pinned, err)
	}
	rec = request("POST", "/projects/"+p.ID+"/versions/"+version.ID+"/jobs", "application/json", strings.NewReader(`{"name":"cartpole-run"}`))
	if rec.Code != 201 || jobs.req.ProjectVersion != version.ID || jobs.req.InputSnapshot != version.InputSnapshot || jobs.req.EnvVars["SEED"] != "123" {
		t.Fatalf("launch: %d %s %+v", rec.Code, rec.Body.String(), jobs.req)
	}
}

func TestPlaybackRouteCoexistsWithJobRoutes(t *testing.T) {
	server := newJobsHTTP(t)
	rec := server.request("POST", "/jobs/deadbeef/playbacks", server.dev, "application/json", strings.NewReader(`{}`))
	if rec.Code != 503 {
		t.Fatalf("project route middleware was bypassed: %d %s", rec.Code, rec.Body.String())
	}
	rec = server.request("GET", "/jobs/deadbeef", server.dev, "", nil)
	if rec.Code != 200 {
		t.Fatalf("job route unavailable: %d %s", rec.Code, rec.Body.String())
	}
}

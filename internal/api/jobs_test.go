package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/auth"
	"aura-mngr/internal/service/auth/authtest"
	"aura-mngr/internal/service/job"
)

type fakeJobs struct {
	req    job.CreateRequest
	actor  job.Actor
	grace  *int64
	tail   int64
	follow bool
	err    error
}

func (f *fakeJobs) Validate(job.CreateRequest, job.Actor) error { return f.err }
func (f *fakeJobs) Create(_ context.Context, r job.CreateRequest, a job.Actor) (repository.Job, error) {
	f.req = r
	f.actor = a
	return repository.Job{ID: "deadbeef", Name: r.Name, Env: "dev", Owner: a.Username, CodeSHA256: r.CodeSHA256, Node: "node-a", GPUIndex: 1, Status: "creating", CreatedAt: time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)}, f.err
}
func (f *fakeJobs) List(context.Context) ([]repository.Job, error) { return nil, f.err }
func (f *fakeJobs) Get(context.Context, string) (repository.Job, error) {
	return repository.Job{ID: "deadbeef", GPUIndex: 1, Status: "checkpointed", ArtifactsStatus: "ready", Finalized: true}, f.err
}
func (f *fakeJobs) Stop(_ context.Context, _ string, g *int64, a job.Actor) error {
	f.grace = g
	f.actor = a
	return f.err
}
func (f *fakeJobs) Delete(_ context.Context, _ string, a job.Actor) error { f.actor = a; return f.err }
func (f *fakeJobs) Logs(_ context.Context, _ string, tail int64, follow bool) (io.ReadCloser, error) {
	f.tail = tail
	f.follow = follow
	return io.NopCloser(strings.NewReader("training output\n")), f.err
}
func (f *fakeJobs) Files(context.Context, string) ([]job.File, error) { return []job.File{}, f.err }

type fakeCodes struct {
	uploaded  []byte
	existsErr error
	uploadErr error
	uploads   int
}

func (f *fakeCodes) Exists(context.Context, string) error { return f.existsErr }
func (f *fakeCodes) Upload(_ context.Context, r io.Reader, _ string) (string, error) {
	f.uploads++
	f.uploaded, _ = io.ReadAll(r)
	return strings.Repeat("a", 64), f.uploadErr
}

type jobsHTTP struct {
	h                http.Handler
	jobs             *fakeJobs
	codes            *fakeCodes
	dev, prod, admin string
}

func newJobsHTTP(t *testing.T) *jobsHTTP {
	t.Helper()
	a, err := auth.New(context.Background(), authtest.NewMemUsers(), "", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	f := &jobsHTTP{jobs: &fakeJobs{}, codes: &fakeCodes{}}
	token := func(role, env string) string {
		token, err := a.GenerateToken(&repository.User{Username: "user", Role: role, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	f.dev = token(auth.RoleDeveloper, auth.EnvDev)
	f.prod = token(auth.RoleDeveloper, auth.EnvProd)
	f.admin = token(auth.RoleAdmin, auth.EnvProd)
	f.h = NewServer(Deps{Auth: a, Jobs: f.jobs, Codes: f.codes}).Router()
	return f
}
func (f *jobsHTTP) request(method, path, token, contentType string, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}
func jobMultipart(t *testing.T, parts ...[2]string) (*bytes.Buffer, string) {
	t.Helper()
	b := new(bytes.Buffer)
	m := multipart.NewWriter(b)
	for _, p := range parts {
		var w io.Writer
		var err error
		if p[0] == "code" {
			w, err = m.CreateFormFile(p[0], "code.tar.gz")
		} else {
			w, err = m.CreateFormField(p[0])
		}
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, p[1])
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	return b, m.FormDataContentType()
}

func TestJobsMultipartAndCodeReuse(t *testing.T) {
	f := newJobsHTTP(t)
	body, ct := jobMultipart(t, [2]string{"code", "archive"}, [2]string{"spec", `{"name":"cartpole","command":["python","train.py"],"assets":["robot/"],"env_vars":{"NUM_ENVS":"32"}}`})
	w := f.request("POST", "/jobs", f.dev, ct, body)
	if w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body.String())
	}
	if string(f.codes.uploaded) != "archive" || f.jobs.req.CodeSHA256 != strings.Repeat("a", 64) || f.jobs.actor.Username != "user" {
		t.Fatal("multipart not propagated")
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["gpu_id"] != "1" || out["created_at"] != "2026-11-12T12:00:00Z" || out["job_uid"] != nil || out["command"] == nil {
		t.Fatalf("response %+v", out)
	}
	body, ct = jobMultipart(t, [2]string{"spec", `{"name":"reuse","command":["python","train.py"],"code_sha256":"` + strings.Repeat("a", 64) + `"}`})
	w = f.request("POST", "/jobs", f.admin, ct, body)
	if w.Code != 201 || f.codes.uploads != 1 || !f.jobs.actor.Admin {
		t.Fatalf("reuse %d %s", w.Code, w.Body.String())
	}
	w = f.request("GET", "/code/"+strings.Repeat("a", 64), f.dev, "", nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	f.codes.existsErr = job.ErrNotFound
	w = f.request("GET", "/code/"+strings.Repeat("a", 64), f.dev, "", nil)
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
}

func TestJobsMultipartRejectsMalformedParts(t *testing.T) {
	f := newJobsHTTP(t)
	for _, tc := range []struct {
		name   string
		parts  [][2]string
		status int
	}{
		{"missing spec", [][2]string{{"code", "x"}}, 400},
		{"duplicate spec", [][2]string{{"spec", "{}"}, {"spec", "{}"}}, 400},
		{"duplicate code", [][2]string{{"spec", "{}"}, {"code", "x"}, {"code", "x"}}, 400},
		{"unknown spec field", [][2]string{{"spec", `{"code_path":"/host"}`}}, 400},
		{"trailing JSON", [][2]string{{"spec", "{} {}"}}, 400},
		{"unknown part", [][2]string{{"spec", "{}"}, {"other", "x"}}, 400},
		{"large spec", [][2]string{{"spec", strings.Repeat(" ", maxJobSpec+1)}}, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, ct := jobMultipart(t, tc.parts...)
			w := f.request("POST", "/jobs", f.dev, ct, body)
			if w.Code != tc.status {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	if f.codes.uploads != 0 {
		t.Fatal("invalid multipart uploaded")
	}
}
func TestJobsPermissionsLogsAndMutation(t *testing.T) {
	f := newJobsHTTP(t)
	for _, path := range []string{"/jobs", "/jobs/deadbeef", "/jobs/deadbeef/files", "/jobs/deadbeef/logs", "/code/" + strings.Repeat("a", 64)} {
		if w := f.request("GET", path, "", "", nil); w.Code != 401 {
			t.Fatalf("unauthenticated %s: %d", path, w.Code)
		}
	}
	for _, tc := range []struct{ method, path string }{{"POST", "/jobs"}, {"POST", "/jobs/deadbeef/stop"}, {"DELETE", "/jobs/deadbeef"}} {
		if w := f.request(tc.method, tc.path, f.prod, "", nil); w.Code != 403 {
			t.Fatalf("prod-only mutation %s: %d", tc.path, w.Code)
		}
	}
	w := f.request("POST", "/jobs/deadbeef/stop", f.dev, "application/json", strings.NewReader(`{"grace_seconds":300}`))
	if w.Code != 202 || f.jobs.grace == nil || *f.jobs.grace != 300 {
		t.Fatalf("stop %d", w.Code)
	}
	w = f.request("DELETE", "/jobs/deadbeef", f.admin, "", nil)
	if w.Code != 202 || !f.jobs.actor.Admin {
		t.Fatal(w.Code)
	}
	w = f.request("GET", "/jobs/deadbeef/logs?tail=17&follow=true", f.prod, "", nil)
	if w.Code != 200 || w.Body.String() != "training output\n" || f.jobs.tail != 17 || !f.jobs.follow || !w.Flushed {
		t.Fatalf("logs %d %q", w.Code, w.Body.String())
	}
	for _, query := range []string{"tail=0", "tail=bad", "follow=bad"} {
		if w := f.request("GET", "/jobs/deadbeef/logs?"+query, f.dev, "", nil); w.Code != 400 {
			t.Fatalf("query %s %d", query, w.Code)
		}
	}
	w = f.request("GET", "/jobs", f.dev, "", nil)
	if w.Body.String() != `{"jobs":[]}`+"\n" {
		t.Fatal(w.Body.String())
	}
	w = f.request("GET", "/jobs/deadbeef", f.dev, "", nil)
	if !strings.Contains(w.Body.String(), `"can_resume":true`) || !strings.Contains(w.Body.String(), `"can_delete":true`) {
		t.Fatal(w.Body.String())
	}
}
func TestJobErrorsUseContractStatus(t *testing.T) {
	f := newJobsHTTP(t)
	for _, tc := range []struct {
		err    error
		status int
	}{{job.ErrNotFound, 404}, {job.ErrConflict, 409}, {job.ErrForbidden, 403}, {job.ErrInvalid, 400}, {job.ErrTooLarge, 413}, {errors.New("secret internal detail"), 500}} {
		f.jobs.err = tc.err
		w := f.request("GET", "/jobs/deadbeef", f.dev, "", nil)
		if w.Code != tc.status {
			t.Fatalf("%v -> %d", tc.err, w.Code)
		}
		if tc.status == 500 && strings.Contains(w.Body.String(), "secret") {
			t.Fatal("internal error exposed")
		}
	}
}

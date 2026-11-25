package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/storage/s3"
)

// fakeAssetStore отдаёт один уровень бакета и ссылку с ключом в пути.
type fakeAssetStore struct{}

func (fakeAssetStore) ListDir(_ context.Context, _, prefix string) ([]string, []s3.Object, error) {
	if prefix != "g1_29dof/" {
		return nil, nil, nil
	}
	return []string{"g1_29dof/meshes/"},
		[]s3.Object{{Key: "g1_29dof/g1.usd", Size: 42, LastModified: time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)}}, nil
}
func (fakeAssetStore) HasPrefix(context.Context, string, string) (bool, error) { return true, nil }
func (fakeAssetStore) PresignPut(_ context.Context, bucket, key string, _ int64, ttl time.Duration) (string, time.Time, error) {
	return "http://s3/" + bucket + "/" + key, time.Date(2026, 10, 26, 13, 0, 0, 0, time.UTC), nil
}
func (fakeAssetStore) PutStream(context.Context, string, string, io.Reader, int64) error { return nil }

func TestListAssets(t *testing.T) {
	s := newInstancesServer(t)
	code, body := s.do(t, "GET", "/assets?prefix=g1_29dof/", s.devProd, "")
	if code != http.StatusOK {
		t.Fatalf("GET /assets = %d %s", code, body)
	}
	want := `{"objects":[{"key":"g1_29dof/g1.usd","size_bytes":42,"last_modified":"2026-10-26T12:00:00Z"}],"prefix":"g1_29dof/","prefixes":["g1_29dof/meshes/"]}`
	if body != want+"\n" {
		t.Errorf("body = %s, want %s", body, want)
	}

	code, body = s.do(t, "GET", "/assets", s.dev, "")
	if code != http.StatusOK || body != `{"objects":[],"prefix":"","prefixes":[]}`+"\n" {
		t.Errorf("GET /assets (empty) = %d %s", code, body)
	}
	if code, _ := s.do(t, "GET", "/assets?prefix=g1_29dof", s.dev, ""); code != http.StatusBadRequest {
		t.Errorf("prefix without slash = %d, want 400", code)
	}
	if code, _ := s.do(t, "GET", "/assets", "", ""); code != http.StatusUnauthorized {
		t.Errorf("without token = %d, want 401", code)
	}
}

func TestCreateUpload(t *testing.T) {
	s := newInstancesServer(t)
	tests := []struct {
		name     string
		token    string
		body     string
		wantCode int
	}{
		{"developer", s.dev, `{"key":"g1_29dof/meshes/pelvis.usd","size_bytes":1048576}`, http.StatusOK},
		{"admin under nvidia/", s.admin, `{"key":"nvidia/isaac/5.1/a.usd","size_bytes":1}`, http.StatusOK},
		{"developer under nvidia/", s.dev, `{"key":"nvidia/isaac/5.1/a.usd","size_bytes":1}`, http.StatusForbidden},
		{"prod-only user", s.devProd, `{"key":"a.usd","size_bytes":1}`, http.StatusForbidden},
		{"bad key", s.dev, `{"key":"../a.usd","size_bytes":1}`, http.StatusBadRequest},
		{"too large", s.dev, `{"key":"a.usd","size_bytes":5368709121}`, http.StatusBadRequest},
		{"bad json", s.dev, `{`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, body := s.do(t, "POST", "/assets/uploads", tt.token, tt.body)
			if code != tt.wantCode {
				t.Fatalf("POST /assets/uploads = %d %s, want %d", code, body, tt.wantCode)
			}
			if code != http.StatusOK {
				return
			}
			var got map[string]string
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatal(err)
			}
			if got["url"] == "" || got["expires_at"] != "2026-10-26T13:00:00Z" {
				t.Errorf("body = %v", got)
			}
		})
	}
}

func TestWriteAsset(t *testing.T) {
	const (
		key  = "nvidia/isaac/5.1/Isaac/Robots/G1 +/g1.usd"
		body = "asset contents"
	)
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/assets/unavailable.usd" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || string(got) != body || r.ContentLength != int64(len(body)) {
			t.Errorf("S3 body = %q, size = %d, err = %v", got, r.ContentLength, err)
		}
		if r.Method != http.MethodPut || r.URL.Path != "/assets/"+key {
			t.Errorf("S3 request = %s %s", r.Method, r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=test/") {
			t.Errorf("request to S3 is missing AWS authorization")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer storage.Close()
	store, err := s3.New(s3.Options{Endpoint: storage.URL, PublicEndpoint: "https://public-s3.invalid", AccessKey: "test", SecretKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	s := newInstancesServerWithAssets(t, asset.New(store))
	for _, tt := range []struct {
		name, key, token string
		size             int64
		want             int
	}{
		{"admin uploads nested key", key, s.admin, int64(len(body)), http.StatusNoContent},
		{"developer cannot upload into nvidia", key, s.dev, int64(len(body)), http.StatusForbidden},
		{"prod cannot write", "g1.usd", s.devProd, int64(len(body)), http.StatusForbidden},
		{"requires authentication", "g1.usd", "", int64(len(body)), http.StatusUnauthorized},
		{"rejects traversal", "folder/../g1.usd", s.dev, int64(len(body)), http.StatusBadRequest},
		{"rejects unknown length", "g1.usd", s.dev, -1, http.StatusLengthRequired},
		{"rejects oversized files", "g1.usd", s.dev, asset.MaxUploadSize + 1, http.StatusBadRequest},
		{"reports storage failure", "unavailable.usd", s.dev, int64(len(body)), http.StatusBadGateway},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/assets/upload?key="+url.QueryEscape(tt.key), io.NopCloser(strings.NewReader(body)))
			req.ContentLength = tt.size
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			rec := httptest.NewRecorder()
			s.h.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Errorf("PUT /assets/upload = %d %s, want %d", rec.Code, rec.Body.String(), tt.want)
			}
		})
	}
}

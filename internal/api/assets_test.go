package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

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

package asset

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"aura-mngr/internal/storage/s3"
)

type fakeStore struct {
	keys      []string
	err       error
	presigned struct {
		bucket, key string
		size        int64
		ttl         time.Duration
	}
}

func (f *fakeStore) ListDir(_ context.Context, bucket, prefix string) ([]string, []s3.Object, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	seen := map[string]bool{}
	prefixes := []string{}
	objs := []s3.Object{}
	for _, k := range f.keys {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		if dir, _, nested := strings.Cut(rest, "/"); nested {
			if !seen[dir] {
				seen[dir] = true
				prefixes = append(prefixes, prefix+dir+"/")
			}
			continue
		}
		objs = append(objs, s3.Object{Key: k})
	}
	return prefixes, objs, nil
}

func (f *fakeStore) HasPrefix(_ context.Context, bucket, prefix string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	for _, k := range f.keys {
		if strings.HasPrefix(k, prefix) {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeStore) PresignPut(_ context.Context, bucket, key string, size int64, ttl time.Duration) (string, time.Time, error) {
	f.presigned.bucket, f.presigned.key, f.presigned.size, f.presigned.ttl = bucket, key, size, ttl
	return "http://s3/" + bucket + "/" + key, time.Unix(0, 0).Add(ttl), nil
}

func (f *fakeStore) PutStream(context.Context, string, string, io.Reader, int64) error {
	return f.err
}

func TestList(t *testing.T) {
	store := &fakeStore{keys: []string{"g1_29dof/g1.usd", "g1_29dof/meshes/pelvis.usd", "warehouse/w.usd"}}
	svc := New(store)
	tests := []struct {
		prefix       string
		wantPrefixes []string
		wantObjects  []string
		wantErr      error
	}{
		{"", []string{"g1_29dof/", "warehouse/"}, nil, nil},
		{"g1_29dof/", []string{"g1_29dof/meshes/"}, []string{"g1_29dof/g1.usd"}, nil},
		{"missing/", nil, nil, nil},
		{"g1_29dof", nil, nil, ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.prefix, func(t *testing.T) {
			got, err := svc.List(context.Background(), tt.prefix)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if strings.Join(got.Prefixes, ",") != strings.Join(tt.wantPrefixes, ",") {
				t.Errorf("prefixes = %v, want %v", got.Prefixes, tt.wantPrefixes)
			}
			var keys []string
			for _, o := range got.Objects {
				keys = append(keys, o.Key)
			}
			if strings.Join(keys, ",") != strings.Join(tt.wantObjects, ",") {
				t.Errorf("objects = %v, want %v", keys, tt.wantObjects)
			}
		})
	}
}

func TestUpload(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		size    int64
		admin   bool
		wantErr error
	}{
		{"ok", "g1_29dof/meshes/pelvis.usd", 1 << 20, false, nil},
		{"max size", "big.bin", MaxUploadSize, false, nil},
		{"too large", "big.bin", MaxUploadSize + 1, false, ErrInvalid},
		{"zero size", "a.usd", 0, false, ErrInvalid},
		{"empty key", "", 1, false, ErrInvalid},
		{"leading slash", "/a.usd", 1, false, ErrInvalid},
		{"trailing slash", "g1_29dof/", 1, false, ErrInvalid},
		{"double slash", "g1_29dof//a.usd", 1, false, ErrInvalid},
		{"dot dot", "g1_29dof/../a.usd", 1, false, ErrInvalid},
		{"dot", "./a.usd", 1, false, ErrInvalid},
		{"too long", strings.Repeat("a", 1025), 1, false, ErrInvalid},
		{"nvidia by developer", "nvidia/isaac/5.1/a.usd", 1, false, ErrForbidden},
		{"nvidia by admin", "nvidia/isaac/5.1/a.usd", 1, true, nil},
		{"nvidia-like name", "nvidia_robots/a.usd", 1, false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			got, err := New(store).Upload(context.Background(), tt.key, tt.size, tt.admin)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				if store.presigned.key != "" {
					t.Error("presigned a rejected upload")
				}
				return
			}
			p := store.presigned
			if p.bucket != s3.BucketAssets || p.key != tt.key || p.size != tt.size || p.ttl != UploadTTL {
				t.Errorf("presigned %+v, want assets/%s size %d ttl %v", p, tt.key, tt.size, UploadTTL)
			}
			if got.URL == "" || got.ExpiresAt.IsZero() {
				t.Errorf("upload = %+v", got)
			}
		})
	}
}

func TestCheckPrefixes(t *testing.T) {
	store := &fakeStore{keys: []string{"g1_29dof/g1.usd", "nvidia/isaac/5.1/Isaac/Robots/a.usd"}}
	svc := New(store)
	tests := []struct {
		name     string
		prefixes []string
		wantErr  error
		wantText string
	}{
		{"none", nil, nil, ""},
		{"existing", []string{"g1_29dof/", "nvidia/isaac/5.1/"}, nil, ""},
		{"missing", []string{"g1_29dof/", "no-such-prefix/"}, ErrNotFound, "no-such-prefix/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := svc.CheckPrefixes(context.Background(), tt.prefixes)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), tt.wantText) {
				t.Errorf("err = %v, want it to name %s", err, tt.wantText)
			}
		})
	}

	store.err = errors.New("s3 is down")
	if err := svc.CheckPrefixes(context.Background(), []string{"g1_29dof/"}); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want the store error", err)
	}
}

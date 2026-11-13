package job

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"aura-mngr/internal/storage/s3"
)

type memoryStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
	err     error
}

func newStore() *memoryStore { return &memoryStore{objects: map[string][]byte{}} }
func (m *memoryStore) Head(_ context.Context, bucket, key string) (s3.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return s3.Object{}, m.err
	}
	b, ok := m.objects[bucket+"/"+key]
	if !ok {
		return s3.Object{}, s3.ErrNotFound
	}
	return s3.Object{Key: key, Size: int64(len(b))}, nil
}
func (m *memoryStore) Get(_ context.Context, bucket, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	b, ok := m.objects[bucket+"/"+key]
	if !ok {
		return nil, s3.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(b))), nil
}
func (m *memoryStore) Put(_ context.Context, bucket, key string, body io.ReadSeeker, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.objects[bucket+"/"+key] = b
	m.puts++
	return nil
}
func (m *memoryStore) List(_ context.Context, bucket, prefix string) ([]s3.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	var out []s3.Object
	for key, b := range m.objects {
		if strings.HasPrefix(key, bucket+"/"+prefix) {
			out = append(out, s3.Object{Key: strings.TrimPrefix(key, bucket+"/"), Size: int64(len(b))})
		}
	}
	return out, nil
}
func (m *memoryStore) PresignGet(_ context.Context, bucket, key string, _ time.Duration) (string, time.Time, error) {
	return "http://public-s3/" + bucket + "/" + key, time.Now().Add(time.Hour), nil
}

func archive(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, h := range headers {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func validArchive(t *testing.T) []byte {
	return archive(t, tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0755}, tar.Header{Name: "./train.py", Typeflag: tar.TypeReg, Size: 3, Mode: 0644})
}

func TestCodeUploadDeduplicatesAndChecksHash(t *testing.T) {
	store := newStore()
	c := NewCode(store)
	body := validArchive(t)
	want := fmt.Sprintf("%x", sha256.Sum256(body))
	ctx := context.Background()
	for range 2 {
		got, err := c.Upload(ctx, bytes.NewReader(body), want)
		if err != nil || got != want {
			t.Fatalf("upload %q %v", got, err)
		}
	}
	if store.puts != 1 {
		t.Fatalf("puts = %d", store.puts)
	}
	if _, err := c.Upload(ctx, bytes.NewReader(body), strings.Repeat("a", 64)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("hash mismatch: %v", err)
	}
	if err := c.Exists(ctx, strings.Repeat("b", 64)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	store.err = errors.New("S3 unavailable")
	if err := c.Exists(ctx, want); errors.Is(err, ErrNotFound) || err == nil {
		t.Fatalf("outage masked: %v", err)
	}
}

func TestCodeRejectsUnsafeArchive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers []tar.Header
	}{
		{"parent", []tar.Header{{Name: "../outside.py", Typeflag: tar.TypeReg}}},
		{"absolute", []tar.Header{{Name: "/etc/passwd", Typeflag: tar.TypeReg}}},
		{"symlink", []tar.Header{{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/tmp"}}},
		{"hardlink", []tar.Header{{Name: "link", Typeflag: tar.TypeLink, Linkname: "train.py"}}},
		{"fifo", []tar.Header{{Name: "pipe", Typeflag: tar.TypeFifo}}},
		{"duplicate", []tar.Header{{Name: "./train.py", Typeflag: tar.TypeReg}, {Name: "train.py", Typeflag: tar.TypeReg}}},
		{"parent file", []tar.Header{{Name: "code/train.py", Typeflag: tar.TypeReg}, {Name: "code", Typeflag: tar.TypeReg}}},
		{"empty", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newStore()
			_, err := NewCode(store).Upload(context.Background(), bytes.NewReader(archive(t, tc.headers...)), "")
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("unsafe archive: %v", err)
			}
			if store.puts != 0 {
				t.Fatal("invalid archive uploaded")
			}
		})
	}
	body := validArchive(t)
	body[len(body)-5] ^= 0xff
	if err := validateArchive(bytes.NewReader(body)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("gzip CRC: %v", err)
	}
	if err := validateArchive(strings.NewReader("not gzip")); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }
func TestCodeCompressedSizeLimit(t *testing.T) {
	store := newStore()
	_, err := NewCode(store).Upload(context.Background(), io.LimitReader(zeros{}, MaxCodeSize+1), "")
	if !errors.Is(err, ErrTooLarge) || store.puts != 0 {
		t.Fatalf("size limit: %v, puts %d", err, store.puts)
	}
}

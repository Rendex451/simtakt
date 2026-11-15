package job

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"aura-mngr/internal/storage/s3"
)

const (
	MaxCodeSize         = int64(100 << 20)
	MaxExpandedCodeSize = int64(1 << 30)
	MaxArchiveEntries   = 10000
)

var (
	ErrInvalid   = errors.New("invalid job request")
	ErrTooLarge  = errors.New("code archive exceeds limit")
	ErrNotFound  = errors.New("job data not found")
	ErrForbidden = errors.New("forbidden: only the owner or admin may change this job")
	ErrConflict  = errors.New("job operation conflicts with its state")
	hashPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	idPattern    = regexp.MustCompile(`^[0-9a-f]{8}$`)
)

type Store interface {
	Head(context.Context, string, string) (s3.Object, error)
	Get(context.Context, string, string) (io.ReadCloser, error)
	Put(context.Context, string, string, io.ReadSeeker, int64) error
	List(context.Context, string, string) ([]s3.Object, error)
	PresignGet(context.Context, string, string, time.Duration) (string, time.Time, error)
}

type Code struct{ store Store }

func NewCode(store Store) *Code { return &Code{store: store} }

func (c *Code) Exists(ctx context.Context, sha string) error {
	if !hashPattern.MatchString(sha) {
		return fmt.Errorf("%w: code_sha256 must be 64 lowercase hex characters", ErrInvalid)
	}
	o, err := c.store.Head(ctx, s3.BucketCode, sha+".tar.gz")
	if errors.Is(err, s3.ErrNotFound) {
		return fmt.Errorf("%w: code %s", ErrNotFound, sha)
	}
	if err != nil {
		return err
	}
	if o.Size <= 0 {
		return fmt.Errorf("%w: empty code archive", ErrConflict)
	}
	return nil
}

// Upload проверяет архив до записи в S3; временный файл удаляется при любом исходе.
func (c *Code) Upload(ctx context.Context, src io.Reader, expected string) (string, error) {
	if expected != "" && !hashPattern.MatchString(expected) {
		return "", fmt.Errorf("%w: invalid code_sha256", ErrInvalid)
	}
	f, err := os.CreateTemp("", "aura-code-*.tar.gz")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(src, MaxCodeSize+1))
	if err != nil {
		return "", err
	}
	if n > MaxCodeSize {
		return "", ErrTooLarge
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if expected != "" && expected != sha {
		return "", fmt.Errorf("%w: code_sha256 mismatch", ErrInvalid)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := validateArchive(f); err != nil {
		return "", err
	}
	if err := c.Exists(ctx, sha); err == nil {
		return sha, nil
	} else if !errors.Is(err, ErrNotFound) {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := c.store.Put(ctx, s3.BucketCode, sha+".tar.gz", f, n); err != nil {
		return "", err
	}
	return sha, nil
}

func validateArchive(src io.Reader) error {
	bad := func(err error) error { return fmt.Errorf("%w: invalid tar.gz: %v", ErrInvalid, err) }
	gz, err := gzip.NewReader(src)
	if err != nil {
		return bad(err)
	}
	defer gz.Close()
	limited := &io.LimitedReader{R: gz, N: MaxExpandedCodeSize + 1}
	tr := tar.NewReader(limited)
	entries := map[string]bool{}
	files := 0
	for count := 0; ; count++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if limited.N <= 0 {
				return ErrTooLarge
			}
			return bad(err)
		}
		if count >= MaxArchiveEntries || h.Size > MaxExpandedCodeSize {
			return ErrTooLarge
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
			return bad(errors.New("only regular files and directories are allowed"))
		}
		name := strings.TrimSuffix(h.Name, "/")
		if strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
			return bad(errors.New("unsafe path"))
		}
		for _, p := range strings.Split(name, "/") {
			if p == ".." {
				return bad(errors.New("parent path is forbidden"))
			}
		}
		name = path.Clean(name)
		if name == "." && h.Typeflag == tar.TypeDir {
			continue
		}
		if name == "." || name == "" {
			return bad(errors.New("empty file path"))
		}
		if _, ok := entries[name]; ok {
			return bad(fmt.Errorf("duplicate path %s", name))
		}
		entries[name] = h.Typeflag == tar.TypeDir
		if h.Typeflag == tar.TypeReg {
			files++
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return bad(err)
		}
		if limited.N <= 0 {
			return ErrTooLarge
		}
	}
	// Дочитываем gzip, чтобы проверить CRC и ограничить данные после конца tar.
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return bad(err)
	}
	if limited.N <= 0 {
		return ErrTooLarge
	}
	if files == 0 {
		return bad(errors.New("archive contains no files"))
	}
	for name := range entries {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if dir, ok := entries[parent]; ok && !dir {
				return bad(fmt.Errorf("file is used as directory: %s", parent))
			}
		}
	}
	return nil
}

// File читает ограниченный файл из проверенного архива без распаковки на диск.
func (c *Code) File(ctx context.Context, sha, name string, limit int64) ([]byte, error) {
	if err := c.Exists(ctx, sha); err != nil {
		return nil, err
	}
	r, err := c.store.Get(ctx, s3.BucketCode, sha+".tar.gz")
	if err != nil {
		return nil, err
	}
	defer r.Close()
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: code archive is missing %s", ErrNotFound, name)
		}
		if err != nil {
			return nil, err
		}
		if path.Clean(h.Name) != name || h.Typeflag != tar.TypeReg {
			continue
		}
		if h.Size > limit {
			return nil, ErrTooLarge
		}
		b, err := io.ReadAll(io.LimitReader(tr, limit+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > limit {
			return nil, ErrTooLarge
		}
		return b, nil
	}
}

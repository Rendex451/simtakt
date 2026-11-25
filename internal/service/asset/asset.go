// Package asset — список и загрузка ассетов в S3.
package asset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"aura-mngr/internal/storage/s3"
)

var (
	ErrInvalid  = errors.New("invalid asset request")
	ErrNotFound = errors.New("asset prefix not found")
	// ErrForbidden — ключ под NVIDIAPrefix загружает только admin.
	ErrForbidden = errors.New("forbidden: only admin may upload under " + NVIDIAPrefix)
)

const (
	// NVIDIAPrefix — копия ассетов NVIDIA (FR-046).
	NVIDIAPrefix = "nvidia/"
	// UploadTTL — срок действия ссылки на загрузку.
	UploadTTL = time.Hour
	// MaxUploadSize — предел одного PUT в S3.
	MaxUploadSize = 5 << 30
	maxKeyLen     = 1024
)

// Store — бакет assets в S3 (s3.Client).
type Store interface {
	ListDir(ctx context.Context, bucket, prefix string) ([]string, []s3.Object, error)
	HasPrefix(ctx context.Context, bucket, prefix string) (bool, error)
	PresignPut(ctx context.Context, bucket, key string, size int64, ttl time.Duration) (string, time.Time, error)
	PutStream(ctx context.Context, bucket, key string, body io.Reader, size int64) error
}

type Service struct {
	store Store
}

func New(store Store) *Service {
	return &Service{store: store}
}

// Listing — один уровень бакета под префиксом.
type Listing struct {
	Prefix   string
	Prefixes []string
	Objects  []s3.Object
}

// Upload — ссылка на загрузку одного объекта.
type Upload struct {
	URL       string
	ExpiresAt time.Time
}

func (s *Service) List(ctx context.Context, prefix string) (Listing, error) {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		return Listing{}, fmt.Errorf("%w: prefix must be empty or end with /", ErrInvalid)
	}
	prefixes, objs, err := s.store.ListDir(ctx, s3.BucketAssets, prefix)
	if err != nil {
		return Listing{}, err
	}
	return Listing{Prefix: prefix, Prefixes: prefixes, Objects: objs}, nil
}

func (s *Service) Upload(ctx context.Context, key string, size int64, admin bool) (Upload, error) {
	if err := validateUpload(key, size, admin); err != nil {
		return Upload{}, err
	}
	url, exp, err := s.store.PresignPut(ctx, s3.BucketAssets, key, size, UploadTTL)
	if err != nil {
		return Upload{}, err
	}
	return Upload{URL: url, ExpiresAt: exp}, nil
}

// Write загружает тело запроса в бакет ассетов.
func (s *Service) Write(ctx context.Context, key string, body io.Reader, size int64, admin bool) error {
	if err := validateUpload(key, size, admin); err != nil {
		return err
	}
	return s.store.PutStream(ctx, s3.BucketAssets, key, body, size)
}

func validateUpload(key string, size int64, admin bool) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	if size < 1 || size > MaxUploadSize {
		return fmt.Errorf("%w: size_bytes must be between 1 and %d", ErrInvalid, int64(MaxUploadSize))
	}
	if strings.HasPrefix(key, NVIDIAPrefix) && !admin {
		return ErrForbidden
	}
	return nil
}

// CheckPrefixes проверяет, что под каждым префиксом есть объекты: для rclone
// пустой префикс не ошибка, и под стартовал бы без ассетов.
func (s *Service) CheckPrefixes(ctx context.Context, prefixes []string) error {
	for _, p := range prefixes {
		ok, err := s.store.HasPrefix(ctx, s3.BucketAssets, p)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrNotFound, p)
		}
	}
	return nil
}

// ValidateKey проверяет ключ объекта бакета assets.
func ValidateKey(key string) error {
	switch {
	case key == "":
		return fmt.Errorf("%w: key is required", ErrInvalid)
	case len(key) > maxKeyLen:
		return fmt.Errorf("%w: key is longer than %d bytes", ErrInvalid, maxKeyLen)
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: key %q has an empty, . or .. segment", ErrInvalid, key)
		}
	}
	return nil
}

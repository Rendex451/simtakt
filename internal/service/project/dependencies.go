package project

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/job"
	"aura-mngr/internal/storage/s3"
)

var usdReference = regexp.MustCompile(`@([^@\r\n]+)@`)

// collectDependencies включает относительные ссылки текстовых USD в закрепляемые входы.
// Бинарные слои проверяются USD-резолвером внутри Isaac Sim при подготовке playback.
func (s *Service) collectDependencies(ctx context.Context, objects map[string]s3.Object) error {
	pending := make([]string, 0, len(objects))
	for key := range objects {
		pending = append(pending, key)
	}
	for len(pending) > 0 {
		key := pending[0]
		pending = pending[1:]
		if !strings.HasSuffix(key, ".usd") && !strings.HasSuffix(key, ".usda") {
			continue
		}
		if objects[key].Size > 4<<20 {
			continue
		}
		b, err := readObject(ctx, s.store, s3.BucketAssets, key, 4<<20)
		if err != nil {
			return err
		}
		if !utf8.Valid(b) || !strings.HasPrefix(strings.TrimSpace(string(b)), "#usda") {
			continue
		}
		for _, match := range usdReference.FindAllStringSubmatch(string(b), -1) {
			ref := match[1]
			dependency := path.Clean(path.Join(path.Dir(key), ref))
			if strings.HasPrefix(ref, "/data/assets/") {
				dependency = strings.TrimPrefix(ref, "/data/assets/")
			}
			if strings.Contains(ref, "://") || strings.HasPrefix(dependency, "../") || strings.HasPrefix(dependency, "/") {
				return fmt.Errorf("%w: %s references unsupported external asset %s", job.ErrInvalid, key, ref)
			}
			if _, ok := objects[dependency]; ok {
				continue
			}
			if err := asset.ValidateKey(dependency); err != nil {
				return err
			}
			o, err := s.store.Head(ctx, s3.BucketAssets, dependency)
			if err != nil {
				return fmt.Errorf("%w: %s references missing dependency %s: %v", asset.ErrNotFound, key, dependency, err)
			}
			if len(objects) >= 10000 {
				return fmt.Errorf("%w: input manifest exceeds 10000 files", job.ErrInvalid)
			}
			objects[dependency] = o
			pending = append(pending, dependency)
		}
	}
	return nil
}

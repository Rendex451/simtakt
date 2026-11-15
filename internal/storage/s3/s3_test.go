package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

func TestNew_requiresEndpoint(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New without endpoint = nil error")
	}
}

// Presign не обращается к сети: ссылку можно проверить без хранилища.
func TestPresign_usesPublicEndpoint(t *testing.T) {
	tests := []struct {
		name     string
		opts     Options
		wantHost string
	}{
		{"public endpoint", Options{Endpoint: "http://seaweedfs-s3.aura:8333", PublicEndpoint: "http://100.120.128.103:30333"}, "100.120.128.103:30333"},
		{"falls back to endpoint", Options{Endpoint: "http://seaweedfs-s3.aura:8333"}, "seaweedfs-s3.aura:8333"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.AccessKey, tt.opts.SecretKey = "ak", "sk"
			c, err := New(tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			presignPut := func(ctx context.Context, bucket, key string, ttl time.Duration) (string, time.Time, error) {
				return c.PresignPut(ctx, bucket, key, 1024, ttl)
			}
			for _, presign := range []func(context.Context, string, string, time.Duration) (string, time.Time, error){presignPut, c.PresignGet} {
				raw, exp, err := presign(context.Background(), BucketAssets, "g1_29dof/pelvis.usd", 15*time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				u, err := url.Parse(raw)
				if err != nil {
					t.Fatal(err)
				}
				if u.Host != tt.wantHost {
					t.Errorf("host = %q, want %q", u.Host, tt.wantHost)
				}
				if u.Path != "/assets/g1_29dof/pelvis.usd" {
					t.Errorf("path = %q, want path-style /assets/g1_29dof/pelvis.usd", u.Path)
				}
				if got := u.Query().Get("X-Amz-Expires"); got != "900" {
					t.Errorf("X-Amz-Expires = %q, want 900", got)
				}
				if d := time.Until(exp); d < 14*time.Minute || d > 15*time.Minute {
					t.Errorf("expires in %v, want ~15m", d)
				}
			}
		})
	}
}

// TestRoundTrip работает с настоящим S3-совместимым хранилищем, например
// SeaweedFS: docker run -p 8333:8333 chrislusf/seaweedfs server -s3.
func TestWorkloadBucketsWritable(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("set S3_TEST_ENDPOINT to run S3 tests")
	}
	ak, sk := os.Getenv("S3_TEST_ACCESS_KEY"), os.Getenv("S3_TEST_SECRET_KEY")
	if ak == "" {
		ak, sk = "any", "any"
	}
	c, err := New(Options{Endpoint: endpoint, AccessKey: ak, SecretKey: sk})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := fmt.Sprintf("write-probe-%d/data.bin", time.Now().UnixNano())
	// Проверяется запись данных во все collection, не только наличие бакетов
	// или запись маленького config.json. TCP readiness и HEAD бакета этого не гарантируют.
	body := bytes.Repeat([]byte("aura-storage-probe\n"), 1<<16)
	for _, bucket := range []string{BucketAssets, BucketSnapshots, BucketCode, BucketRuns} {
		t.Run(bucket, func(t *testing.T) {
			if _, err := c.api.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
				apiErr, ok := errors.AsType[smithy.APIError](err)
				if !ok || apiErr.ErrorCode() != "BucketAlreadyOwnedByYou" {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _ = c.Delete(ctx, bucket, key) })
			if err := c.Put(ctx, bucket, key, bytes.NewReader(body), int64(len(body))); err != nil {
				t.Fatal(err)
			}
			r, err := c.Get(ctx, bucket, key)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, body) {
				t.Fatalf("stored data mismatch: %v", err)
			}
		})
	}
}

func TestRoundTrip(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("set S3_TEST_ENDPOINT to run S3 tests")
	}
	ctx := context.Background()
	ak, sk := os.Getenv("S3_TEST_ACCESS_KEY"), os.Getenv("S3_TEST_SECRET_KEY")
	if ak == "" {
		ak, sk = "any", "any"
	}
	c, err := New(Options{Endpoint: endpoint, AccessKey: ak, SecretKey: sk})
	if err != nil {
		t.Fatal(err)
	}
	bucket := fmt.Sprintf("aura-test-%d", time.Now().UnixNano())
	if _, err := c.api.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}

	if err := c.CheckBuckets(ctx, bucket); err != nil {
		t.Errorf("CheckBuckets(existing) = %v", err)
	}
	if err := c.CheckBuckets(ctx, bucket, bucket+"-absent"); err == nil || !strings.Contains(err.Error(), bucket+"-absent") {
		t.Errorf("CheckBuckets(absent) = %v, want an error naming the bucket", err)
	}

	body := []byte("#usda 1.0\n")
	if err := c.Put(ctx, bucket, "scene/a.usda", bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(ctx, bucket, "other/b.usda", bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}

	head, err := c.Head(ctx, bucket, "scene/a.usda")
	if err != nil || head.Size != int64(len(body)) {
		t.Errorf("Head = %+v, %v; want size %d", head, err, len(body))
	}
	if _, err := c.Head(ctx, bucket, "scene/missing.usda"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head on missing object error = %v, want ErrNotFound", err)
	}

	r, err := c.Get(ctx, bucket, "scene/a.usda")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if !bytes.Equal(got, body) {
		t.Errorf("Get = %q, want %q", got, body)
	}
	if _, err := c.Get(ctx, bucket, "scene/missing.usda"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get on missing object error = %v, want ErrNotFound", err)
	}

	objs, err := c.List(ctx, bucket, "scene/")
	if err != nil || len(objs) != 1 || objs[0].Key != "scene/a.usda" {
		t.Errorf("List(scene/) = %+v, %v; want only scene/a.usda", objs, err)
	}

	if err := c.Put(ctx, bucket, "scene/meshes/m.usd", bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	prefixes, objs, err := c.ListDir(ctx, bucket, "scene/")
	if err != nil || len(prefixes) != 1 || prefixes[0] != "scene/meshes/" || len(objs) != 1 || objs[0].Key != "scene/a.usda" {
		t.Errorf("ListDir(scene/) = %v, %+v, %v; want [scene/meshes/] and scene/a.usda", prefixes, objs, err)
	}
	prefixes, objs, err = c.ListDir(ctx, bucket, "")
	if err != nil || len(prefixes) != 2 || len(objs) != 0 {
		t.Errorf("ListDir(root) = %v, %+v, %v; want [other/ scene/] and no objects", prefixes, objs, err)
	}
	for prefix, want := range map[string]bool{"scene/": true, "scene/meshes/": true, "missing/": false} {
		if got, err := c.HasPrefix(ctx, bucket, prefix); err != nil || got != want {
			t.Errorf("HasPrefix(%s) = %v, %v; want %v", prefix, got, err, want)
		}
	}

	// Presigned PUT загружает объект без учётных данных клиента; размер
	// входит в подпись, и тело другого размера отклоняется. SeaweedFS без
	// учётных записей подписи не проверяет, поэтому отказ ожидается только
	// при заданных S3_TEST_ACCESS_KEY и S3_TEST_SECRET_KEY.
	putURL, _, err := c.PresignPut(ctx, bucket, "upload/c.usda", int64(len("uploaded")), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	uploads := []struct {
		body string
		want bool
	}{{"uploaded", true}}
	if os.Getenv("S3_TEST_ACCESS_KEY") != "" {
		uploads = append([]struct {
			body string
			want bool
		}{{"uploaded, but longer", false}}, uploads...)
	}
	for _, u := range uploads {
		body, want := u.body, u.want
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, putURL, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if ok := resp.StatusCode == http.StatusOK; ok != want {
			t.Errorf("presigned PUT of %d bytes: status %d, want success %v", len(body), resp.StatusCode, want)
		}
	}
	getURL, _, err := c.PresignGet(ctx, bucket, "upload/c.usda", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(getURL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "uploaded" {
		t.Errorf("presigned GET = %q, want %q", got, "uploaded")
	}

	for _, k := range []string{"scene/a.usda", "scene/meshes/m.usd", "other/b.usda", "upload/c.usda"} {
		if err := c.Delete(ctx, bucket, k); err != nil {
			t.Error(err)
		}
	}
	_, _ = c.api.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: aws.String(bucket)})
}

func TestConditionalInputCopy(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("set S3_TEST_ENDPOINT to run S3 tests")
	}
	ctx := context.Background()
	c, err := New(Options{Endpoint: endpoint, AccessKey: "ak", SecretKey: "sk"})
	if err != nil {
		t.Fatal(err)
	}
	bucket := fmt.Sprintf("aura-copy-%d", time.Now().UnixNano())
	if _, err := c.api.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, key := range []string{"asset.usda", "pinned.usda", "stale.usda"} {
			_ = c.Delete(ctx, bucket, key)
		}
		_, _ = c.api.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: aws.String(bucket)})
	})
	if err := c.Put(ctx, bucket, "asset.usda", strings.NewReader("first"), 5); err != nil {
		t.Fatal(err)
	}
	source, err := c.Head(ctx, bucket, "asset.usda")
	if err != nil {
		t.Fatal(err)
	}
	if source.ETag == "" {
		t.Fatal("missing ETag")
	}
	if err := c.Copy(ctx, bucket, "asset.usda", bucket, "pinned.usda", source.ETag); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(ctx, bucket, "asset.usda", strings.NewReader("other"), 5); err != nil {
		t.Fatal(err)
	}
	if err := c.Copy(ctx, bucket, "asset.usda", bucket, "stale.usda", source.ETag); err == nil {
		t.Fatal("stale source ETag was accepted")
	}
	r, err := c.Get(ctx, bucket, "pinned.usda")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil || string(b) != "first" {
		t.Fatalf("%q %v", b, err)
	}
}

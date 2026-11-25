// Package s3 — тонкая обёртка над S3 API. Пакет не зависит от SeaweedFS:
// подходит любое S3-совместимое хранилище с адресацией path-style.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// Бакеты SimTakt (data-model.md).
const (
	BucketAssets    = "assets"
	BucketSnapshots = "snapshots"
	BucketCode      = "code"
	BucketRuns      = "runs"
)

// ErrNotFound — объекта нет.
var ErrNotFound = errors.New("object not found")

type Options struct {
	// Endpoint — адрес S3 для менеджера, например http://seaweedfs-s3.aura:8333.
	Endpoint string
	// PublicEndpoint — адрес S3, по которому presigned-ссылки открывают
	// пользователи. Подпись включает хост, поэтому ссылка строится сразу на
	// него. Пустой — тот же, что Endpoint.
	PublicEndpoint string
	AccessKey      string
	SecretKey      string
	// Region нужен только подписи; SeaweedFS его не проверяет.
	Region string
}

type Object struct {
	ETag         string
	Key          string
	Size         int64
	LastModified time.Time
}

type Client struct {
	api     *awss3.Client
	presign *awss3.PresignClient
}

func newAPI(endpoint string, o Options) *awss3.Client {
	region := o.Region
	if region == "" {
		region = "us-east-1"
	}
	return awss3.New(awss3.Options{
		Region:       region,
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider(o.AccessKey, o.SecretKey, ""),
		UsePathStyle: true,
		// Контрольные суммы — только там, где их требует API: не все
		// S3-совместимые хранилища принимают заголовки CRC по умолчанию.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

func New(o Options) (*Client, error) {
	if o.Endpoint == "" {
		return nil, errors.New("s3 endpoint is required")
	}
	public := o.PublicEndpoint
	if public == "" {
		public = o.Endpoint
	}
	return &Client{
		api:     newAPI(o.Endpoint, o),
		presign: awss3.NewPresignClient(newAPI(public, o)),
	}, nil
}

func isNotFound(err error) bool {
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchKey":
			return true
		}
	}
	return false
}

// CheckBuckets проверяет, что бакеты существуют и доступны.
func (c *Client) CheckBuckets(ctx context.Context, buckets ...string) error {
	var errs []error
	for _, b := range buckets {
		if _, err := c.api.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: aws.String(b)}); err != nil {
			errs = append(errs, fmt.Errorf("bucket %s: %w", b, err))
		}
	}
	return errors.Join(errs...)
}

// Put записывает объект. body — ReadSeeker: по HTTP без TLS подпись
// считает хэш тела, для этого его нужно прочитать дважды.
func (c *Client) Put(ctx context.Context, bucket, key string, body io.ReadSeeker, size int64) error {
	return c.put(ctx, bucket, key, body, size)
}

// PutStream записывает тело известного размера за один проход.
func (c *Client) PutStream(ctx context.Context, bucket, key string, body io.Reader, size int64) error {
	return c.put(ctx, bucket, key, body, size, func(o *awss3.Options) {
		o.APIOptions = append(o.APIOptions, v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)
		o.Retryer = aws.NopRetryer{}
	})
}

func (c *Client) put(ctx context.Context, bucket, key string, body io.Reader, size int64, opts ...func(*awss3.Options)) error {
	_, err := c.api.PutObject(ctx, &awss3.PutObjectInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
	}, opts...)
	if err != nil {
		return fmt.Errorf("failed to put s3://%s/%s: %w", bucket, key, err)
	}
	return nil
}

// Get открывает объект на чтение; закрывает вызывающий.
func (c *Client) Get(ctx context.Context, bucket, key string) (io.ReadCloser, error) {
	out, err := c.api.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: s3://%s/%s", ErrNotFound, bucket, key)
		}
		return nil, fmt.Errorf("failed to get s3://%s/%s: %w", bucket, key, err)
	}
	return out.Body, nil
}

// Head возвращает метаданные объекта или ErrNotFound.
func (c *Client) Head(ctx context.Context, bucket, key string) (Object, error) {
	out, err := c.api.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return Object{}, fmt.Errorf("%w: s3://%s/%s", ErrNotFound, bucket, key)
		}
		return Object{}, fmt.Errorf("failed to head s3://%s/%s: %w", bucket, key, err)
	}
	return Object{ETag: aws.ToString(out.ETag), Key: key, Size: aws.ToInt64(out.ContentLength), LastModified: aws.ToTime(out.LastModified)}, nil
}

// List возвращает все объекты под префиксом.
func (c *Client) List(ctx context.Context, bucket, prefix string) ([]Object, error) {
	var objs []Object
	p := awss3.NewListObjectsV2Paginator(c.api, &awss3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list s3://%s/%s: %w", bucket, prefix, err)
		}
		for _, o := range page.Contents {
			objs = append(objs, Object{
				ETag:         aws.ToString(o.ETag),
				Key:          aws.ToString(o.Key),
				Size:         aws.ToInt64(o.Size),
				LastModified: aws.ToTime(o.LastModified),
			})
		}
	}
	return objs, nil
}

// ListDir возвращает один уровень под префиксом, как содержимое папки:
// вложенные префиксы (с "/" на конце) и объекты непосредственно под ним.
func (c *Client) ListDir(ctx context.Context, bucket, prefix string) ([]string, []Object, error) {
	prefixes := []string{}
	objs := []Object{}
	p := awss3.NewListObjectsV2Paginator(c.api, &awss3.ListObjectsV2Input{
		Bucket:    aws.String(bucket),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String("/"),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list s3://%s/%s: %w", bucket, prefix, err)
		}
		for _, cp := range page.CommonPrefixes {
			prefixes = append(prefixes, aws.ToString(cp.Prefix))
		}
		for _, o := range page.Contents {
			objs = append(objs, Object{
				ETag:         aws.ToString(o.ETag),
				Key:          aws.ToString(o.Key),
				Size:         aws.ToInt64(o.Size),
				LastModified: aws.ToTime(o.LastModified),
			})
		}
	}
	return prefixes, objs, nil
}

// HasPrefix сообщает, есть ли под префиксом хотя бы один объект.
func (c *Client) HasPrefix(ctx context.Context, bucket, prefix string) (bool, error) {
	out, err := c.api.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
		Bucket:  aws.String(bucket),
		Prefix:  aws.String(prefix),
		MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return false, fmt.Errorf("failed to list s3://%s/%s: %w", bucket, prefix, err)
	}
	return len(out.Contents) > 0, nil
}

// Delete удаляет объект; отсутствие объекта не ошибка.
func (c *Client) Delete(ctx context.Context, bucket, key string) error {
	if _, err := c.api.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
		return fmt.Errorf("failed to delete s3://%s/%s: %w", bucket, key, err)
	}
	return nil
}

// PresignPut — ссылка для загрузки объекта напрямую в S3, на PublicEndpoint.
// Размер входит в подпись: по ссылке загружается тело ровно size байт.
func (c *Client) PresignPut(ctx context.Context, bucket, key string, size int64, ttl time.Duration) (string, time.Time, error) {
	req, err := c.presign.PresignPutObject(ctx,
		&awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ContentLength: aws.Int64(size)},
		awss3.WithPresignExpires(ttl))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to presign put s3://%s/%s: %w", bucket, key, err)
	}
	return req.URL, time.Now().Add(ttl), nil
}

// PresignGet — ссылка для скачивания объекта напрямую из S3, на PublicEndpoint.
func (c *Client) PresignGet(ctx context.Context, bucket, key string, ttl time.Duration) (string, time.Time, error) {
	req, err := c.presign.PresignGetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)},
		awss3.WithPresignExpires(ttl))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to presign get s3://%s/%s: %w", bucket, key, err)
	}
	return req.URL, time.Now().Add(ttl), nil
}

// Copy сохраняет объект с проверкой исходного ETag в отдельном ключе.
func (c *Client) Copy(ctx context.Context, bucket, key, destinationBucket, destinationKey, etag string) error {
	if etag == "" {
		return errors.New("source ETag is required")
	}
	_, err := c.api.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String(destinationBucket), Key: aws.String(destinationKey), CopySource: aws.String(url.PathEscape(bucket + "/" + key)), CopySourceIfMatch: aws.String(etag)})
	if err != nil {
		return fmt.Errorf("copy s3://%s/%s: %w", bucket, key, err)
	}
	return nil
}

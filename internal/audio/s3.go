package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

type S3Config struct {
	Endpoint  string
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	// Prefix goes before every key, e.g. "prod/". Empty or ending in "/".
	Prefix    string
	PathStyle bool
}

type S3 struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
	prefix  string
}

func NewS3(cfg S3Config) *S3 {
	client := s3.New(s3.Options{
		Region:       cfg.Region,
		BaseEndpoint: aws.String(cfg.Endpoint),
		UsePathStyle: cfg.PathStyle,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		// Non-AWS providers reject the CRC32 headers the SDK adds by default,
		// and those headers would also end up in presigned URLs.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &S3{
		client:  client,
		presign: s3.NewPresignClient(client),
		bucket:  cfg.Bucket,
		prefix:  cfg.Prefix,
	}
}

func (s *S3) key(k string) *string { return aws.String(s.prefix + k) }

func (s *S3) CreateUpload(ctx context.Context, key, contentType string) (string, error) {
	in := &s3.CreateMultipartUploadInput{Bucket: &s.bucket, Key: s.key(key)}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	out, err := s.client.CreateMultipartUpload(ctx, in)
	if err != nil {
		return "", fmt.Errorf("create multipart upload: %w", mapErr(err))
	}
	return aws.ToString(out.UploadId), nil
}

func (s *S3) PresignPart(ctx context.Context, key, uploadID string, number int32, ttl time.Duration) (string, error) {
	req, err := s.presign.PresignUploadPart(ctx, &s3.UploadPartInput{
		Bucket:     &s.bucket,
		Key:        s.key(key),
		UploadId:   &uploadID,
		PartNumber: aws.Int32(number),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("presign part: %w", err)
	}
	return req.URL, nil
}

func (s *S3) ListParts(ctx context.Context, key, uploadID string) ([]Part, error) {
	pager := s3.NewListPartsPaginator(s.client, &s3.ListPartsInput{
		Bucket: &s.bucket, Key: s.key(key), UploadId: &uploadID,
	})
	var parts []Part
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list parts: %w", mapErr(err))
		}
		for _, p := range page.Parts {
			parts = append(parts, Part{Number: aws.ToInt32(p.PartNumber), ETag: aws.ToString(p.ETag), Size: aws.ToInt64(p.Size)})
		}
	}
	return parts, nil
}

func (s *S3) CompleteUpload(ctx context.Context, key, uploadID string, parts []Part) error {
	sorted := append([]Part(nil), parts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Number < sorted[j].Number })
	completed := make([]types.CompletedPart, len(sorted))
	for i, p := range sorted {
		completed[i] = types.CompletedPart{PartNumber: aws.Int32(p.Number), ETag: aws.String(p.ETag)}
	}
	_, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          &s.bucket,
		Key:             s.key(key),
		UploadId:        &uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})
	if err != nil {
		return fmt.Errorf("complete multipart upload: %w", mapErr(err))
	}
	return nil
}

func (s *S3) AbortUpload(ctx context.Context, key, uploadID string) error {
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: &s.bucket, Key: s.key(key), UploadId: &uploadID,
	})
	if err != nil {
		return fmt.Errorf("abort multipart upload: %w", mapErr(err))
	}
	return nil
}

func (s *S3) Size(ctx context.Context, key string) (int64, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: s.key(key)})
	if err != nil {
		return 0, fmt.Errorf("head object: %w", mapErr(err))
	}
	return aws.ToInt64(out.ContentLength), nil
}

func (s *S3) PresignGet(ctx context.Context, key string, ttl time.Duration, filename, contentType string) (string, error) {
	in := &s3.GetObjectInput{Bucket: &s.bucket, Key: s.key(key)}
	if contentType != "" {
		in.ResponseContentType = aws.String(contentType)
	}
	if filename != "" {
		in.ResponseContentDisposition = aws.String("inline; filename*=UTF-8''" + url.PathEscape(filename))
	}
	req, err := s.presign.PresignGetObject(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("presign get: %w", err)
	}
	return req.URL, nil
}

// Put streams r into one object. The size is unknown up front, so the SDK's
// uploader cuts it into parts; it stops and aborts as soon as r passes limit.
func (s *S3) Put(ctx context.Context, key string, r io.Reader, limit int64, contentType string) (int64, error) {
	lr := &limitedReader{r: r, limit: limit}
	up := manager.NewUploader(s.client, func(u *manager.Uploader) {
		u.PartSize = 16 << 20
		u.Concurrency = 2
	})
	in := &s3.PutObjectInput{Bucket: &s.bucket, Key: s.key(key), Body: lr}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	if _, err := up.Upload(ctx, in); err != nil {
		if lr.exceeded {
			return lr.n, ErrTooLarge
		}
		return lr.n, fmt.Errorf("put object: %w", mapErr(err))
	}
	return lr.n, nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: s.key(key)})
	if err != nil {
		return fmt.Errorf("delete object: %w", mapErr(err))
	}
	return nil
}

func (s *S3) Ping(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.bucket})
	if err != nil {
		return fmt.Errorf("head bucket: %w", err)
	}
	return nil
}

// limitedReader fails the read once more than limit bytes have gone through.
type limitedReader struct {
	r        io.Reader
	limit    int64
	n        int64
	exceeded bool
}

func (l *limitedReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > l.limit {
		l.exceeded = true
		return n, ErrTooLarge
	}
	return n, err
}

func mapErr(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return fmt.Errorf("%w: %v", ErrNotFound, err)
		case "NoSuchUpload":
			return fmt.Errorf("%w: %v", ErrNoUpload, err)
		}
	}
	return err
}

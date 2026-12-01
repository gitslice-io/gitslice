package r2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"gitslice.io/gitslice/internal/storage"
)

// Config configures an S3-compatible object store (AWS S3, Cloudflare R2,
// MinIO, Ceph, or GCS S3-interop).
type Config struct {
	Endpoint        string // optional custom S3 endpoint (e.g. R2, MinIO, Ceph); empty uses standard AWS S3
	Region          string // e.g. "us-east-1" or "auto"
	Bucket          string
	Prefix          string // optional key prefix, joined with "/" (no leading/trailing slash needed)
	AccessKeyID     string // optional; omit with SecretAccessKey to use AWS default credential chain (IRSA / IAM role)
	SecretAccessKey string
	SessionToken    string
	UsePathStyle    bool
}

type Store struct {
	client *s3.Client
	bucket string
	prefix string
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// ConfigFromEnv reads generic S3_* env vars first, falling back to R2_* for
// backwards compatibility: S3_ENDPOINT/R2_ENDPOINT, S3_REGION/R2_REGION/AWS_REGION,
// S3_BUCKET/R2_BUCKET, S3_PREFIX/R2_PREFIX, S3_ACCESS_KEY_ID/R2_ACCESS_KEY_ID,
// S3_SECRET_ACCESS_KEY/R2_SECRET_ACCESS_KEY, S3_SESSION_TOKEN, and
// S3_USE_PATH_STYLE/R2_USE_PATH_STYLE.
func ConfigFromEnv() Config {
	usePathStyle, _ := strconv.ParseBool(firstEnv("S3_USE_PATH_STYLE", "R2_USE_PATH_STYLE"))
	return Config{
		Endpoint:        firstEnv("S3_ENDPOINT", "R2_ENDPOINT"),
		Region:          firstEnv("S3_REGION", "R2_REGION", "AWS_REGION"),
		Bucket:          firstEnv("S3_BUCKET", "R2_BUCKET"),
		Prefix:          firstEnv("S3_PREFIX", "R2_PREFIX"),
		AccessKeyID:     firstEnv("S3_ACCESS_KEY_ID", "R2_ACCESS_KEY_ID"),
		SecretAccessKey: firstEnv("S3_SECRET_ACCESS_KEY", "R2_SECRET_ACCESS_KEY"),
		SessionToken:    firstEnv("S3_SESSION_TOKEN"),
		UsePathStyle:    usePathStyle,
	}
}

func New(cfg Config) (*Store, error) {
	cfg.Endpoint = strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	cfg.Region = strings.TrimSpace(cfg.Region)
	cfg.Bucket = strings.TrimSpace(cfg.Bucket)
	cfg.AccessKeyID = strings.TrimSpace(cfg.AccessKeyID)
	cfg.SecretAccessKey = strings.TrimSpace(cfg.SecretAccessKey)
	cfg.SessionToken = strings.TrimSpace(cfg.SessionToken)

	if cfg.Bucket == "" {
		return nil, fmt.Errorf("s3/r2 bucket is required")
	}
	hasKey := cfg.AccessKeyID != ""
	hasSecret := cfg.SecretAccessKey != ""
	if hasKey != hasSecret {
		return nil, fmt.Errorf("both access key id and secret access key must be set, or omit both to use ambient AWS credentials")
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 256
	transport.MaxIdleConnsPerHost = 128
	transport.IdleConnTimeout = 90 * time.Second
	httpClient := &http.Client{Transport: transport}

	var awsCfg aws.Config
	if hasKey && hasSecret {
		region := cfg.Region
		if region == "" {
			if cfg.Endpoint != "" {
				region = "auto"
			} else {
				return nil, fmt.Errorf("s3 region is required when endpoint is unset")
			}
		}
		awsCfg = aws.Config{
			Region:      region,
			Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken),
			HTTPClient:  httpClient,
		}
	} else {
		// Ambient AWS credential chain: IRSA (AWS_WEB_IDENTITY_TOKEN_FILE),
		// EKS Pod Identity, EC2/ECS instance roles, shared config, or AWS_* env vars.
		loadOpts := []func(*awsconfig.LoadOptions) error{
			awsconfig.WithHTTPClient(httpClient),
		}
		if cfg.Region != "" {
			loadOpts = append(loadOpts, awsconfig.WithRegion(cfg.Region))
		}
		loaded, err := awsconfig.LoadDefaultConfig(context.Background(), loadOpts...)
		if err != nil {
			return nil, fmt.Errorf("load aws default config: %w", err)
		}
		if loaded.Region == "" {
			if cfg.Endpoint != "" {
				loaded.Region = "auto"
			} else {
				return nil, fmt.Errorf("s3 region is required when endpoint is unset")
			}
		}
		awsCfg = loaded
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.UsePathStyle
	})

	return &Store{
		client: client,
		bucket: cfg.Bucket,
		prefix: cfg.Prefix,
	}, nil
}

func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if r == nil {
		return fmt.Errorf("object reader is required")
	}
	objectKey, err := resolveObjectKey(s.prefix, key)
	if err != nil {
		return err
	}
	// R2 requires an explicit Content-Length on PutObject and rejects chunked
	// uploads with HTTP 411 (MissingContentLength). When the caller provides an
	// io.ReadSeeker (such as a staged *os.File or *bytes.Reader), determine its
	// byte length via Seek and stream it directly without a duplicate heap copy.
	if rs, ok := r.(io.ReadSeeker); ok {
		if size, ok := seekableRemainingSize(rs); ok {
			_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
				Bucket:        aws.String(s.bucket),
				Key:           aws.String(objectKey),
				Body:          rs,
				ContentLength: aws.Int64(size),
			})
			return err
		}
	}
	buf, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(objectKey),
		Body:          bytes.NewReader(buf),
		ContentLength: aws.Int64(int64(len(buf))),
	})
	return err
}

// Copy performs a server-side S3 CopyObject within the bucket so staged objects
// can be promoted without re-downloading and re-uploading their payload.
func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	dstObjectKey, err := resolveObjectKey(s.prefix, dstKey)
	if err != nil {
		return err
	}
	srcObjectKey, err := resolveObjectKey(s.prefix, srcKey)
	if err != nil {
		return err
	}
	if dstObjectKey == srcObjectKey {
		return nil
	}
	_, err = s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(s.bucket),
		Key:        aws.String(dstObjectKey),
		CopySource: aws.String(encodeCopySource(s.bucket, srcObjectKey)),
	})
	if err != nil {
		if isNotFound(err) {
			return fmt.Errorf("%w: %w", storage.ErrNotFound, err)
		}
		return err
	}
	return nil
}

func seekableRemainingSize(rs io.ReadSeeker) (int64, bool) {
	cur, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, false
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, false
	}
	if _, err := rs.Seek(cur, io.SeekStart); err != nil {
		return 0, false
	}
	if end < cur {
		return 0, false
	}
	return end - cur, true
}

func encodeCopySource(bucket, key string) string {
	parts := strings.Split(key, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return url.PathEscape(bucket) + "/" + strings.Join(parts, "/")
}

func (s *Store) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	objectKey, err := resolveObjectKey(s.prefix, key)
	if err != nil {
		return nil, err
	}
	byteRange, err := rangeHeader(offset, length)
	if err != nil {
		return nil, err
	}
	input := &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(objectKey),
	}
	if byteRange != "" {
		input.Range = aws.String(byteRange)
	}
	out, err := s.client.GetObject(ctx, input)
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: %w", storage.ErrNotFound, err)
		}
		return nil, err
	}
	return out.Body, nil
}

func (s *Store) Delete(ctx context.Context, key string) error {
	objectKey, err := resolveObjectKey(s.prefix, key)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(objectKey),
	})
	if isNotFound(err) {
		return nil
	}
	return err
}

func resolveObjectKey(prefix, key string) (string, error) {
	cleaned, err := cleanKey(key)
	if err != nil {
		return "", err
	}
	return strings.TrimLeft(path.Join(prefix, cleaned), "/"), nil
}

func cleanKey(key string) (string, error) {
	cleaned := filepath.Clean(strings.TrimPrefix(key, "/"))
	if cleaned == "." || strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("invalid object key %q", cleaned)
	}
	return filepath.ToSlash(cleaned), nil
}

func rangeHeader(offset, length int64) (string, error) {
	if offset < 0 {
		offset = 0
	}
	if offset == 0 && length <= 0 {
		return "", nil
	}
	if length <= 0 {
		return fmt.Sprintf("bytes=%d-", offset), nil
	}
	if offset > math.MaxInt64-length {
		return "", fmt.Errorf("invalid object range offset %d length %d", offset, length)
	}
	return fmt.Sprintf("bytes=%d-%d", offset, offset+length-1), nil
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return true
	}
	var notFound *types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	return false
}

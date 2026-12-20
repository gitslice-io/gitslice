package r2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"gitslice.io/gitslice/server/storage"
)

const (
	// S3/R2 require every multipart part except the last to be at least 5 MiB.
	// 8 MiB parts x 10,000 max parts support single objects up to ~80 GiB while
	// bounding peak heap memory per active upload to ~(concurrency+1) * 8 MiB.
	defaultMultipartPartBytes   int64 = 8 << 20
	defaultMultipartConcurrency       = 4
	maxMultipartParts                 = 10000
	abortMultipartTimeout             = 15 * time.Second
	maxDeleteBatchSize                = 1000
	defaultPresignTTL                 = 5 * time.Minute
)

var (
	_ storage.ObjectLister      = (*Store)(nil)
	_ storage.ConditionalPutter = (*Store)(nil)
)

// Config configures an S3-compatible object store (AWS S3, Cloudflare R2,
// MinIO, Ceph, or GCS S3-interop).
type Config struct {
	Endpoint             string // optional custom S3 endpoint (e.g. R2, MinIO, Ceph); empty uses standard AWS S3
	Region               string // e.g. "us-east-1" or "auto"
	Bucket               string
	Prefix               string // optional key prefix, joined with "/" (no leading/trailing slash needed)
	AccessKeyID          string // optional; omit with SecretAccessKey to use AWS default credential chain (IRSA / IAM role)
	SecretAccessKey      string
	SessionToken         string
	UsePathStyle         bool
	MultipartPartBytes   int64 // optional override (defaults to 8 MiB)
	MultipartConcurrency int   // optional override (defaults to 4)
}

type Store struct {
	client               *s3.Client
	presign              *s3.PresignClient
	bucket               string
	prefix               string
	multipartPartBytes   int64
	multipartConcurrency int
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
		// Keep default checksum headers off unless required by the operation and
		// strip Accept-Encoding before SigV4 signing so S3-compatible providers
		// behind edge proxies (e.g. Google Cloud Storage S3-interop via GFE,
		// which rewrites Accept-Encoding to "identity,gzip(gfe)") validate
		// signatures cleanly.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			if _, ok := stack.Finalize.Get("Signing"); !ok {
				return nil
			}
			return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("stripAcceptEncoding", func(
				ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler,
			) (middleware.FinalizeOutput, middleware.Metadata, error) {
				if req, ok := in.Request.(*smithyhttp.Request); ok {
					req.Header.Del("Accept-Encoding")
				}
				return next.HandleFinalize(ctx, in)
			}), "Signing", middleware.Before)
		})
	})

	partBytes := cfg.MultipartPartBytes
	if partBytes <= 0 {
		partBytes = defaultMultipartPartBytes
	}
	concurrency := cfg.MultipartConcurrency
	if concurrency <= 0 {
		concurrency = defaultMultipartConcurrency
	}

	return &Store{
		client:               client,
		presign:              s3.NewPresignClient(client),
		bucket:               cfg.Bucket,
		prefix:               cfg.Prefix,
		multipartPartBytes:   partBytes,
		multipartConcurrency: concurrency,
	}, nil
}

func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	return s.put(ctx, key, r, false)
}

// PutIfAbsent writes the object only when no object already exists at key
// (using S3/R2 conditional If-None-Match: *). HTTP 412 PreconditionFailed is
// treated as a no-op nil error so immutable content-addressed writes avoid
// redundant overwrites.
func (s *Store) PutIfAbsent(ctx context.Context, key string, r io.Reader) error {
	return s.put(ctx, key, r, true)
}

func (s *Store) put(ctx context.Context, key string, r io.Reader, ifNoneMatch bool) error {
	if r == nil {
		return fmt.Errorf("object reader is required")
	}
	objectKey, err := resolveObjectKey(s.prefix, key)
	if err != nil {
		return err
	}
	partSize := s.multipartPartBytes
	if partSize <= 0 {
		partSize = defaultMultipartPartBytes
	}

	// R2/S3 require an explicit Content-Length on PutObject and reject chunked
	// uploads with HTTP 411 (MissingContentLength). Small seekable readers
	// upload in a single PutObject; large seekable readers stream via parallel
	// S3 multipart parts without buffering the entire object in heap memory.
	if rs, ok := r.(io.ReadSeeker); ok {
		if size, ok := seekableRemainingSize(rs); ok {
			if size <= partSize {
				input := &s3.PutObjectInput{
					Bucket:        aws.String(s.bucket),
					Key:           aws.String(objectKey),
					Body:          rs,
					ContentLength: aws.Int64(size),
				}
				if ifNoneMatch {
					input.IfNoneMatch = aws.String("*")
				}
				_, err = s.client.PutObject(ctx, input)
				if ifNoneMatch && isPreconditionFailed(err) {
					return nil
				}
				return err
			}
			return s.putMultipart(ctx, objectKey, nil, rs, ifNoneMatch)
		}
	}

	// For non-seekable streams (such as io.PipeReader from UploadBlobStream or
	// io.MultiReader from cache.Store), read at most partSize+1 bytes to decide
	// between a single PutObject (no extra round-trips for small objects) and a
	// bounded-memory streaming multipart upload.
	first, err := io.ReadAll(io.LimitReader(r, partSize+1))
	if err != nil {
		return err
	}
	if int64(len(first)) <= partSize {
		input := &s3.PutObjectInput{
			Bucket:        aws.String(s.bucket),
			Key:           aws.String(objectKey),
			Body:          bytes.NewReader(first),
			ContentLength: aws.Int64(int64(len(first))),
		}
		if ifNoneMatch {
			input.IfNoneMatch = aws.String("*")
		}
		_, err = s.client.PutObject(ctx, input)
		if ifNoneMatch && isPreconditionFailed(err) {
			return nil
		}
		return err
	}
	overflow := append([]byte(nil), first[partSize:]...)
	return s.putMultipart(ctx, objectKey, first[:partSize], io.MultiReader(bytes.NewReader(overflow), r), ifNoneMatch)
}

type multipartTask struct {
	partNum int32
	data    []byte
	buf     []byte
	pooled  bool
}

func (s *Store) putMultipart(ctx context.Context, objectKey string, firstPart []byte, r io.Reader, ifNoneMatch bool) error {
	partSize := s.multipartPartBytes
	if partSize <= 0 {
		partSize = defaultMultipartPartBytes
	}
	concurrency := s.multipartConcurrency
	if concurrency <= 0 {
		concurrency = defaultMultipartConcurrency
	}

	createOut, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(objectKey),
	})
	if err != nil {
		return fmt.Errorf("create multipart upload: %w", err)
	}
	uploadID := aws.ToString(createOut.UploadId)
	if uploadID == "" {
		return fmt.Errorf("create multipart upload: empty upload id")
	}

	uploadCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		errOnce   sync.Once
		firstErr  error
		partsMu   sync.Mutex
		completed []types.CompletedPart
	)
	setErr := func(e error) {
		if e == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = e
			cancel()
		})
	}

	// Recycle a bounded number of partSize buffers so uploading a large object
	// allocates at most (concurrency+1) * partSize bytes regardless of file size.
	bufPool := make(chan []byte, concurrency+1)
	tasks := make(chan multipartTask)

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range tasks {
				out, uploadErr := s.client.UploadPart(uploadCtx, &s3.UploadPartInput{
					Bucket:        aws.String(s.bucket),
					Key:           aws.String(objectKey),
					UploadId:      aws.String(uploadID),
					PartNumber:    aws.Int32(task.partNum),
					Body:          bytes.NewReader(task.data),
					ContentLength: aws.Int64(int64(len(task.data))),
				})
				if task.pooled {
					bufPool <- task.buf
				}
				if uploadErr != nil {
					setErr(fmt.Errorf("upload part %d: %w", task.partNum, uploadErr))
					continue
				}
				if aws.ToString(out.ETag) == "" {
					setErr(fmt.Errorf("upload part %d: empty etag", task.partNum))
					continue
				}
				partsMu.Lock()
				completed = append(completed, types.CompletedPart{
					PartNumber: aws.Int32(task.partNum),
					ETag:       out.ETag,
				})
				partsMu.Unlock()
			}
		}()
	}

	dispatch := func(task multipartTask) bool {
		select {
		case tasks <- task:
			return true
		case <-uploadCtx.Done():
			if task.pooled {
				bufPool <- task.buf
			}
			return false
		}
	}

	allocated := 0
	acquireBuf := func() ([]byte, bool) {
		select {
		case b := <-bufPool:
			return b, true
		default:
			if allocated < concurrency+1 {
				allocated++
				return make([]byte, partSize), true
			}
		}
		select {
		case b := <-bufPool:
			return b, true
		case <-uploadCtx.Done():
			return nil, false
		}
	}

	var partNum int32
	if len(firstPart) > 0 {
		partNum = 1
		dispatch(multipartTask{partNum: partNum, data: firstPart, pooled: false})
	}

	for uploadCtx.Err() == nil {
		buf, ok := acquireBuf()
		if !ok {
			break
		}
		n, readErr := io.ReadFull(r, buf)
		if n > 0 {
			partNum++
			if partNum > maxMultipartParts {
				bufPool <- buf
				setErr(fmt.Errorf("object exceeds s3 multipart limit of %d parts", maxMultipartParts))
				break
			}
			if !dispatch(multipartTask{partNum: partNum, data: buf[:n], buf: buf, pooled: true}) {
				break
			}
		} else {
			bufPool <- buf
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			break
		}
		if readErr != nil {
			setErr(readErr)
			break
		}
	}

	close(tasks)
	wg.Wait()

	if firstErr != nil {
		s.abortMultipart(ctx, objectKey, uploadID)
		return firstErr
	}
	if ctx.Err() != nil {
		s.abortMultipart(ctx, objectKey, uploadID)
		return ctx.Err()
	}
	if len(completed) == 0 {
		s.abortMultipart(ctx, objectKey, uploadID)
		return fmt.Errorf("multipart upload produced no parts")
	}

	sort.Slice(completed, func(i, j int) bool {
		return aws.ToInt32(completed[i].PartNumber) < aws.ToInt32(completed[j].PartNumber)
	})

	completeIn := &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(objectKey),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completed,
		},
	}
	if ifNoneMatch {
		completeIn.IfNoneMatch = aws.String("*")
	}
	if _, err := s.client.CompleteMultipartUpload(ctx, completeIn); err != nil {
		s.abortMultipart(ctx, objectKey, uploadID)
		if ifNoneMatch && isPreconditionFailed(err) {
			return nil
		}
		return fmt.Errorf("complete multipart upload: %w", err)
	}
	return nil
}

func (s *Store) abortMultipart(ctx context.Context, objectKey, uploadID string) {
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortMultipartTimeout)
	defer cancel()
	_, _ = s.client.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(objectKey),
		UploadId: aws.String(uploadID),
	})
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
			return wrapNotFound(err)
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
			return nil, wrapNotFound(err)
		}
		return nil, err
	}
	if byteRange == "" && out.ContentLength != nil && *out.ContentLength >= 0 {
		var modTime time.Time
		if out.LastModified != nil {
			modTime = out.LastModified.UTC()
		}
		return &statReadCloser{
			ReadCloser: out.Body,
			info: objectFileInfo{
				name:    path.Base(objectKey),
				size:    *out.ContentLength,
				modTime: modTime,
			},
		}, nil
	}
	return out.Body, nil
}

// Stat returns the byte size of key via S3 HeadObject without transferring the
// object payload.
func (s *Store) Stat(ctx context.Context, key string) (int64, error) {
	objectKey, err := resolveObjectKey(s.prefix, key)
	if err != nil {
		return 0, err
	}
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(objectKey),
	})
	if err != nil {
		if isNotFound(err) {
			return 0, wrapNotFound(err)
		}
		return 0, err
	}
	return aws.ToInt64(out.ContentLength), nil
}

type statReadCloser struct {
	io.ReadCloser
	info objectFileInfo
}

func (r *statReadCloser) Stat() (os.FileInfo, error) {
	return r.info, nil
}

type objectFileInfo struct {
	name    string
	size    int64
	modTime time.Time
}

func (fi objectFileInfo) Name() string       { return fi.name }
func (fi objectFileInfo) Size() int64        { return fi.size }
func (fi objectFileInfo) Mode() os.FileMode  { return 0o444 }
func (fi objectFileInfo) ModTime() time.Time { return fi.modTime }
func (fi objectFileInfo) IsDir() bool        { return false }
func (fi objectFileInfo) Sys() any           { return nil }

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

func (s *Store) presignClient() *s3.PresignClient {
	if s.presign != nil {
		return s.presign
	}
	return s3.NewPresignClient(s.client)
}

// PresignGet generates a short-lived SigV4 presigned GET URL for key, matching
// server.Presigner.
func (s *Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	return s.PresignGetRange(ctx, key, 0, 0, ttl)
}

// PresignGetRange generates a short-lived SigV4 presigned GET URL for key with
// an optional byte range [offset, offset+length).
func (s *Store) PresignGetRange(ctx context.Context, key string, offset, length int64, ttl time.Duration) (string, bool, error) {
	if s == nil || s.client == nil {
		return "", false, nil
	}
	objectKey, err := resolveObjectKey(s.prefix, key)
	if err != nil {
		return "", false, err
	}
	byteRange, err := rangeHeader(offset, length)
	if err != nil {
		return "", false, err
	}
	if ttl <= 0 {
		ttl = defaultPresignTTL
	}
	input := &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(objectKey),
	}
	if byteRange != "" {
		input.Range = aws.String(byteRange)
	}
	req, err := s.presignClient().PresignGetObject(ctx, input, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(req.URL) == "" {
		return "", false, nil
	}
	return req.URL, true, nil
}

// ListObjects enumerates all objects under prefix using S3 ListObjectsV2
// pagination, returning keys relative to the configured store prefix.
func (s *Store) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	fullPrefix, stripPrefix, err := resolveListPrefix(s.prefix, prefix)
	if err != nil {
		return nil, err
	}
	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucket),
	}
	if fullPrefix != "" {
		input.Prefix = aws.String(fullPrefix)
	}
	paginator := s3.NewListObjectsV2Paginator(s.client, input)
	var out []storage.ObjectInfo
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list objects %q: %w", prefix, err)
		}
		for _, obj := range page.Contents {
			k := aws.ToString(obj.Key)
			if stripPrefix != "" {
				if !strings.HasPrefix(k, stripPrefix) {
					continue
				}
				k = strings.TrimPrefix(k, stripPrefix)
			}
			if k == "" {
				continue
			}
			var lastMod time.Time
			if obj.LastModified != nil {
				lastMod = obj.LastModified.UTC()
			}
			out = append(out, storage.ObjectInfo{
				Key:          k,
				Size:         aws.ToInt64(obj.Size),
				LastModified: lastMod,
			})
		}
	}
	return out, nil
}

// DeleteBatch deletes keys in S3 DeleteObjects batches of up to 1,000 keys.
// Missing keys (NoSuchKey) are ignored; any other per-key failure returns an error.
func (s *Store) DeleteBatch(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	resolved := make([]types.ObjectIdentifier, 0, len(keys))
	for _, key := range keys {
		objectKey, err := resolveObjectKey(s.prefix, key)
		if err != nil {
			return err
		}
		if _, dup := seen[objectKey]; dup {
			continue
		}
		seen[objectKey] = struct{}{}
		resolved = append(resolved, types.ObjectIdentifier{Key: aws.String(objectKey)})
	}
	for start := 0; start < len(resolved); start += maxDeleteBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + maxDeleteBatchSize
		if end > len(resolved) {
			end = len(resolved)
		}
		out, err := s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(s.bucket),
			Delete: &types.Delete{
				Objects: resolved[start:end],
				Quiet:   aws.Bool(true),
			},
		})
		if err != nil {
			return fmt.Errorf("delete objects batch [%d:%d]: %w", start, end, err)
		}
		var failed []string
		for _, delErr := range out.Errors {
			code := aws.ToString(delErr.Code)
			if code == "NoSuchKey" || code == "NotFound" {
				continue
			}
			failed = append(failed, fmt.Sprintf("%s (%s: %s)",
				aws.ToString(delErr.Key), code, aws.ToString(delErr.Message)))
		}
		if len(failed) > 0 {
			return fmt.Errorf("delete objects batch failed for %d key(s): %s", len(failed), strings.Join(failed, "; "))
		}
	}
	return nil
}

func resolveListPrefix(storePrefix, keyPrefix string) (fullPrefix, stripPrefix string, err error) {
	base := ""
	if trimmedStore := strings.TrimSpace(storePrefix); trimmedStore != "" {
		base = strings.Trim(path.Clean("/"+trimmedStore), "/")
		if base != "" {
			stripPrefix = base + "/"
		}
	}
	raw := strings.TrimPrefix(keyPrefix, "/")
	if raw == "" {
		return stripPrefix, stripPrefix, nil
	}
	hasTrailingSlash := strings.HasSuffix(raw, "/")
	cleaned := filepath.Clean(raw)
	if cleaned == "." {
		return stripPrefix, stripPrefix, nil
	}
	if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
		return "", "", fmt.Errorf("invalid object prefix %q", keyPrefix)
	}
	cleaned = filepath.ToSlash(cleaned)
	joined := strings.TrimLeft(path.Join(base, cleaned), "/")
	if hasTrailingSlash && !strings.HasSuffix(joined, "/") {
		joined += "/"
	}
	return joined, stripPrefix, nil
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

type notFoundError struct {
	err error
}

func (e *notFoundError) Error() string {
	return fmt.Sprintf("%s: %v", storage.ErrNotFound, e.err)
}

func (e *notFoundError) Unwrap() error {
	return e.err
}

func (e *notFoundError) Is(target error) bool {
	return target == storage.ErrNotFound || target == fs.ErrNotExist
}

func wrapNotFound(err error) error {
	if err == nil {
		return nil
	}
	return &notFoundError{err: err}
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

func isPreconditionFailed(err error) bool {
	if err == nil {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "PreconditionFailed", "412":
			return true
		}
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusPreconditionFailed {
		return true
	}
	return false
}

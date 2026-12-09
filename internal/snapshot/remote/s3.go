package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// s3Store talks to Amazon S3 or an S3-compatible endpoint. Large and
// unknown-length objects are multipart uploads; each part is uploadChunk
// bytes except the last. The part buffer is reused, so memory stays bounded
// for a multi-gigabyte snapshot.
type s3Store struct {
	client *s3.Client
	bucket string
	prefix string
}

func openS3(ctx context.Context, bucket, prefix string) (Store, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, redact(fmt.Errorf("s3: load config: %w", err))
	}
	endpoint := strings.TrimSpace(os.Getenv("AWS_ENDPOINT_URL_S3"))
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("AWS_ENDPOINT_URL"))
	}
	if endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, errors.New("s3: AWS_ENDPOINT_URL must be an absolute http or https URL")
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("s3: endpoint scheme %q is not http or https", u.Scheme)
		}
	}
	if cfg.Region == "" {
		if endpoint == "" {
			return nil, errors.New("s3: AWS region is not set (set AWS_REGION or AWS_PROFILE)")
		}
		// Compatible stores (MinIO, R2, GCS interop) sign with a region but
		// accept us-east-1 when the caller did not pick one.
		cfg.Region = "us-east-1"
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint == "" {
			return
		}
		o.BaseEndpoint = aws.String(endpoint)
		// Path-style is required by MinIO, Cloudflare R2, and the GCS XML
		// interoperability endpoint. Virtual-hosted style would put the bucket
		// in the host and miss a single-host fake or gateway.
		o.UsePathStyle = true
		// Flexible checksums (aws-chunked + CRC32 trailers) are rejected by
		// most compatible stores. Send a checksum only when the operation
		// requires one.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	return &s3Store{client: client, bucket: bucket, prefix: prefix}, nil
}

func (s *s3Store) Close() error { return nil }

func (s *s3Store) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return err
	}
	body := &sizedReader{r: r, size: size}
	var putErr error
	switch {
	case size >= 0 && size < int64(uploadChunk):
		// Below one part: buffer it (the cap is uploadChunk) and send a single
		// seekable PutObject. A seekable body gets a normal content hash, so
		// compatible stores are not asked to speak aws-chunked encoding.
		putErr = s.putSingle(ctx, name, body)
	case size >= int64(uploadChunk):
		putErr = s.putMultipart(ctx, name, body)
	default:
		putErr = s.putUnknown(ctx, name, body)
	}
	return redact(putErr)
}

func (s *s3Store) putSingle(ctx context.Context, name string, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(name),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
	})
	if err != nil {
		return fmt.Errorf("s3: put %s: %w", name, err)
	}
	return nil
}

// putUnknown buffers only the first chunk. A short object is one PutObject;
// anything that fills the chunk continues as multipart with that chunk as
// part 1. S3 requires every part but the last to be at least 5 MiB, so the
// first chunk cannot be smaller when more data follows.
func (s *s3Store) putUnknown(ctx context.Context, name string, body io.Reader) error {
	buf := make([]byte, uploadChunk)
	n, err := readChunk(body, buf)
	if err != nil && err != io.EOF {
		return err
	}
	if err == io.EOF {
		return s.putSingle(ctx, name, bytes.NewReader(buf[:n]))
	}
	first := append([]byte(nil), buf[:n]...)
	return s.putMultipartFrom(ctx, name, body, first)
}

func (s *s3Store) putMultipart(ctx context.Context, name string, body io.Reader) error {
	return s.putMultipartFrom(ctx, name, body, nil)
}

func (s *s3Store) putMultipartFrom(ctx context.Context, name string, body io.Reader, first []byte) error {
	created, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(name),
	})
	if err != nil {
		return fmt.Errorf("s3: create multipart %s: %w", name, err)
	}
	uploadID := aws.ToString(created.UploadId)
	done := false
	defer func() {
		if done {
			return
		}
		// The caller's context may already be cancelled. Abort still has to
		// reach the server or the parts are left behind.
		actx := context.WithoutCancel(ctx)
		_, _ = s.client.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{
			Bucket:   aws.String(s.bucket),
			Key:      aws.String(name),
			UploadId: aws.String(uploadID),
		})
	}()

	var parts []types.CompletedPart
	var partNum int32
	send := func(p []byte) error {
		if len(p) == 0 {
			return nil
		}
		partNum++
		out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket:        aws.String(s.bucket),
			Key:           aws.String(name),
			UploadId:      aws.String(uploadID),
			PartNumber:    aws.Int32(partNum),
			Body:          bytes.NewReader(p),
			ContentLength: aws.Int64(int64(len(p))),
		})
		if err != nil {
			return fmt.Errorf("s3: upload part %d of %s: %w", partNum, name, err)
		}
		parts = append(parts, types.CompletedPart{
			ETag:       out.ETag,
			PartNumber: aws.Int32(partNum),
		})
		return nil
	}
	if len(first) > 0 {
		if err := send(first); err != nil {
			return err
		}
	}
	buf := make([]byte, uploadChunk)
	for {
		n, err := readChunk(body, buf)
		if n > 0 {
			if err := send(buf[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if partNum == 0 {
		return errors.New("s3: multipart upload had no parts")
	}
	sort.Slice(parts, func(i, j int) bool {
		return aws.ToInt32(parts[i].PartNumber) < aws.ToInt32(parts[j].PartNumber)
	})
	_, err = s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(name),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: parts,
		},
	})
	if err != nil {
		return fmt.Errorf("s3: complete multipart %s: %w", name, err)
	}
	done = true
	return nil
}

func (s *s3Store) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return nil, err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(name),
	})
	if err != nil {
		if s3Missing(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, redact(fmt.Errorf("s3: get %s: %w", name, err))
	}
	return out.Body, nil
}

func (s *s3Store) Stat(ctx context.Context, key string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return Info{}, err
	}
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(name),
	})
	if err != nil {
		if s3Missing(err) {
			return Info{}, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return Info{}, redact(fmt.Errorf("s3: stat %s: %w", name, err))
	}
	info := Info{Key: key, Size: aws.ToInt64(out.ContentLength)}
	if out.LastModified != nil {
		info.LastModified = *out.LastModified
	}
	return info, nil
}

func (s *s3Store) List(ctx context.Context, prefix string) ([]Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	full, err := listPrefix(s.prefix, prefix)
	if err != nil {
		return nil, err
	}
	var token *string
	var out []Info
	for {
		page, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(s.bucket),
			Prefix:            aws.String(full),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, redact(fmt.Errorf("s3: list: %w", err))
		}
		for _, obj := range page.Contents {
			rel, ok := stripRoot(aws.ToString(obj.Key), s.prefix)
			if !ok {
				continue
			}
			info := Info{Key: rel, Size: aws.ToInt64(obj.Size)}
			if obj.LastModified != nil {
				info.LastModified = *obj.LastModified
			}
			out = append(out, info)
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		token = page.NextContinuationToken
		if token == nil || *token == "" {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if out == nil {
		out = []Info{}
	}
	return out, nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	if _, err := s.Stat(ctx, key); err != nil {
		return err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(name),
	})
	if err != nil {
		return redact(fmt.Errorf("s3: delete %s: %w", name, err))
	}
	return nil
}

func s3Missing(err error) bool {
	var nf *types.NotFound
	var nk *types.NoSuchKey
	if errors.As(err, &nf) || errors.As(err, &nk) {
		return true
	}
	// HeadObject on some compatible stores is a bare 404 without the typed code.
	var re *smithyhttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound
}

// readChunk fills buf or stops at EOF. A short read with EOF returns that
// EOF alongside the bytes so the caller can send a final part.
func readChunk(r io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		nn, err := r.Read(buf[n:])
		n += nn
		if err == io.EOF {
			return n, io.EOF
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

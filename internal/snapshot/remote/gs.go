package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
)

// gsStore is one bucket prefix in Google Cloud Storage. Writer.ChunkSize is
// uploadChunk, so an object larger than that is a resumable upload: the
// client buffers one chunk, not the snapshot. STORAGE_EMULATOR_HOST is read
// by the storage client, which then skips Application Default Credentials.
type gsStore struct {
	client *storage.Client
	bucket string
	prefix string
}

func openGS(ctx context.Context, bucket, prefix string) (Store, error) {
	// WithDisabledClientMetrics keeps a process that only exports snapshots
	// from opening a metrics channel back to Google.
	client, err := storage.NewClient(ctx, storage.WithDisabledClientMetrics())
	if err != nil {
		return nil, redact(fmt.Errorf("gs: storage client: %w", err))
	}
	return &gsStore{client: client, bucket: bucket, prefix: prefix}, nil
}

func (s *gsStore) Close() error {
	if s.client == nil {
		return nil
	}
	err := s.client.Close()
	s.client = nil
	return err
}

func (s *gsStore) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return err
	}
	// Cancel on a size or copy failure before Close. Close is what commits a
	// resumable upload; cancelling first makes Close abort instead.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := s.client.Bucket(s.bucket).Object(name).NewWriter(ctx)
	w.ChunkSize = uploadChunk
	_, copyErr := copyStream(ctx, w, r, size)
	if copyErr != nil {
		// Cancel makes the writer's monitor close the pipe with an error,
		// which aborts the upload. Writer.Close would send a clean EOF and
		// can commit the bytes already copied.
		cancel()
		_ = s.client.Bucket(s.bucket).Object(name).Delete(context.WithoutCancel(ctx))
		return redact(fmt.Errorf("gs: put %s: %w", key, copyErr))
	}
	if err := w.Close(); err != nil {
		_ = s.client.Bucket(s.bucket).Object(name).Delete(context.WithoutCancel(ctx))
		return redact(fmt.Errorf("gs: upload %s: %w", key, err))
	}
	return nil
}

func (s *gsStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return nil, err
	}
	rc, err := s.client.Bucket(s.bucket).Object(name).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, redact(fmt.Errorf("gs: get %s: %w", key, err))
	}
	return rc, nil
}

func (s *gsStore) Stat(ctx context.Context, key string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return Info{}, err
	}
	attrs, err := s.client.Bucket(s.bucket).Object(name).Attrs(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return Info{}, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return Info{}, redact(fmt.Errorf("gs: stat %s: %w", key, err))
	}
	return Info{Key: key, Size: attrs.Size, LastModified: attrs.Updated}, nil
}

func (s *gsStore) List(ctx context.Context, prefix string) ([]Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	full, err := listPrefix(s.prefix, prefix)
	if err != nil {
		return nil, err
	}
	it := s.client.Bucket(s.bucket).Objects(ctx, &storage.Query{Prefix: full})
	var out []Info
	for {
		attrs, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, redact(fmt.Errorf("gs: list: %w", err))
		}
		rel, ok := stripRoot(attrs.Name, s.prefix)
		if !ok {
			continue
		}
		out = append(out, Info{Key: rel, Size: attrs.Size, LastModified: attrs.Updated})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if out == nil {
		out = []Info{}
	}
	return out, nil
}

func (s *gsStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := objectKey(s.prefix, key)
	if err != nil {
		return err
	}
	err = s.client.Bucket(s.bucket).Object(name).Delete(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return redact(fmt.Errorf("gs: delete %s: %w", key, err))
	}
	return nil
}

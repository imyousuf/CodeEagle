package vectorstore

import "context"

// MetadataBackfiller supports bounded legacy upgrades. MissingMetadata inspects
// at most limit chunks; SetChunkMetadata must compare the stored node text hash
// and write its sidecar in one transaction, returning false if it moved.
type MetadataBackfiller interface {
	MissingMetadata(cursor string, limit int) (keys []string, next string, err error)
	SetChunkMetadata(key string, metadata ChunkMetadata) (bool, error)
}

func (vs *Store) BackfillMetadata(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	limit = min(limit, 256)
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if err := vs.writableLocked(); err != nil {
		return 0, err
	}
	p, ok := vs.p.(MetadataBackfiller)
	if !ok {
		return 0, nil
	}
	keys, next, err := p.MissingMetadata(vs.metadataCursor, limit)
	if err != nil {
		return 0, err
	}
	added := 0
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return added, err
		}
		id, _ := parseChunkKey(key)
		n, err := vs.graphDB.GetNode(ctx, id)
		if err != nil {
			continue
		}
		hash, err := vs.nodeHashLocked(id)
		if err != nil {
			return added, err
		}
		if hash == "" || hash != textHash(vs.opts.embedText(n)) {
			continue
		}
		m := ChunkMetadata{FilePath: n.FilePath, TextHash: hash}
		written, err := p.SetChunkMetadata(key, m)
		if err != nil {
			return added, err
		}
		if written {
			vs.chunkMeta[key] = m
			added++
		}
	}
	vs.metadataCursor = next
	return added, nil
}

// Package storage is the content-addressed blob backend for chunks. Bytes live
// here (local FS or S3), never in the metadata DB — that is what keeps pushes
// lock-free: chunk writes are idempotent Puts that never touch SQLite.
package storage

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/stubbedev/xilo/internal/config"
)

// Storage stores opaque blobs by key. Keys are content-addressed
// ("chunk/ab/abcd…"), so Put is idempotent: writing the same key twice is a
// no-op with identical bytes.
type Storage interface {
	Put(ctx context.Context, key string, r io.Reader) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Has(ctx context.Context, key string) (bool, error)
	Delete(ctx context.Context, key string) error
	// LatencyBound reports whether every read pays a round trip worth hiding
	// behind prefetch: an object store, or a local root on a network
	// filesystem.
	LatencyBound() bool
}

// BulkDeleter is an optional fast path a Storage may offer: delete many keys
// in fewer round trips (S3 multi-object delete). Callers type-assert and fall
// back to per-key Delete — kept out of Storage so existing implementers and
// fakes elsewhere need no change. Like Delete, missing keys are not an error.
type BulkDeleter interface {
	DeleteMany(ctx context.Context, keys []string) error
}

type FileOpener interface {
	Open(key string) (*os.File, error)
}

// Space is a filesystem's size and the bytes still available to xilo.
type Space struct {
	Free  uint64
	Total uint64
}

// SpaceReporter is implemented by backends that sit on a filesystem whose
// free space can run out under them (local). Object stores have no such floor.
type SpaceReporter interface {
	Space() (Space, error)
}

const chunkPrefix = "chunk/"

// ChunkKey is the storage key for a chunk given its sha256 hex hash. Sharded by
// the first two hex chars so no single directory/prefix holds every chunk.
func ChunkKey(hash string) string {
	if len(hash) < 2 {
		return chunkPrefix + hash
	}
	return chunkPrefix + hash[:2] + "/" + hash
}

// New builds the Storage backend selected by cfg.Storage.Backend.
func New(cfg config.Storage) (Storage, error) {
	switch cfg.Backend {
	case "", config.BackendLocal:
		return NewLocal(cfg.Local.Root)
	case config.BackendS3:
		return NewS3(cfg.S3)
	default:
		return nil, fmt.Errorf("unknown storage backend %q (want %s|%s)", cfg.Backend, config.BackendLocal, config.BackendS3)
	}
}

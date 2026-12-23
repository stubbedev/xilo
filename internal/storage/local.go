package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Local stores blobs as files under Root. Writes are atomic (temp file +
// rename) so a crashed push never leaves a half-written chunk.
type Local struct {
	root    string
	network bool
}

func NewLocal(root string) (*Local, error) {
	if root == "" {
		return nil, errors.New("storage.local.root is required")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	network, err := onNetworkFS(root)
	if err != nil {
		return nil, fmt.Errorf("storage.local.root %s: %w", root, err)
	}
	return &Local{root: root, network: network}, nil
}

// LatencyBound is true when the root is a network mount (NFS, SMB, a FUSE
// bridge to remote storage): every chunk read is then a round trip, as it is
// against S3, and wants the same prefetch.
func (l *Local) LatencyBound() bool { return l.network }

func (l *Local) path(key string) (string, error) {
	rel := filepath.FromSlash(key)
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("storage key %q leaves the storage root", key)
	}
	return filepath.Join(l.root, rel), nil
}

func (l *Local) Put(ctx context.Context, key string, r io.Reader) error {
	dst, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return err
	}
	// fsync before rename: a power loss must never leave a truncated blob
	// behind a durable DB row — dedup would then trust the poisoned chunk
	// forever (it is never re-uploaded and never GC'd while referenced).
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dst))
}

// syncDir fsyncs a directory so a just-renamed file survives power loss.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (l *Local) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	f, err := l.Open(key)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (l *Local) Open(key string) (*os.File, error) {
	path, err := l.path(key)
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

func (l *Local) Has(ctx context.Context, key string) (bool, error) {
	path, err := l.path(key)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (l *Local) Delete(ctx context.Context, key string) error {
	path, err := l.path(key)
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// DeleteMany just loops: a local unlink is cheap, there is no batch syscall.
func (l *Local) DeleteMany(ctx context.Context, keys []string) error {
	for _, k := range keys {
		if err := l.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

func (l *Local) Space() (Space, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(l.root, &st); err != nil {
		return Space{}, fmt.Errorf("statfs %s: %w", l.root, err)
	}
	bsize := uint64(st.Bsize)
	return Space{Free: uint64(st.Bavail) * bsize, Total: uint64(st.Blocks) * bsize}, nil
}

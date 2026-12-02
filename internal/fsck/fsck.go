// Package fsck verifies stored chunk bytes against the metadata that describes
// them: the one routine behind `xilo fsck` and the server's background pass.
//
// It covers the states normal operation cannot heal. A chunk row whose blob is
// gone (a crash, disk damage, an operator, a sweep that raced a re-upload) is
// trusted by dedup forever and breaks every NAR that references it, and a blob
// whose bytes no longer hash to its address is served as data that does not
// match the NarHash its narinfo advertises.
package fsck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// ErrMissing marks a chunk whose bytes are gone. It is the only fault an
// existence check can confirm without reading the blob.
var ErrMissing = errors.New("blob missing")

// Sweep is what one pass does.
type Sweep struct {
	// Content re-hashes every blob instead of only confirming it exists. Reads
	// every byte of every backend, orders of magnitude more than the default.
	Content bool
	// Repair drops the rows of confirmed-bad chunks and the paths referencing
	// them, so a re-push re-uploads the data.
	Repair bool
	// Workers is how many chunks are probed at once (0 or 1 is serial). A local
	// filesystem gains little; an S3 or network-mounted backend is one round
	// trip per chunk and gains everything.
	Workers int
	// Batch is how many chunks are checked between pauses; 0 checks a whole
	// backend without pausing.
	Batch int
	// Pause yields between batches, so a pass over a large store leaves the
	// disk and the storage link to real traffic.
	Pause time.Duration
	// Progress is called for each bad chunk as it is found; nil is fine.
	Progress func(Bad)
}

// Bad is one chunk whose stored bytes cannot be trusted.
type Bad struct {
	Storage string
	Hash    string
	Key     string
	Cause   error // ErrMissing, or what is wrong with the content
}

// Result is what one pass found.
type Result struct {
	Checked  int // chunk rows examined
	Bad      []Bad
	Broken   []store.BrokenPath
	Repaired bool
}

// Run checks every chunk row in every backend, then every path that references
// one of them. A storage failure aborts the pass and is returned: nothing is
// repaired on a backend that is merely unreachable, because a host that is down
// for a minute must not condemn its whole chunk table.
func Run(ctx context.Context, db *store.DB, sts map[string]storage.Storage, sw Sweep) (Result, error) {
	var res Result
	var dec *zstd.Decoder
	if sw.Content {
		var err error
		if dec, err = zstd.NewReader(nil); err != nil {
			return res, err
		}
		defer dec.Close()
	}
	for _, name := range slices.Sorted(maps.Keys(sts)) {
		if err := sweepBackend(ctx, db, sts[name], name, dec, sw, &res); err != nil {
			return res, err
		}
	}

	// Paths whose chunk list references a bad or absent chunk row. Always run:
	// a path can dangle on a row that was deleted without the blob ever being
	// found missing here.
	keys := make([]string, len(res.Bad))
	for i, b := range res.Bad {
		keys[i] = b.Storage + "/" + b.Hash
	}
	broken, err := db.PathsWithMissingChunks(keys)
	if err != nil {
		return res, err
	}
	res.Broken = broken

	if !sw.Repair || len(res.Bad) == 0 && len(res.Broken) == 0 {
		return res, nil
	}
	// Paths first: nothing may reference the rows that are about to go. The
	// next push re-uploads both.
	ids := make([]int64, len(res.Broken))
	for i, p := range res.Broken {
		ids[i] = p.ID
	}
	if err := db.DeletePaths(ids); err != nil {
		return res, err
	}
	for _, name := range slices.Sorted(maps.Keys(sts)) {
		var hashes []string
		for _, b := range res.Bad {
			if b.Storage == name {
				hashes = append(hashes, b.Hash)
			}
		}
		if err := db.DeleteChunkRows(name, hashes); err != nil {
			return res, err
		}
	}
	res.Repaired = true
	return res, nil
}

// sweepBackend checks one backend's chunk rows, batch by batch.
func sweepBackend(ctx context.Context, db *store.DB, st storage.Storage, name string, dec *zstd.Decoder, sw Sweep, res *Result) error {
	chunks, err := db.AllChunks(name)
	if err != nil {
		return err
	}
	if len(chunks) == 0 {
		return nil
	}
	size := len(chunks)
	if sw.Batch > 0 {
		size = sw.Batch
	}
	for batch := range slices.Chunk(chunks, size) {
		if err := pause(ctx, sw.Pause); err != nil {
			return err
		}
		causes, err := checkBatch(ctx, st, dec, batch, sw.Workers)
		if err != nil {
			return fmt.Errorf("check chunks on %s: %w", name, err)
		}
		res.Checked += len(batch)
		for i, cause := range causes {
			if cause == nil {
				continue
			}
			bad := Bad{Storage: name, Hash: batch[i].Hash, Key: batch[i].Key, Cause: cause}
			res.Bad = append(res.Bad, bad)
			if sw.Progress != nil {
				sw.Progress(bad)
			}
		}
	}
	return nil
}

// checkBatch probes one batch of chunks, at most workers at a time, and
// returns each chunk's fault in the batch's own order (nil where the bytes are
// good). The first storage failure cancels the rest: continuing would report
// healthy chunks as missing.
func checkBatch(ctx context.Context, st storage.Storage, dec *zstd.Decoder, batch []store.ChunkRef, workers int) ([]error, error) {
	causes := make([]error, len(batch))
	sem := make(chan struct{}, max(workers, 1))
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for i, c := range batch {
		mu.Lock()
		stop := firstErr != nil
		mu.Unlock()
		if stop || ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(i int, c store.ChunkRef) {
			defer wg.Done()
			defer func() { <-sem }()
			cause, err := classify(ctx, st, dec, c)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("chunk %s: %w", c.Hash, err)
				}
				return
			}
			causes[i] = cause
		}(i, c)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return causes, nil
}

// classify says what is wrong with one chunk: ErrMissing, a corruption error,
// or nil. A storage failure is the second return and aborts the pass.
func classify(ctx context.Context, st storage.Storage, dec *zstd.Decoder, c store.ChunkRef) (cause, ioErr error) {
	ok, err := st.Has(ctx, c.Key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return ErrMissing, nil
	}
	if dec == nil {
		return nil, nil
	}
	return verifyContent(ctx, st, dec, c)
}

// verifyContent decompresses a blob and checks it hashes to the row's content
// address (chunk hashes are the sha256 hex of the raw bytes). A truncated or
// undecodable frame is corruption; a failed read is the caller's to abort on.
func verifyContent(ctx context.Context, st storage.Storage, dec *zstd.Decoder, c store.ChunkRef) (corrupt, ioErr error) {
	rc, err := st.Get(ctx, c.Key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	compressed, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return fmt.Errorf("zstd: %w", err), nil
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != c.Hash {
		return fmt.Errorf("content hash %s", got[:12]), nil
	}
	return nil, nil
}

// pause waits out one batch interval, or stops early when the pass is cancelled.
func pause(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

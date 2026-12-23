package store

import (
	"cmp"
	"context"
	"database/sql"
	"slices"

	"github.com/stubbedev/xilo/internal/storage"
)

// GC deletes stored chunks no path references. Mark-sweep over the
// content-addressed chunk store, with a grace window: only chunks created
// before graceCutoff are eligible, and `created` is re-stamped whenever the
// server promises a chunk's presence to a pusher (missing-chunks / dedup hit /
// put-path), so a chunk an in-flight push relies on is never swept.
//
// Delete order is row THEN blob: the row delete re-checks `created` in the
// same transaction, so a push that just re-stamped the chunk wins the race.
// Once the row is gone the chunk is invisible to dedup — a concurrent push
// re-uploads it — and the worst crash outcome is an orphaned blob (leaked,
// never a registered path pointing at missing data). The blobs whose rows came
// back in the meantime are spared, because the pusher that put them there found
// the row gone and wrote the bytes the sweep is about to look at; chunkGuard
// covers the pusher that has written the bytes and not yet the row.
func (db *DB) GC(ctx context.Context, st storage.Storage, storageName string, graceCutoff int64) (deleted int, freed int64, err error) {
	live, err := db.LiveChunkSet(storageName)
	if err != nil {
		return 0, 0, err
	}
	all, err := db.AllChunks(storageName)
	if err != nil {
		return 0, 0, err
	}
	byHash := map[string]ChunkRef{}
	var cand []string
	for _, c := range all {
		if live[c.Hash] || c.Created >= graceCutoff {
			continue
		}
		byHash[c.Hash] = c
		cand = append(cand, c.Hash)
	}
	for batch := range slices.Chunk(cand, gcBatchSize) {
		// One tx per batch: rows not returned were re-stamped by a
		// concurrent push since the snapshot and stay.
		gone, err := db.deleteChunkRowsIf(storageName, batch, graceCutoff)
		if err != nil {
			return deleted, freed, err
		}
		if len(gone) == 0 {
			continue
		}
		swept, err := db.sweepBlobs(ctx, st, storageName, gone, byHash)
		if err != nil {
			return deleted, freed, err
		}
		for _, h := range swept {
			freed += byHash[h].CSize
			deleted++
		}
	}
	return deleted, freed, nil
}

func (db *DB) sweepBlobs(ctx context.Context, st storage.Storage, storageName string, gone []string, byHash map[string]ChunkRef) ([]string, error) {
	claimed, done := db.chunks.sweep(storageName, gone)
	defer done()
	back, err := db.chunkRowsBack(storageName, claimed)
	if err != nil {
		return nil, err
	}
	swept := slices.DeleteFunc(claimed, func(h string) bool { return back[h] })
	if len(swept) == 0 {
		return nil, nil
	}
	keys := make([]string, len(swept))
	for i, h := range swept {
		keys[i] = byHash[h].Key
	}
	if err := deleteBlobs(ctx, st, keys); err != nil {
		return nil, err
	}
	return swept, nil
}

// gcBatchSize is how many orphan candidates one sweep batch (one write tx +
// one bulk blob delete) covers. A var so race tests can force tiny batches.
var gcBatchSize = 500

// deleteBlobs takes the backend's bulk path when it has one, else per-key.
func deleteBlobs(ctx context.Context, st storage.Storage, keys []string) error {
	if bd, ok := st.(storage.BulkDeleter); ok {
		return bd.DeleteMany(ctx, keys)
	}
	for _, k := range keys {
		if err := st.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// chunkRowsBack reports which of hashes have a chunk row again — a pusher that
// found the row already gone and re-uploaded the chunk into the same key while
// this sweep was running. Only the absence of the row, not the age of the
// candidate, is what matters here: the bytes at that key are now the pusher's.
func (db *DB) chunkRowsBack(storageName string, hashes []string) (map[string]bool, error) {
	back := map[string]bool{}
	err := db.eachBatch(hashes, func(batch []string) error {
		q := `SELECT hash FROM chunks WHERE storage=? AND hash IN (` + placeholders(len(batch)) + `)`
		return db.scanSetInto(context.Background(), back, q, append([]any{storageName}, toArgs(batch)...)...)
	})
	return back, err
}

// ChunkRef is a stored chunk's identity for GC.
type ChunkRef struct {
	Storage string
	Hash    string
	Key     string
	Size    int64
	CSize   int64
	Created int64
}

// LiveChunkSet returns every chunk hash referenced by at least one path of a
// cache living on the given storage backend.
func (db *DB) LiveChunkSet(storageName string) (map[string]bool, error) {
	rows, err := db.r.Query(`SELECT p.chunks FROM paths p JOIN caches c ON c.id = p.cache_id WHERE c.storage=?`, storageName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	live := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		for h := range seqLines(c) {
			live[h] = true
		}
	}
	return live, rows.Err()
}

// AllChunks lists every chunk stored in a backend.
func (db *DB) AllChunks(storageName string) ([]ChunkRef, error) {
	rows, err := db.r.Query(`SELECT storage, hash, storage_key, size, csize, created FROM chunks WHERE storage=?`, storageName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChunkRef
	for rows.Next() {
		var c ChunkRef
		if err := rows.Scan(&c.Storage, &c.Hash, &c.Key, &c.Size, &c.CSize, &c.Created); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// deleteChunkRowsIf removes the given chunk rows still older than the grace
// cutoff — one transaction, per-row re-check via the WHERE clause — and
// returns the hashes actually deleted (DELETE ... RETURNING). The
// transactional re-check is what closes the GC-vs-push race: a push that
// re-stamped a chunk after the sweep snapshot keeps it.
func (db *DB) deleteChunkRowsIf(storageName string, hashes []string, graceCutoff int64) ([]string, error) {
	var gone []string
	err := db.write(func(tx *sql.Tx) error {
		rows, err := tx.Query(
			`DELETE FROM chunks WHERE storage=? AND hash IN (`+placeholders(len(hashes))+`) AND created<? RETURNING hash`,
			append(append([]any{storageName}, toArgs(hashes)...), graceCutoff)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				return err
			}
			gone = append(gone, h)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return gone, nil
}

// deleteChunkRowIf is the single-row form, reporting whether it deleted.
func (db *DB) deleteChunkRowIf(storageName, hash string, graceCutoff int64) (bool, error) {
	gone, err := db.deleteChunkRowsIf(storageName, []string{hash}, graceCutoff)
	return len(gone) > 0, err
}

// Evicted counts the paths an eviction removed, per cache id.
type Evicted map[int64]int

// Total is the number of paths evicted across every cache.
func (e Evicted) Total() int {
	n := 0
	for _, c := range e {
		n += c
	}
	return n
}

// Merge adds other's counts into e.
func (e Evicted) Merge(other Evicted) {
	for id, n := range other {
		e[id] += n
	}
}

// EvictPathsOlderThan deletes path rows across all caches not accessed since
// cutoff (unix secs). Chunks orphaned by this are reclaimed on the next GC.
func (db *DB) EvictPathsOlderThan(cutoff int64) (Evicted, error) {
	return db.evict(`DELETE FROM paths WHERE accessed < ? RETURNING cache_id`, cutoff)
}

// EvictCachePathsOlderThan is the per-cache variant, honoring a cache's own
// retention window.
func (db *DB) EvictCachePathsOlderThan(cacheID, cutoff int64) (Evicted, error) {
	return db.evict(`DELETE FROM paths WHERE cache_id=? AND accessed < ? RETURNING cache_id`, cacheID, cutoff)
}

type pathRow struct {
	id       int64
	cacheID  int64
	accessed int64
	chunks   []string
}

// EnforceCacheCap evicts least-recently-pulled paths from one cache until the
// compressed size of the distinct chunks it references is <= cap (0 = no cap).
func (db *DB) EnforceCacheCap(cacheID, cap int64) (Evicted, error) {
	if cap <= 0 {
		return Evicted{}, nil
	}
	return db.enforceCap(fixedCap(cap), `SELECT hash, csize FROM chunks`, nil,
		`SELECT id, cache_id, accessed, chunks FROM paths WHERE cache_id=?`, cacheID)
}

// EnforceGlobalCap evicts least-recently-pulled paths across ALL caches until
// total stored (compressed) size is <= cap (0 = no cap). Reclaimed on the next
// chunk sweep.
func (db *DB) EnforceGlobalCap(cap int64) (Evicted, error) {
	if cap <= 0 {
		return Evicted{}, nil
	}
	return db.enforceCap(fixedCap(cap), `SELECT hash, csize FROM chunks`, nil,
		`SELECT id, cache_id, accessed, chunks FROM paths`)
}

// FreeOnStorage evicts least-recently-pulled paths of the caches stored on one
// backend until the compressed size of the chunks no remaining path
// references is at least need bytes, so the chunk sweep that follows can give
// that much back to the filesystem. Chunks already unreferenced count towards
// need: they are only waiting out the grace window, and evicting for the same
// bytes on every sweep until then would empty the backend.
func (db *DB) FreeOnStorage(storageName string, need int64) (Evicted, error) {
	if need <= 0 {
		return Evicted{}, nil
	}
	return db.enforceCap(func(referenced, unreferenced int64) int64 {
		return max(referenced-max(need-unreferenced, 0), 0)
	},
		`SELECT hash, csize FROM chunks WHERE storage=?`, []any{storageName},
		`SELECT p.id, p.cache_id, p.accessed, p.chunks FROM paths p JOIN caches c ON c.id = p.cache_id WHERE c.storage=?`, storageName)
}

type capFunc func(referenced, unreferenced int64) int64

func fixedCap(cap int64) capFunc { return func(int64, int64) int64 { return cap } }

func (db *DB) enforceCap(capFor capFunc, sizesQuery string, sizesArgs []any, query string, args ...any) (Evicted, error) {
	rows, err := db.r.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var paths []pathRow
	for rows.Next() {
		var p pathRow
		var chunks string
		if err := rows.Scan(&p.id, &p.cacheID, &p.accessed, &chunks); err != nil {
			rows.Close()
			return nil, err
		}
		p.chunks = distinct(splitLines(chunks))
		paths = append(paths, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	csize, err := db.chunkSizes(sizesQuery, sizesArgs...)
	if err != nil {
		return nil, err
	}

	evict := evictToFit(paths, csize, capFor)
	out := Evicted{}
	if len(evict) == 0 {
		return out, nil
	}
	ids := make([]int64, len(evict))
	for i, p := range evict {
		ids[i] = p.id
	}
	err = db.eachIDBatch(ids, func(args []any) error {
		return db.write(func(tx *sql.Tx) error {
			_, err := tx.Exec(`DELETE FROM paths WHERE id IN (`+placeholders(len(args))+`)`, args...)
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	for _, p := range evict {
		out[p.cacheID]++
	}
	return out, nil
}

// evictToFit returns the oldest-accessed paths to remove so the distinct
// referenced chunks' compressed size drops to <= capFor(…). Refcounts
// ensure a chunk's size only leaves the total when its last referencing path
// goes.
func evictToFit(paths []pathRow, csize map[string]int64, capFor capFunc) []pathRow {
	ref := map[string]int{}
	var total int64
	for _, p := range paths {
		for _, h := range p.chunks {
			if ref[h] == 0 {
				total += csize[h]
			}
			ref[h]++
		}
	}
	var stored int64
	for _, size := range csize {
		stored += size
	}
	cap := capFor(total, stored-total)
	if total <= cap {
		return nil
	}
	slices.SortFunc(paths, func(a, b pathRow) int {
		return cmp.Or(cmp.Compare(a.accessed, b.accessed), cmp.Compare(a.id, b.id))
	})
	var evict []pathRow
	for _, p := range paths {
		if total <= cap {
			break
		}
		evict = append(evict, p)
		for _, h := range p.chunks {
			ref[h]--
			if ref[h] == 0 {
				total -= csize[h]
			}
		}
	}
	return evict
}

func (db *DB) chunkSizes(query string, args ...any) (map[string]int64, error) {
	rows, err := db.r.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int64{}
	for rows.Next() {
		var h string
		var c int64
		if err := rows.Scan(&h, &c); err != nil {
			return nil, err
		}
		m[h] = c
	}
	return m, rows.Err()
}

func distinct(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (db *DB) evict(q string, args ...any) (Evicted, error) {
	out := Evicted{}
	err := db.write(func(tx *sql.Tx) error {
		rows, err := tx.Query(q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out[id]++
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

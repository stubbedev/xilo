package store

import "sync"

// chunkGuard keeps the sweep from deleting a blob that an upload has just
// rewritten. Row and blob cannot change together, so both sides announce the
// chunk they are working on: a sweep leaves alone what is being uploaded, and an
// upload waits for a sweep that already has the chunk.
type chunkGuard struct {
	mu        sync.Mutex
	released  *sync.Cond
	uploading map[chunkID]int
	sweeping  map[chunkID]bool
}

type chunkID struct{ storage, hash string }

func newChunkGuard() *chunkGuard {
	g := &chunkGuard{uploading: map[chunkID]int{}, sweeping: map[chunkID]bool{}}
	g.released = sync.NewCond(&g.mu)
	return g
}

func (g *chunkGuard) upload(id chunkID) (done func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.sweeping[id] {
		g.released.Wait()
	}
	g.uploading[id]++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.uploading[id]--; g.uploading[id] == 0 {
			delete(g.uploading, id)
		}
	}
}

func (g *chunkGuard) sweep(storage string, hashes []string) (claimed []string, done func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var ids []chunkID
	for _, h := range hashes {
		if id := (chunkID{storage, h}); g.uploading[id] == 0 {
			g.sweeping[id] = true
			ids = append(ids, id)
			claimed = append(claimed, h)
		}
	}
	return claimed, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, id := range ids {
			delete(g.sweeping, id)
		}
		g.released.Broadcast()
	}
}

// UploadingChunk holds a chunk against the sweep while its blob and row are
// written. The caller releases it with done.
func (db *DB) UploadingChunk(storage, hash string) (done func()) {
	return db.chunks.upload(chunkID{storage, hash})
}

package fsck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// world builds a DB on one local backend holding two chunks and two paths:
// "good", left intact, and "victim", whose blob the test breaks.
func world(t *testing.T) (db *store.DB, st storage.Storage, victim string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetKeyHost("xilo.test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st, err = storage.NewLocal(filepath.Join(dir, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := zstd.NewWriter(nil)
	put := func(name string, data []byte) string {
		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:])
		key := storage.ChunkKey(hash)
		if err := st.Put(context.Background(), key, bytes.NewReader(enc.EncodeAll(data, nil))); err != nil {
			t.Fatal(err)
		}
		if err := db.PutChunk(store.DefaultStorage, hash, int64(len(data)), 0, key, 100); err != nil {
			t.Fatal(err)
		}
		c, err := db.GetCache(context.Background(), "default", "c")
		if err != nil {
			if c, err = db.CreateCache("default", "c", true, 40); err != nil {
				t.Fatal(err)
			}
		}
		p := &store.Path{
			StorePath: "/nix/store/" + strings.Repeat(name[:1], 32) + "-" + name,
			NarHash:   "sha256:h", NarSize: uint64(len(data)), Chunks: []string{hash},
		}
		if err := db.PutPath(c.ID, strings.Repeat(name[:1], 32), p); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	put("good", []byte("intact chunk data"))
	return db, st, put("victim", []byte("this blob will die"))
}

func run(t *testing.T, db *store.DB, st storage.Storage, sw Sweep) Result {
	t.Helper()
	res, err := Run(context.Background(), db, map[string]storage.Storage{store.DefaultStorage: st}, sw)
	if err != nil {
		t.Fatalf("fsck: %v", err)
	}
	return res
}

func TestRunFindsNothingOnAHealthyStore(t *testing.T) {
	db, st, _ := world(t)
	res := run(t, db, st, Sweep{Content: true})
	if len(res.Bad) != 0 || len(res.Broken) != 0 {
		t.Fatalf("healthy store reported %d bad chunks, %d broken paths", len(res.Bad), len(res.Broken))
	}
	if res.Checked != 2 {
		t.Fatalf("checked %d chunk rows, want 2", res.Checked)
	}
}

func TestRunFindsAMissingBlob(t *testing.T) {
	db, st, victim := world(t)
	if err := st.Delete(context.Background(), storage.ChunkKey(victim)); err != nil {
		t.Fatal(err)
	}
	var reported []Bad
	res := run(t, db, st, Sweep{Progress: func(b Bad) { reported = append(reported, b) }})
	if len(res.Bad) != 1 || res.Bad[0].Hash != victim || !errors.Is(res.Bad[0].Cause, ErrMissing) {
		t.Fatalf("bad chunks = %+v, want the missing blob %s", res.Bad, victim)
	}
	if len(reported) != 1 {
		t.Fatalf("progress reported %d bad chunks, want 1", len(reported))
	}
	if len(res.Broken) != 1 || !strings.HasSuffix(res.Broken[0].StorePath, "-victim") {
		t.Fatalf("broken paths = %+v, want the victim path", res.Broken)
	}
	if res.Repaired {
		t.Fatal("a detection-only pass repaired")
	}
}

// Corruption only shows up in content mode: existence alone cannot tell a
// bit-rotted blob from a good one.
func TestRunFindsCorruptionOnlyWithContent(t *testing.T) {
	db, st, victim := world(t)
	enc, _ := zstd.NewWriter(nil)
	if err := st.Put(context.Background(), storage.ChunkKey(victim), bytes.NewReader(enc.EncodeAll([]byte("evil"), nil))); err != nil {
		t.Fatal(err)
	}
	if res := run(t, db, st, Sweep{}); len(res.Bad) != 0 {
		t.Fatalf("existence check reported %d bad chunks for valid-but-wrong bytes", len(res.Bad))
	}
	res := run(t, db, st, Sweep{Content: true})
	if len(res.Bad) != 1 || !strings.Contains(res.Bad[0].Cause.Error(), "content hash") {
		t.Fatalf("content pass found %+v, want a hash mismatch", res.Bad)
	}
}

func TestRunRepairsConfirmedFaults(t *testing.T) {
	db, st, victim := world(t)
	if err := st.Delete(context.Background(), storage.ChunkKey(victim)); err != nil {
		t.Fatal(err)
	}
	res := run(t, db, st, Sweep{Repair: true})
	if !res.Repaired || len(res.Bad) != 1 || len(res.Broken) != 1 {
		t.Fatalf("repair pass: %+v", res)
	}
	if db.HasChunk(store.DefaultStorage, victim) {
		t.Fatal("bad chunk row survived repair")
	}
	c, err := db.GetCache(context.Background(), "default", "c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetPath(context.Background(), c.ID, strings.Repeat("v", 32)); err == nil {
		t.Fatal("broken path survived repair")
	}
	if _, err := db.GetPath(context.Background(), c.ID, strings.Repeat("g", 32)); err != nil {
		t.Fatalf("the healthy path was dropped: %v", err)
	}
	if res := run(t, db, st, Sweep{}); len(res.Bad) != 0 || len(res.Broken) != 0 {
		t.Fatalf("a repaired store still reports %d bad chunks, %d broken paths", len(res.Bad), len(res.Broken))
	}
}

// failingStorage answers every existence probe with an error, the way an S3
// outage or an unmounted network root does.
type failingStorage struct{ storage.Storage }

var errStorageDown = errors.New("storage unavailable")

func (failingStorage) Has(context.Context, string) (bool, error) { return false, errStorageDown }

// An unreachable backend must abort the pass with nothing dropped: a minute of
// downtime cannot be allowed to condemn the chunk table.
func TestRunAbortsOnAStorageError(t *testing.T) {
	db, st, victim := world(t)
	res, err := Run(context.Background(), db, map[string]storage.Storage{store.DefaultStorage: failingStorage{st}}, Sweep{Repair: true})
	if !errors.Is(err, errStorageDown) {
		t.Fatalf("err = %v, want the storage error", err)
	}
	if res.Repaired {
		t.Fatal("a pass aborted by a storage error repaired anyway")
	}
	if !db.HasChunk(store.DefaultStorage, victim) {
		t.Fatal("rows were dropped despite the abort")
	}
}

func TestRunStopsWhenCancelled(t *testing.T) {
	db, st, _ := world(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, db, map[string]storage.Storage{store.DefaultStorage: st}, Sweep{Batch: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

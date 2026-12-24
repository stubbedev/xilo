package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// sabotageBlob deletes a chunk's bytes and leaves the row, the state the
// background pass exists to find.
func sabotageBlob(t *testing.T, s *Server, chunkHash string) {
	t.Helper()
	blob := filepath.Join(s.cfg.Storage.Local.Root, filepath.FromSlash(storage.ChunkKey(chunkHash)))
	if err := os.Remove(blob); err != nil {
		t.Fatalf("remove blob: %v", err)
	}
}

// One pass drops what it can prove is broken and leaves the count on the gauge
// an operator alerts on.
func TestRunFsckRepairsAndReports(t *testing.T) {
	s, db, ts := newTestServerCfg(t, func(cfg *config.Config) {
		cfg.Fsck.Interval = "1h"
		cfg.Fsck.Repair = true
	})
	if _, err := db.CreateCache("default", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	data := []byte("nar bytes that will vanish")
	chunkHash, _, _ := fakeNar(data)
	pushFake(t, ts, "c", h32, data, "")
	sabotageBlob(t, s, chunkHash)

	s.runFsck(context.Background())

	if db.HasChunk(store.DefaultStorage, chunkHash) {
		t.Fatal("the pass kept the row of a chunk whose bytes are gone")
	}
	if got := s.metrics.fsckBad.Load(); got == 0 {
		t.Fatal("the pass found a lost chunk but the gauge stayed at zero")
	}
	if resp, err := ts.Client().Get(ts.URL + "/c/default/c/" + h32 + ".narinfo"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("the broken path still advertises a narinfo: %d", resp.StatusCode)
		}
	}
}

// fsck.interval is what turns the pass on; with the keeper running it heals a
// lost chunk without anyone calling `xilo fsck`.
func TestBackgroundFsckRunsOnItsSchedule(t *testing.T) {
	s, db, ts := newTestServerCfg(t, func(cfg *config.Config) {
		cfg.Fsck.Interval = "1ms"
		cfg.Fsck.Repair = true
	})
	if _, err := db.CreateCache("default", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	data := []byte("nar bytes the keeper will find")
	chunkHash, _, _ := fakeNar(data)
	pushFake(t, ts, "c", h32, data, "")
	sabotageBlob(t, s, chunkHash)

	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); s.background.Wait() }()
	s.startFsck(ctx)

	deadline := time.Now().Add(10 * time.Second)
	for db.HasChunk(store.DefaultStorage, chunkHash) {
		if time.Now().After(deadline) {
			t.Fatal("background fsck never dropped the lost chunk")
		}
		time.Sleep(2 * time.Millisecond) // ponytail: async pass, poll with deadline
	}
}

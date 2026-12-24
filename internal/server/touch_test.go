package server

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type touchRecorder struct {
	t       *testing.T
	gate    chan struct{}
	mu      sync.Mutex
	touched []string
	closed  bool
}

func (r *touchRecorder) TouchPaths(_ int64, storeHashes []string, _, _ int64) error {
	if r.gate != nil {
		<-r.gate
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.t.Errorf("touched %v after the store closed", storeHashes)
	}
	r.touched = append(r.touched, storeHashes...)
	return nil
}

func (r *touchRecorder) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
}

func (r *touchRecorder) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.touched)
}

func TestTouchLogCloseWritesPendingAndLeavesNoFlushBehind(t *testing.T) {
	for _, tc := range []struct {
		name       string
		before     []string
		after      []string
		wantStored []string
	}{
		{name: "pending at close", before: []string{h32}, wantStored: []string{h32}},
		{name: "touched after close", after: []string{h32b}},
		{name: "both", before: []string{h32}, after: []string{h32b}, wantStored: []string{h32}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := &touchRecorder{t: t}
				l := newTouchLog(rec)
				now := time.Now().Unix()
				for _, h := range tc.before {
					l.touch(1, h, now)
				}
				l.close()
				if got := rec.paths(); !slices.Equal(got, tc.wantStored) {
					t.Fatalf("stored at close %v, want %v", got, tc.wantStored)
				}
				rec.close()
				for _, h := range tc.after {
					l.touch(1, h, now)
				}
				time.Sleep(2 * touchFlush)
				synctest.Wait()
			})
		})
	}
}

func TestTouchLogCloseWaitsForARunningFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &touchRecorder{t: t, gate: make(chan struct{})}
		l := newTouchLog(rec)
		l.touch(1, h32, time.Now().Unix())
		time.Sleep(touchFlush)
		synctest.Wait()

		closed := make(chan struct{})
		go func() {
			l.close()
			close(closed)
		}()
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("close returned while a flush was still writing")
		default:
		}
		close(rec.gate)
		<-closed
		rec.close()
		if got := rec.paths(); !slices.Equal(got, []string{h32}) {
			t.Fatalf("stored %v, want [%s]", got, h32)
		}
	})
}

func TestServerCloseWritesTheTouchesOfServedPaths(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	c := must(db.CreateCache("default", "c", true, 40))
	data := bytes.Repeat([]byte("contents "), 100)
	pushFake(t, ts, "c", h32, data, "")
	if err := db.TouchPaths(c.ID, []string{h32}, 1, -1<<62); err != nil {
		t.Fatal(err)
	}
	resp := rawGet(t, ts, "/c/default/c/nar/"+h32+".nar", "", "")
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET nar → %d", resp.StatusCode)
	}

	s.Close()
	evicted, err := db.EvictPathsOlderThan(time.Now().Unix() - 1)
	if err != nil || evicted.Total() != 0 {
		t.Fatalf("a path served before Close was evicted as unused: %v, %v", evicted, err)
	}
}

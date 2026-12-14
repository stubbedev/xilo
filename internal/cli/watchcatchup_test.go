//go:build linux || darwin

package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var catchUpEpoch = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

type catchUpHarness struct {
	t          *testing.T
	checkpoint checkpointFile
	listing    storeListing
}

func newCatchUpHarness(t *testing.T) *catchUpHarness {
	return &catchUpHarness{t: t, checkpoint: checkpointFile(filepath.Join(t.TempDir(), "checkpoint"))}
}

func (h *catchUpHarness) at(changed time.Time, labels ...string) {
	for _, label := range labels {
		h.listing.entries = append(h.listing.entries, storeEntry{path: "/nix/store/" + storeName(label), changed: changed})
	}
}

func (h *catchUpHarness) locked(label string) {
	if h.listing.locked == nil {
		h.listing.locked = map[string]struct{}{}
	}
	h.listing.locked["/nix/store/"+storeName(label)] = struct{}{}
}

func (h *catchUpHarness) save(at time.Time) {
	h.t.Helper()
	if err := h.checkpoint.save(at); err != nil {
		h.t.Fatal(err)
	}
}

func (h *catchUpHarness) saved() time.Time {
	h.t.Helper()
	at, ok, err := h.checkpoint.load()
	if err != nil {
		h.t.Fatal(err)
	}
	if !ok {
		h.t.Fatal("no checkpoint saved")
	}
	return at
}

func (h *catchUpHarness) resumer(now time.Time) catchUp {
	return catchUp{
		storeDir:   "/nix/store",
		checkpoint: h.checkpoint,
		list:       func(string) (storeListing, error) { return h.listing, nil },
		now:        func() time.Time { return now },
		log:        io.Discard,
	}
}

func (h *catchUpHarness) start(now time.Time, p *recordingPusher) (*fakeWatcher, context.CancelFunc, chan error) {
	stop, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	w := newFakeWatcher()
	done := make(chan error, 1)
	run := storeWatch{storeDir: "/nix/store", watch: w.watch, roots: newMemRoots(), push: p.push, resume: h.resumer(now), watching: func() {}}
	go func() { done <- run.run(stop, context.Background()) }()
	return w, cancel, done
}

func (h *catchUpHarness) run(now time.Time, p *recordingPusher) error {
	h.t.Helper()
	w, cancel, done := h.start(now, p)
	<-w.ready
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		h.t.Fatal("watch did not stop")
		return nil
	}
}

func releasedPusher() *recordingPusher {
	p := newRecordingPusher()
	close(p.release)
	return p
}

func inStore(labels ...string) []string {
	out := make([]string, len(labels))
	for i, label := range labels {
		out[i] = "/nix/store/" + storeName(label)
	}
	slices.Sort(out)
	return out
}

func TestCatchUpFirstRunPushesNothingAndStartsTheCheckpoint(t *testing.T) {
	h := newCatchUpHarness(t)
	h.at(catchUpEpoch.Add(-time.Hour), "built-before")
	p := releasedPusher()
	if err := h.run(catchUpEpoch, p); err != nil {
		t.Fatal(err)
	}
	if got := p.got(); len(got) > 0 {
		t.Fatalf("first run pushed %v, want nothing from before it", got)
	}
	if at := h.saved(); !at.Equal(catchUpEpoch) {
		t.Fatalf("checkpoint = %s, want the start of the first run %s", at, catchUpEpoch)
	}
}

func TestCatchUpPushesWhatChangedSinceTheCheckpoint(t *testing.T) {
	h := newCatchUpHarness(t)
	h.save(catchUpEpoch)
	h.at(catchUpEpoch.Add(-catchUpSlack-time.Second), "long-before")
	h.at(catchUpEpoch.Add(-catchUpSlack+time.Second), "just-before")
	h.at(catchUpEpoch.Add(time.Hour), "while-stopped", "still-building")
	h.locked("still-building")
	p := releasedPusher()
	restart := catchUpEpoch.Add(2 * time.Hour)
	if err := h.run(restart, p); err != nil {
		t.Fatal(err)
	}
	if got, want := p.got(), inStore("just-before", "while-stopped"); !slices.Equal(got, want) {
		t.Fatalf("pushed %v, want %v", got, want)
	}
	if at := h.saved(); !at.Equal(restart) {
		t.Fatalf("checkpoint = %s, want the restart %s", at, restart)
	}
}

func TestCatchUpKeepsTheCheckpointWhenThePushFails(t *testing.T) {
	h := newCatchUpHarness(t)
	h.save(catchUpEpoch)
	h.at(catchUpEpoch.Add(time.Hour), "while-stopped")
	broken := releasedPusher()
	broken.fail = errors.New("server down")
	if err := h.run(catchUpEpoch.Add(2*time.Hour), broken); !errors.Is(err, broken.fail) {
		t.Fatalf("err = %v, want the push failure", err)
	}
	if at := h.saved(); !at.Equal(catchUpEpoch) {
		t.Fatalf("checkpoint moved to %s after a failed push, want it left at %s", at, catchUpEpoch)
	}

	p := releasedPusher()
	rerun := catchUpEpoch.Add(3 * time.Hour)
	if err := h.run(rerun, p); err != nil {
		t.Fatal(err)
	}
	if got, want := p.got(), inStore("while-stopped"); !slices.Equal(got, want) {
		t.Fatalf("rerun pushed %v, want the path the failed run missed %v", got, want)
	}
	if at := h.saved(); !at.Equal(rerun) {
		t.Fatalf("checkpoint = %s, want %s", at, rerun)
	}
}

func TestCatchUpCheckpointWaitsForEveryReportedPathToBePushed(t *testing.T) {
	h := newCatchUpHarness(t)
	h.save(catchUpEpoch)
	p := newRecordingPusher()
	restart := catchUpEpoch.Add(time.Hour)
	w, cancel, done := h.start(restart, p)
	on := <-w.ready
	if at := h.saved(); !at.Equal(restart) {
		t.Fatalf("checkpoint = %s after an empty catch-up, want %s", at, restart)
	}

	on.valid("/nix/store/" + storeName("built"))
	<-p.started
	later := restart.Add(time.Hour)
	on.through(later)
	if at := h.saved(); !at.Equal(restart) {
		t.Fatalf("checkpoint moved to %s while a reported path was still being pushed", at)
	}
	close(p.release)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if at := h.saved(); !at.Equal(later) {
		t.Fatalf("checkpoint = %s once everything was pushed, want %s", at, later)
	}
}

func TestCatchUpUnreadableCheckpointStopsTheWatch(t *testing.T) {
	h := newCatchUpHarness(t)
	if err := os.WriteFile(string(h.checkpoint), []byte("yesterday\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.at(catchUpEpoch, "built")
	p := releasedPusher()
	stop := context.Background()
	w := newFakeWatcher()
	run := storeWatch{storeDir: "/nix/store", watch: w.watch, roots: newMemRoots(), push: p.push, resume: h.resumer(catchUpEpoch), watching: func() {}}
	done := make(chan error, 1)
	go func() { done <- run.run(stop, context.Background()) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), string(h.checkpoint)) {
			t.Fatalf("err = %v, want one naming the checkpoint %s", err, h.checkpoint)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("watch kept running past a checkpoint it could not read")
	}
	if got := p.got(); len(got) > 0 {
		t.Fatalf("pushed %v without a checkpoint to catch up from", got)
	}
}

func TestListStoreSkipsLockedAndFilteredPaths(t *testing.T) {
	dir := t.TempDir()
	before := time.Now().Add(-time.Second)
	for _, name := range []string{
		storeName("built"),
		storeName("building"),
		storeName("building") + lockSuffix,
		storeName("hello.drv"),
		storeName("src-source"),
		"tmp-1916-188238956",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	listing, err := listStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := listing.changedAfter(before), []string{filepath.Join(dir, storeName("built"))}; !slices.Equal(got, want) {
		t.Fatalf("changed since the files were written: %v, want %v", got, want)
	}
	if got := listing.changedAfter(time.Now().Add(time.Minute)); len(got) > 0 {
		t.Fatalf("changed a minute from now: %v, want nothing", got)
	}
}

func TestWatchProgressStopsOnACheckpointItCannotSave(t *testing.T) {
	broken := errors.New("disk full")
	saves, stops := 0, 0
	p := newWatchProgress(func(time.Time) error { saves++; return broken }, func() { stops++ })
	p.through(catchUpEpoch)
	p.through(catchUpEpoch.Add(time.Hour))
	if !errors.Is(p.failure(), broken) || saves != 1 || stops != 1 {
		t.Fatalf("failure %v after %d saves and %d stops, want the save error after one of each", p.failure(), saves, stops)
	}
}

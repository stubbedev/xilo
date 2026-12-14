//go:build linux || darwin

package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fakeWatcher struct {
	ready chan storeEvents
}

func newFakeWatcher() *fakeWatcher { return &fakeWatcher{ready: make(chan storeEvents, 1)} }

func (w *fakeWatcher) watch(ctx context.Context, _ string, on storeEvents) error {
	on.watching()
	w.ready <- on
	<-ctx.Done()
	return nil
}

func testWatch(watch watchFunc, roots gcRoots, push pushFunc) storeWatch {
	return storeWatch{watch: watch, roots: roots, push: push, resume: liveOnly{}, watching: func() {}}
}

type recordingPusher struct {
	mu      sync.Mutex
	pushed  map[string]bool
	started chan []string
	release chan struct{}
	fail    error
}

func newRecordingPusher() *recordingPusher {
	return &recordingPusher{pushed: map[string]bool{}, started: make(chan []string, 64), release: make(chan struct{})}
}

func (p *recordingPusher) push(ctx context.Context, batch []string) error {
	select {
	case p.started <- batch:
	default:
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if p.fail != nil {
		return p.fail
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, b := range batch {
		p.pushed[b] = true
	}
	return nil
}

func (p *recordingPusher) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Sorted(maps.Keys(p.pushed))
}

type memRoots struct {
	mu   sync.Mutex
	held map[string]bool
}

func newMemRoots() *memRoots { return &memRoots{held: map[string]bool{}} }

func (r *memRoots) Hold(_ context.Context, paths []string) ([]string, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var kept []string
	for _, path := range paths {
		if !r.held[path] {
			r.held[path] = true
			kept = append(kept, path)
		}
	}
	return kept, 0, nil
}

func (r *memRoots) Release(paths []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, path := range paths {
		delete(r.held, path)
	}
	return nil
}

func (r *memRoots) still() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.held))
}

func storePaths(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("/nix/store/%032d-p", i)
	}
	return out
}

func TestWatchDropsNothingWhilePushIsSlow(t *testing.T) {
	const total = 20000
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, p := newFakeWatcher(), newRecordingPusher()
	done := make(chan error, 1)
	go func() {
		done <- testWatch(w.watch, newMemRoots(), p.push).run(stop, context.Background())
	}()

	add := (<-w.ready).valid
	want := storePaths(total)
	for _, path := range want {
		add(path)
		add(path)
	}
	cancel()
	close(p.release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watch: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("watch did not drain")
	}
	if got := p.got(); !slices.Equal(got, want) {
		t.Fatalf("pushed %d distinct paths, want all %d added", len(got), total)
	}
}

func TestWatchStopFinishesTheInFlightPushAndDrainsTheQueue(t *testing.T) {
	stop, cancel := context.WithCancel(context.Background())
	w, p, roots := newFakeWatcher(), newRecordingPusher(), newMemRoots()
	done := make(chan error, 1)
	go func() { done <- testWatch(w.watch, roots, p.push).run(stop, context.Background()) }()

	add := (<-w.ready).valid
	paths := storePaths(3)
	add(paths[0])
	<-p.started
	add(paths[1])
	add(paths[2])
	cancel()
	time.Sleep(50 * time.Millisecond)
	close(p.release)

	if err := <-done; err != nil {
		t.Fatalf("watch after stop: %v", err)
	}
	if got := p.got(); !slices.Equal(got, paths) {
		t.Fatalf("pushed %v after the stop, want the in-flight and queued paths %v", got, paths)
	}
	if held := roots.still(); len(held) > 0 {
		t.Fatalf("gc roots still held for pushed paths %v", held)
	}
}

func TestWatchFailedDrainNamesEveryUnpushedPath(t *testing.T) {
	stop, cancel := context.WithCancel(context.Background())
	w, p, roots := newFakeWatcher(), newRecordingPusher(), newMemRoots()
	p.fail = errors.New("server down")
	done := make(chan error, 1)
	go func() { done <- testWatch(w.watch, roots, p.push).run(stop, context.Background()) }()

	add := (<-w.ready).valid
	paths := storePaths(3)
	add(paths[0])
	<-p.started
	add(paths[1])
	add(paths[2])
	cancel()
	close(p.release)

	err := <-done
	if !errors.Is(err, p.fail) {
		t.Fatalf("err = %v, want the push failure", err)
	}
	for _, path := range paths {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error does not name unpushed %s: %v", path, err)
		}
	}
	if held := roots.still(); !slices.Equal(held, paths) {
		t.Fatalf("gc roots held for %v after the push failed, want every unpushed path %v", held, paths)
	}
}

func TestWatchAbortDuringDrainNamesEveryUnpushedPath(t *testing.T) {
	stop, cancelStop := context.WithCancel(context.Background())
	pushCtx, abort := context.WithCancelCause(context.Background())
	w, p := newFakeWatcher(), newRecordingPusher()
	done := make(chan error, 1)
	go func() { done <- testWatch(w.watch, newMemRoots(), p.push).run(stop, pushCtx) }()

	add := (<-w.ready).valid
	paths := storePaths(2)
	add(paths[0])
	<-p.started
	add(paths[1])
	cancelStop()
	abort(errors.New("aborted by a second signal"))

	err := <-done
	if err == nil {
		t.Fatal("aborted drain exited cleanly")
	}
	for _, path := range paths {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error does not name unpushed %s: %v", path, err)
		}
	}
}

func TestWatchStoppedIdleIsClean(t *testing.T) {
	stop, cancel := context.WithCancel(context.Background())
	w, p := newFakeWatcher(), newRecordingPusher()
	done := make(chan error, 1)
	go func() {
		done <- testWatch(w.watch, newMemRoots(), p.push).run(stop, context.Background())
	}()
	<-w.ready
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("idle stop: %v", err)
	}
}

func TestWatcherErrorStillDrainsTheQueue(t *testing.T) {
	broken := errors.New("inotify queue overflowed")
	p := newRecordingPusher()
	close(p.release)
	paths := storePaths(2)
	err := testWatch(func(_ context.Context, _ string, on storeEvents) error {
		for _, path := range paths {
			on.valid(path)
		}
		return broken
	}, newMemRoots(), p.push).run(context.Background(), context.Background())
	if !errors.Is(err, broken) {
		t.Fatalf("err = %v, want the watcher's failure", err)
	}
	if got := p.got(); !slices.Equal(got, paths) {
		t.Fatalf("pushed %v, want %v drained after the watcher failed", got, paths)
	}
}

func TestSecondSignalAbortsThePush(t *testing.T) {
	stop := t.Context()
	pushCtx, release := abortOnSecondSignal(stop)
	defer release()

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pushCtx.Done():
		t.Fatal("the first signal aborted the push")
	case <-time.After(200 * time.Millisecond):
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pushCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the second signal did not abort the push")
	}
}

func TestPathQueueTakesBoundedBatches(t *testing.T) {
	q := newPathQueue()
	want := storePaths(2*watchBatch + 1)
	for _, path := range want {
		q.add(path)
	}
	first := q.take()
	if !slices.Equal(first, want[:watchBatch]) {
		t.Fatalf("first batch has %d paths, want the first %d", len(first), watchBatch)
	}
	if !q.add(first[0]) {
		t.Fatal("a path taken for pushing was not queued again when reported again")
	}
	if q.add(want[watchBatch]) {
		t.Fatal("a path still pending was queued twice")
	}
	if rest := q.drain(); len(rest) != watchBatch+2 {
		t.Fatalf("drained %d paths, want the %d left", len(rest), watchBatch+2)
	}
}

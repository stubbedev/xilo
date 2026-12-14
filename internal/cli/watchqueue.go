//go:build linux || darwin

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

type pushFunc func(context.Context, []string) error

type storeEvents struct {
	valid    func(path string)
	watching func()
	through  func(before time.Time)
}

type watchFunc func(ctx context.Context, storeDir string, on storeEvents) error

const watchBatch = 256

type pathQueue struct {
	mu      sync.Mutex
	pending []string
	queued  map[string]bool
	wake    chan struct{}
}

func newPathQueue() *pathQueue {
	return &pathQueue{queued: map[string]bool{}, wake: make(chan struct{}, 1)}
}

func (q *pathQueue) add(path string) (queued bool) {
	q.mu.Lock()
	queued = !q.queued[path]
	if queued {
		q.queued[path] = true
		q.pending = append(q.pending, path)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return queued
}

func (q *pathQueue) take() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := min(len(q.pending), watchBatch)
	batch := q.pending[:n:n]
	q.pending = q.pending[n:]
	if len(q.pending) == 0 {
		q.pending = nil
	}
	for _, path := range batch {
		delete(q.queued, path)
	}
	return batch
}

func (q *pathQueue) drain() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	batch := q.pending
	q.pending = nil
	clear(q.queued)
	return batch
}

func (q *pathQueue) run(watched <-chan struct{}, pushCtx context.Context, push pushFunc) error {
	for {
		batch := q.take()
		if len(batch) == 0 {
			select {
			case <-q.wake:
				continue
			case <-watched:
				if batch = q.take(); len(batch) == 0 {
					return nil
				}
			case <-pushCtx.Done():
				if left := q.drain(); len(left) > 0 {
					return notPushed(left, context.Cause(pushCtx))
				}
				return nil
			}
		}
		if err := push(pushCtx, batch); err != nil {
			return notPushed(append(batch, q.drain()...), err)
		}
	}
}

func notPushed(paths []string, cause error) error {
	return fmt.Errorf("%d store paths not pushed: %s: %w", len(paths), strings.Join(paths, ", "), cause)
}

type gcRoots interface {
	Hold(ctx context.Context, paths []string) (held []string, invalid int, err error)
	Release(paths []string) error
}

var errPushStopped = errors.New("pushing stopped")

type storeWatch struct {
	storeDir string
	watch    watchFunc
	roots    gcRoots
	push     pushFunc
	resume   resumer
	watching func()
}

func (w storeWatch) run(stopCtx, pushCtx context.Context) error {
	watchCtx, stopWatching := context.WithCancel(stopCtx)
	defer stopWatching()
	holdCtx, stopHolding := context.WithCancelCause(pushCtx)
	defer stopHolding(nil)
	progress := newWatchProgress(w.resume.save, stopWatching)
	found, held := newPathQueue(), newPathQueue()
	report := func(path string) {
		progress.begin(1)
		if !found.add(path) {
			progress.done(1)
		}
	}
	var resumeErr error
	watching := func() {
		w.watching()
		before, err := w.resume.resume(report)
		if err != nil {
			resumeErr = err
			stopWatching()
			return
		}
		progress.through(before)
	}
	watched := make(chan struct{})
	var watchErr error
	go func() {
		watchErr = w.watch(watchCtx, w.storeDir, storeEvents{valid: report, watching: watching, through: progress.through})
		close(watched)
	}()
	holding := make(chan struct{})
	var holdErr error
	go func() {
		holdErr = found.run(watched, holdCtx, func(ctx context.Context, batch []string) error {
			kept, invalid, err := w.roots.Hold(ctx, batch)
			if err != nil {
				return err
			}
			if invalid > 0 {
				fmt.Fprintf(os.Stderr, "xilo watch: skipped %d store paths that never became valid (failed builds)\n", invalid)
			}
			for _, path := range kept {
				if !held.add(path) {
					progress.done(1)
				}
			}
			progress.done(len(batch) - len(kept))
			return nil
		})
		stopWatching()
		close(holding)
	}()
	var releaseErrs []error
	pushErr := held.run(holding, pushCtx, func(ctx context.Context, batch []string) error {
		if err := w.push(ctx, batch); err != nil {
			return err
		}
		if err := w.roots.Release(batch); err != nil {
			releaseErrs = append(releaseErrs, err)
		}
		progress.done(len(batch))
		return nil
	})
	stopHolding(errPushStopped)
	stopWatching()
	<-holding
	<-watched
	var leftErr error
	if left := held.drain(); len(left) > 0 {
		leftErr = notPushed(left, errPushStopped)
	}
	return errors.Join(resumeErr, watchErr, holdErr, pushErr, leftErr, errors.Join(releaseErrs...), progress.failure())
}

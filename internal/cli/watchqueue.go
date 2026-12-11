package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

type pushFunc func(context.Context, []string) error

type watchFunc func(ctx context.Context, storeDir string, onValid func(path string), watching func()) error

type pathQueue struct {
	mu      sync.Mutex
	pending []string
	queued  map[string]bool
	wake    chan struct{}
}

func newPathQueue() *pathQueue {
	return &pathQueue{queued: map[string]bool{}, wake: make(chan struct{}, 1)}
}

func (q *pathQueue) add(path string) {
	q.mu.Lock()
	if !q.queued[path] {
		q.queued[path] = true
		q.pending = append(q.pending, path)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *pathQueue) take() []string {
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
				if left := q.take(); len(left) > 0 {
					return notPushed(left, context.Cause(pushCtx))
				}
				return nil
			}
		}
		if err := push(pushCtx, batch); err != nil {
			return notPushed(append(batch, q.take()...), err)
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

func watchAndPush(stopCtx, pushCtx context.Context, storeDir string, watch watchFunc, roots gcRoots, push pushFunc, watching func()) error {
	watchCtx, stopWatching := context.WithCancel(stopCtx)
	defer stopWatching()
	holdCtx, stopHolding := context.WithCancelCause(pushCtx)
	defer stopHolding(nil)
	found, held := newPathQueue(), newPathQueue()
	watched := make(chan struct{})
	var watchErr error
	go func() {
		watchErr = watch(watchCtx, storeDir, found.add, watching)
		close(watched)
	}()
	holding := make(chan struct{})
	var holdErr error
	go func() {
		holdErr = found.run(watched, holdCtx, func(ctx context.Context, batch []string) error {
			kept, invalid, err := roots.Hold(ctx, batch)
			if err != nil {
				return err
			}
			if invalid > 0 {
				fmt.Fprintf(os.Stderr, "xilo watch: skipped %d store paths that never became valid (failed builds)\n", invalid)
			}
			for _, path := range kept {
				held.add(path)
			}
			return nil
		})
		stopWatching()
		close(holding)
	}()
	var releaseErrs []error
	pushErr := held.run(holding, pushCtx, func(ctx context.Context, batch []string) error {
		if err := push(ctx, batch); err != nil {
			return err
		}
		if err := roots.Release(batch); err != nil {
			releaseErrs = append(releaseErrs, err)
		}
		return nil
	})
	stopHolding(errPushStopped)
	stopWatching()
	<-holding
	<-watched
	var leftErr error
	if left := held.take(); len(left) > 0 {
		leftErr = notPushed(left, errPushStopped)
	}
	return errors.Join(watchErr, holdErr, pushErr, leftErr, errors.Join(releaseErrs...))
}

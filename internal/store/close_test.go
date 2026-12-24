package store

import (
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWritersRacingCloseGetAResultOrErrClosed(t *testing.T) {
	db := openTest(t)
	const writers = 64
	var ran, acked atomic.Int64
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for {
				err := db.write(func(*sql.Tx) error {
					ran.Add(1)
					return nil
				})
				if errors.Is(err, ErrClosed) {
					return
				}
				if err != nil {
					t.Errorf("write around Close = %v, want nil or %v", err, ErrClosed)
					return
				}
				acked.Add(1)
			}
		})
	}
	for acked.Load() < writers {
		time.Sleep(time.Millisecond)
	}
	for range 2 {
		wg.Go(func() {
			if err := db.Close(); err != nil {
				t.Errorf("Close = %v", err)
			}
		})
	}
	wg.Wait()
	if ran.Load() != acked.Load() {
		t.Fatalf("%d writes ran, %d were reported done", ran.Load(), acked.Load())
	}
}

func TestCloseWaitsForARunningWrite(t *testing.T) {
	db := openTest(t)
	started, release := make(chan struct{}), make(chan struct{})
	var finished atomic.Bool
	result := make(chan error, 1)
	go func() {
		result <- db.write(func(*sql.Tx) error {
			close(started)
			<-release
			finished.Store(true)
			return nil
		})
	}()
	<-started
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if !finished.Load() {
		t.Fatal("Close returned while a write was still running")
	}
	if err := <-result; err != nil {
		t.Fatalf("a write started before Close = %v", err)
	}
}

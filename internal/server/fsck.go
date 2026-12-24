package server

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/stubbedev/xilo/internal/fsck"
)

// The background pass is paced rather than run at full speed: it walks every
// chunk row of every backend, and an existence probe is one syscall locally but
// one round trip on S3 or a network-mounted root.
const (
	fsckBatch   = 500
	fsckPause   = 20 * time.Millisecond
	fsckWorkers = 8
)

// startFsck launches the background consistency pass if fsck.interval is set.
// It is off by default — the opposite of the sweeper — because a pass costs one
// stat (local) or one HEAD (S3) per stored chunk, and fsck.content reads every
// byte of the store.
func (s *Server) startFsck(ctx context.Context) {
	interval := s.fsckPolicy.Interval
	if interval <= 0 {
		return
	}
	log.Printf("fsck: background pass every %s (content=%t repair=%t)", interval, s.fsckPolicy.Content, s.fsckPolicy.Repair)
	s.background.Go(func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		// Once at startup, like the sweeper: a box redeployed more often than
		// the interval would otherwise never check at all.
		for {
			s.runFsck(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}

// runFsck performs one pass. Findings are logged as they are found and the
// total is left on the xilo_fsck_bad_chunks gauge, which is the signal an
// operator can alert on; a storage error aborts the pass untouched.
func (s *Server) runFsck(ctx context.Context) {
	res, err := fsck.Run(ctx, s.db, s.sts, fsck.Sweep{
		Content: s.fsckPolicy.Content,
		Repair:  s.fsckPolicy.Repair,
		Workers: fsckWorkers,
		Batch:   fsckBatch,
		Pause:   fsckPause,
		Progress: func(b fsck.Bad) {
			if errors.Is(b.Cause, fsck.ErrMissing) {
				log.Printf("fsck: MISSING BLOB %s (%s in %s)", b.Hash, b.Key, b.Storage)
				return
			}
			log.Printf("fsck: CORRUPT BLOB %s on %s: %v", b.Hash, b.Storage, b.Cause)
		},
	})
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("fsck: aborted, nothing was dropped: %v", err)
		}
		return
	}
	s.metrics.fsckBad.Store(int64(len(res.Bad) + len(res.Broken)))
	if len(res.Bad) == 0 && len(res.Broken) == 0 {
		return
	}
	outcome := "run with fsck.repair to drop them so a re-push restores the data"
	if res.Repaired {
		outcome = "dropped them; a re-push restores the data"
	}
	log.Printf("fsck: %d bad chunks, %d broken paths of %d checked — %s", len(res.Bad), len(res.Broken), res.Checked, outcome)
}

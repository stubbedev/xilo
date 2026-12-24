package server

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/stubbedev/xilo/internal/gc"
)

// runGC sweeps once. Sweeps take turns: each walks every path and chunk, and two
// at once would evict twice for the same missing space.
func (s *Server) runGC(ctx context.Context, olderThan time.Duration) (gc.Result, error) {
	select {
	case s.sweeping <- struct{}{}:
	case <-ctx.Done():
		return gc.Result{}, fmt.Errorf("wait for the running sweep: %w", ctx.Err())
	}
	defer func() { <-s.sweeping }()
	s.touches.flush() // what is being downloaded is not the oldest path
	return gc.Run(ctx, s.db, s.sts, gc.Sweep{
		Policy:        s.gcPolicy,
		ConfiguredCap: s.cfg.Limits.TotalBytes(),
		OlderThan:     olderThan,
	}, time.Now())
}

// sweepDelay gathers the deletions of a busy minute into one sweep.
const sweepDelay = 30 * time.Second

// sweepSoon asks the background sweeper for a sweep, for bytes that were just
// let go of. One already asked for covers this too.
func (s *Server) sweepSoon() {
	select {
	case s.sweepAsked <- struct{}{}:
	default:
	}
}

// startGC launches the background sweeper: at startup and every gc.interval when
// that is set, and after a deletion either way.
func (s *Server) startGC(ctx context.Context) {
	var tick <-chan time.Time
	interval := s.gcPolicy.Interval
	if interval > 0 {
		log.Printf("gc: background sweep every %s (retention=%q grace=%q)", interval, s.cfg.GC.Retention, s.cfg.GC.Grace)
	}
	s.background.Go(func() {
		if interval > 0 {
			t := time.NewTicker(interval)
			defer t.Stop()
			tick = t.C
			// A ticker alone means a box redeployed or rebooted more often than
			// gc.interval never sweeps at all.
			s.sweepAndLog(ctx)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick:
			case <-s.sweepAsked:
				select {
				case <-ctx.Done():
					return
				case <-time.After(s.sweepDelay):
				}
			}
			s.sweepAndLog(ctx)
		}
	})
}

func (s *Server) sweepAndLog(ctx context.Context) {
	res, err := s.runGC(ctx, 0)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("gc: %v", err)
		}
		return
	}
	if res.Deleted > 0 || res.Evicted > 0 {
		log.Printf("gc: evicted %d paths, swept %d chunks, freed %d bytes", res.Evicted, res.Deleted, res.Freed)
	}
}

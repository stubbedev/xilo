//go:build linux || darwin

package cli

import (
	"sync"
	"time"
)

type resumer interface {
	resume(report func(path string)) (before time.Time, err error)
	save(before time.Time) error
}

type liveOnly struct{}

func (liveOnly) resume(func(string)) (time.Time, error) { return time.Time{}, nil }

func (liveOnly) save(time.Time) error { return nil }

type watchProgress struct {
	mu    sync.Mutex
	busy  int
	seen  time.Time
	saved time.Time
	save  func(time.Time) error
	stop  func()
	err   error
}

func newWatchProgress(save func(time.Time) error, stop func()) *watchProgress {
	return &watchProgress{save: save, stop: stop}
}

func (p *watchProgress) begin(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy += n
}

func (p *watchProgress) done(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy -= n
	p.advance()
}

func (p *watchProgress) through(before time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if before.After(p.seen) {
		p.seen = before
	}
	p.advance()
}

func (p *watchProgress) advance() {
	if p.busy > 0 || p.err != nil || !p.seen.After(p.saved) {
		return
	}
	if err := p.save(p.seen); err != nil {
		p.err = err
		p.stop()
		return
	}
	p.saved = p.seen
}

func (p *watchProgress) failure() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

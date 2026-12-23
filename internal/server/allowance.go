package server

import (
	"context"
	"sync"
	"time"

	"github.com/stubbedev/xilo/internal/store"
)

// usageAge is how long a measured storage usage is trusted. Measuring sums every
// path of the account, too much to do per chunk.
const usageAge = 10 * time.Second

// uploadAllowances holds chunk uploads to the plan's storage limit. The limit
// itself counts registered paths, so without this an account could fill the
// disk with chunks it never registers.
type uploadAllowances struct {
	window   time.Duration // after this the sweep has taken what was never registered
	measure  func(ctx context.Context, accountID int64) (*store.Usage, error)
	now      func() time.Time
	mu       sync.Mutex
	accounts map[int64]*uploadAllowance
}

type uploadAllowance struct {
	mu       sync.Mutex
	usage    *store.Usage
	measured time.Time
	pending  int64
	since    time.Time
}

func newUploadAllowances(window time.Duration, measure func(context.Context, int64) (*store.Usage, error)) *uploadAllowances {
	return &uploadAllowances{window: window, measure: measure, now: time.Now, accounts: map[int64]*uploadAllowance{}}
}

func (a *uploadAllowances) account(id int64) *uploadAllowance {
	a.mu.Lock()
	defer a.mu.Unlock()
	acc := a.accounts[id]
	if acc == nil {
		acc = &uploadAllowance{since: a.now()}
		a.accounts[id] = acc
	}
	return acc
}

// take admits n uploaded bytes, or answers with the QuotaError they run into.
func (a *uploadAllowances) take(ctx context.Context, accountID, n int64) error {
	acc := a.account(accountID)
	acc.mu.Lock()
	defer acc.mu.Unlock()
	now := a.now()
	if now.Sub(acc.since) > a.window {
		acc.pending, acc.since = 0, now
	}
	if now.Sub(acc.measured) > usageAge {
		usage, err := a.measure(ctx, accountID)
		if err != nil {
			return err
		}
		if usage != nil && acc.usage != nil {
			acc.pending = max(acc.pending-max(usage.Used-acc.usage.Used, 0), 0)
		}
		acc.usage, acc.measured = usage, now
	}
	if acc.usage == nil {
		return nil
	}
	if n > acc.usage.Max-acc.usage.Used-acc.pending {
		return &store.QuotaError{Usage: *acc.usage}
	}
	acc.pending += n
	return nil
}

// registered makes the next upload measure again, now that a path has turned
// pending bytes into used ones.
func (a *uploadAllowances) registered(accountID int64) {
	acc := a.account(accountID)
	acc.mu.Lock()
	defer acc.mu.Unlock()
	acc.measured = time.Time{}
}

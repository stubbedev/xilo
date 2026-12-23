package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Resource is something a plan limits.
type Resource string

const (
	ResourceCaches  Resource = "caches"
	ResourceMembers Resource = "members"
	ResourceStorage Resource = "storage"
)

// Usage is how much of a resource an account has in use, and what its plan
// allows.
type Usage struct {
	Resource Resource
	Plan     string
	Used     int64
	Max      int64
}

// QuotaError refuses a write that would take an account past its plan.
type QuotaError struct{ Usage }

func (e *QuotaError) Error() string {
	return fmt.Sprintf("plan %q allows %d %s, %d in use", e.Plan, e.Max, e.Resource, e.Used)
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// lockAccount holds a live account for the rest of the transaction, so what is
// counted or checked in it stays true until the write lands. SQLite has one
// writer anyway; on PostgreSQL the no-op update takes the row lock. A deleted
// account is ErrNotFound: its row outlives it, and anything attached to it would
// belong to whoever takes the name next.
func lockAccount(tx *sql.Tx, id int64) error {
	res, err := tx.Exec(`UPDATE accounts SET plan_id=plan_id WHERE id=? AND status<>`+sqlDeleted, id)
	if err != nil {
		return fmt.Errorf("lock account %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("lock account %d: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

const accountPlanQuery = `SELECT p.name, p.max_caches, p.max_members, p.max_storage
	FROM accounts a JOIN plans p ON p.id = a.plan_id WHERE a.id=?`

const (
	countCachesQuery    = `SELECT COUNT(*) FROM caches WHERE account_id=?`
	countMembersQuery   = `SELECT COUNT(*) FROM account_members WHERE account_id=?`
	accountLogicalQuery = `SELECT COALESCE(SUM(p.nar_size),0) FROM paths p
		JOIN caches c ON c.id = p.cache_id WHERE c.account_id=?`
)

// planUsage is nil when nothing limits the resource: no plan, a plan that is
// gone, or a plan without a ceiling for it.
func planUsage(ctx context.Context, q querier, accountID int64, r Resource) (*Usage, error) {
	var plan string
	var maxCaches, maxMembers, maxStorage int64
	err := q.QueryRowContext(ctx, accountPlanQuery, accountID).Scan(&plan, &maxCaches, &maxMembers, &maxStorage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load the plan of account %d: %w", accountID, err)
	}
	limit, count := maxCaches, countCachesQuery
	switch r {
	case ResourceCaches:
	case ResourceMembers:
		limit, count = maxMembers, countMembersQuery
	case ResourceStorage:
		limit, count = maxStorage, accountLogicalQuery
	}
	if limit <= 0 {
		return nil, nil
	}
	u := &Usage{Resource: r, Plan: plan, Max: limit}
	if err := q.QueryRowContext(ctx, count, accountID).Scan(&u.Used); err != nil {
		return nil, fmt.Errorf("count %s of account %d: %w", r, accountID, err)
	}
	return u, nil
}

// checkQuota refuses adding more of a resource than the account's plan has
// left. freed is what the same write gives back.
func checkQuota(ctx context.Context, q querier, accountID int64, r Resource, adding, freed int64) error {
	u, err := planUsage(ctx, q, accountID, r)
	if err != nil || u == nil {
		return err
	}
	if adding > u.Max-(u.Used-freed) {
		return &QuotaError{*u}
	}
	return nil
}

// StorageUsage is the logical bytes an account has registered, or nil when its
// plan does not limit them.
func (db *DB) StorageUsage(ctx context.Context, accountID int64) (*Usage, error) {
	return planUsage(ctx, db.r, accountID, ResourceStorage)
}

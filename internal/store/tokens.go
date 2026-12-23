package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Perms carried by tokens. pull/push gate the cache protocol; the rest gate
// the management API (attic parity: create/configure/destroy per scope,
// admin = full instance control).
const (
	PermPull      = "pull"
	PermPush      = "push"
	PermCreate    = "create"
	PermConfigure = "configure"
	PermDestroy   = "destroy"
	PermAdmin     = "admin"

	// PermManage is shorthand for ManagePerms, never stored.
	PermManage = "manage"
)

// What a token's state is called wherever it is shown.
const (
	TokenActive  = "active"
	TokenRevoked = "revoked"
	TokenExpired = "expired"
)

var ValidPerms = []string{PermPull, PermPush, PermCreate, PermConfigure, PermDestroy, PermAdmin}

// ManagePerms are the per-cache management permissions. The UI and CLI issue
// them as one "manage" switch — three separate grants was a distinction no
// operator ever wanted to make, and leaving them unmintable meant delegating
// cache management required handing out instance root.
var ManagePerms = []string{PermCreate, PermConfigure, PermDestroy}

// ExpandPerms turns the "manage" shorthand into the three management perms it
// stands for, dropping duplicates and anything not in ValidPerms.
func ExpandPerms(perms []string) []string {
	var out []string
	add := func(p string) {
		if slices.Contains(ValidPerms, p) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range perms {
		if p == "manage" {
			for _, m := range ManagePerms {
				add(m)
			}
			continue
		}
		add(p)
	}
	return out
}

type Token struct {
	ID        int64
	AccountID int64  // 0 = instance-wide token
	Account   string // resolved slug, "" for instance-wide
	Name      string
	Caches    []string // single-cache scope; see allowsCache
	Perms     []string
	Revoked   bool
	Expires   int64 // unix; 0 = never
	Created   int64
}

var ErrBadTokenScope = errors.New("invalid token scope")

const maxTokenName = 128

// ErrBadTokenName refuses a name a terminal, a mail or a log line would not show
// as it is.
var ErrBadTokenName = fmt.Errorf("token names are at most %d bytes of printable text", maxTokenName)

func validTokenName(s string) bool {
	return len(s) <= maxTokenName && utf8.ValidString(s) &&
		!strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

// CreateToken generates a new secret (returned ONCE, only its hash is
// stored). A token is valid for exactly one cache: an instance token
// (accountID 0) names it "account/cache", an account token by its bare name.
// Admin-only (management) tokens carry no cache scope.
func (db *DB) CreateToken(accountID int64, name string, caches, perms []string, expires int64) (secret string, t *Token, err error) {
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return "", nil, err
	}
	secret = base64.RawURLEncoding.EncodeToString(raw)
	if perms = ExpandPerms(perms); len(perms) == 0 {
		perms = []string{PermPull}
	}
	if caches, err = scopeOne(accountID, caches, perms); err != nil {
		return "", nil, err
	}
	if !validTokenName(name) {
		return "", nil, ErrBadTokenName
	}
	t = &Token{AccountID: accountID, Name: name, Caches: caches, Perms: perms, Expires: expires, Created: time.Now().Unix()}
	err = db.write(func(tx *sql.Tx) error {
		if accountID != 0 {
			if err := lockAccount(tx, accountID); err != nil {
				return err
			}
		}
		return tx.QueryRow(
			`INSERT INTO tokens (account_id,name,hash,caches,perms,revoked,expires,created) VALUES (?,?,?,?,?,0,?,?) RETURNING id`,
			t.AccountID, t.Name, db.HashToken(secret), strings.Join(caches, ","), strings.Join(perms, ","), t.Expires, t.Created).Scan(&t.ID)
	})
	if err != nil {
		return "", nil, err
	}
	return secret, t, nil
}

const tokenCols = `t.id,t.account_id,COALESCE(a.slug,''),t.name,t.caches,t.perms,t.revoked,t.expires,t.created`
const tokenFrom = ` FROM tokens t LEFT JOIN accounts a ON a.id = t.account_id `

func (db *DB) ListTokens() ([]Token, error) {
	return db.listTokens(`SELECT ` + tokenCols + tokenFrom + `ORDER BY t.id`)
}

func (db *DB) HasTokens() (bool, error) {
	var has bool
	if err := db.r.QueryRow(`SELECT EXISTS (SELECT 1 FROM tokens)`).Scan(&has); err != nil {
		return false, fmt.Errorf("check for tokens: %w", err)
	}
	return has, nil
}

// ListAccountTokens lists tokens owned by one account.
func (db *DB) ListAccountTokens(accountID int64) ([]Token, error) {
	return db.listTokens(`SELECT `+tokenCols+tokenFrom+`WHERE t.account_id=? ORDER BY t.id`, accountID)
}

func (db *DB) listTokens(q string, args ...any) ([]Token, error) {
	rows, err := db.r.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func scanToken(row interface{ Scan(...any) error }) (*Token, error) {
	var t Token
	var caches, perms string
	var revoked int
	if err := row.Scan(&t.ID, &t.AccountID, &t.Account, &t.Name, &caches, &perms, &revoked, &t.Expires, &t.Created); err != nil {
		return nil, err
	}
	t.Caches = strings.Split(caches, ",")
	t.Perms = strings.Split(perms, ",")
	t.Revoked = revoked != 0
	return &t, nil
}

// Expired reports whether the token has a set expiry in the past.
func (t *Token) Expired(now int64) bool { return t.Expires != 0 && now >= t.Expires }

// GetToken fetches one token's metadata by id.
func (db *DB) GetToken(id int64) (*Token, error) {
	row := db.r.QueryRow(`SELECT `+tokenCols+tokenFrom+`WHERE t.id=?`, id)
	t, err := scanToken(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// UpdateToken rewrites a token's metadata (name, scope, perms, expiry). The
// secret itself is immutable — rotating credentials means a new token.
func (db *DB) UpdateToken(id int64, name string, caches, perms []string, expires int64) error {
	if !validTokenName(name) {
		return ErrBadTokenName
	}
	if perms = ExpandPerms(perms); len(perms) == 0 {
		perms = []string{PermPull}
	}
	var accountID int64
	if err := db.r.QueryRow(`SELECT account_id FROM tokens WHERE id=?`, id).Scan(&accountID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	var err error
	if caches, err = scopeOne(accountID, caches, perms); err != nil {
		return err
	}
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tokens SET name=?, caches=?, perms=?, expires=? WHERE id=?`,
			name, strings.Join(caches, ","), strings.Join(perms, ","), expires, id)
		return err
	})
}

// RevokeToken flags a token revoked by id. Revocation is immediate — the next
// request re-reads this row.
func (db *DB) RevokeToken(id int64) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tokens SET revoked=1 WHERE id=?`, id)
		return err
	})
}

const tokenByHashQuery = `SELECT ` + tokenCols + tokenFrom + `WHERE t.hash=?`

// TokenByHash fetches a token by the hash of its secret (see HashToken),
// whether or not it is still live.
func (db *DB) TokenByHash(hash string) (*Token, error) {
	t, err := scanToken(db.r.QueryRow(tokenByHashQuery, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// Live reports whether the token still grants anything.
func (t *Token) Live(now int64) bool { return !t.Revoked && !t.Expired(now) }

// lookupLive fetches a live (not revoked/expired) token by secret.
func (db *DB) lookupLive(secret string, now int64) (*Token, bool) {
	t, err := db.TokenByHash(db.HashToken(secret))
	if err != nil || !t.Live(now) {
		return nil, false
	}
	return t, true
}

// TokenBySecret resolves a live (not revoked/expired) token from its secret so
// a caller can describe itself — the read behind `xilo status`. Returns
// ok=false for an unknown, revoked or expired secret; never distinguishes
// which, so it is no oracle.
func (db *DB) TokenBySecret(secret string, now int64) (*Token, bool) {
	if secret == "" {
		return nil, false
	}
	return db.lookupLive(secret, now)
}

// Allows reports whether the token grants perm on account/cache. It does not
// ask whether the token is live.
func (t *Token) Allows(perm, account, cache string) bool {
	return slices.Contains(t.Perms, perm) && t.allowsCache(account, cache)
}

// allowsCache reports whether the token's single-cache scope is
// account/cache. Admin-only tokens store "*" but never reach here for cache
// access — admin grants no pull/push.
func (t *Token) allowsCache(account, cache string) bool {
	if len(t.Caches) != 1 {
		return false
	}
	if t.AccountID != 0 {
		return t.Account == account && t.Caches[0] == cache
	}
	return t.Caches[0] == account+"/"+cache
}

// scopeOne enforces the scope rule: a token is valid for exactly one cache.
// Admin-only (management) tokens have no cache scope and store "*" — the
// cache protocol never consults it.
func scopeOne(accountID int64, caches, perms []string) ([]string, error) {
	adminOnly := !slices.ContainsFunc(perms, func(p string) bool { return p != PermAdmin })
	if adminOnly {
		return []string{"*"}, nil
	}
	if len(caches) != 1 || caches[0] == "*" || strings.HasSuffix(caches[0], "/*") {
		return nil, fmt.Errorf("%w: name exactly one cache", ErrBadTokenScope)
	}
	c := caches[0]
	if accountID == 0 && !strings.Contains(c, "/") {
		return nil, fmt.Errorf("%w: an instance token takes account/cache, got %q", ErrBadTokenScope, c)
	}
	if accountID != 0 && strings.Contains(c, "/") {
		return nil, fmt.Errorf("%w: an account token takes a bare cache name, got %q", ErrBadTokenScope, c)
	}
	return caches, nil
}

// AuthorizeAdmin reports whether the secret is a live token carrying the
// "admin" perm — the gate for instance-wide management API calls.
func (db *DB) AuthorizeAdmin(secret string, now int64) bool {
	t, ok := db.lookupLive(secret, now)
	return ok && slices.Contains(t.Perms, PermAdmin)
}

// AuthorizeNS reports whether the secret grants a management perm
// (create / configure / destroy) for account/cache. A full
// "admin" token always passes.
func (db *DB) AuthorizeNS(secret, account, cache, perm string, now int64) bool {
	t, ok := db.lookupLive(secret, now)
	if !ok {
		return false
	}
	return slices.Contains(t.Perms, PermAdmin) || t.Allows(perm, account, cache)
}

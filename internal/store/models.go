package store

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/xilo/internal/narinfo"
)

var ErrNotFound = errors.New("not found")

// DefaultStorage is the blob backend a cache lands on unless moved, and the
// `caches.storage` column default. Named so the Go side and the schema can't
// drift apart.
const DefaultStorage = "default"

type Cache struct {
	ID        int64
	AccountID int64
	Account   string // account slug; substituter URL is /c/<Account>/<Name>
	Status    string
	Name      string
	Storage   string // named blob backend holding this cache's chunks
	Public    bool
	Priority  int
	Retention int64  // per-cache retention seconds; 0 = use global
	MaxBytes  int64  // per-cache storage cap (compressed); 0 = unlimited
	PubKey    string // "<name>:<base64 pub>"
	PrivKey   ed25519.PrivateKey
	Created   int64
}

// Ref is the cache's qualified name, "account/cache" — the shape used in
// URLs (under /c/), token scopes and the CLI.
func (c *Cache) Ref() string { return c.Account + "/" + c.Name }

func (c *Cache) KeyName() string { return narinfo.KeyName(c.PubKey) }

const cacheCols = `c.id,c.account_id,a.slug,a.status,c.name,c.storage,c.public,c.priority,c.retention,c.max_bytes,c.pubkey,c.privkey,c.created`

// The status filter lives in the JOIN so every cache read (GetCache,
// GetCacheByID, ListCaches, ListAccountCaches) treats a cache under a
// soft-deleted account as absent — public caches serve no token, so a missing
// filter would keep leaking a deleted account's caches to anonymous pulls.
const cacheFrom = ` FROM caches c JOIN accounts a ON a.id = c.account_id AND a.status<>` + sqlDeleted + ` `

type PathMeta struct {
	StorePath string
	NarHash   string // sha256:<base32>
	NarSize   uint64
	Deriver   string   // base name or ""
	Refs      []string // full store paths
}

type Path struct {
	PathMeta
	Chunks []string // chunk hashes, in NAR order
}

// ---- caches ----

const maxCacheName = 64

// ValidCacheName excludes every separator of the formats a cache name ends up
// in: a URL segment, a token's comma-joined scope, the signing key name in a
// narinfo and in the client's nix.conf.
func ValidCacheName(s string) bool {
	if s == "" || len(s) > maxCacheName || s[0] == '-' || s[0] == '.' {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool {
		letter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		digit := r >= '0' && r <= '9'
		return !letter && !digit && r != '-' && r != '_' && r != '.'
	})
}

var ErrBadCacheName = errors.New("cache names are 1 to 64 letters, digits, '-', '_' or '.', and do not start with '-' or '.'")

// Limits says whether a write is held to the account's plan.
type Limits int

const (
	NoLimits Limits = iota // the instance's own administration
	PlanLimits
)

type CacheSpec struct {
	Account  string
	Name     string
	Storage  string
	Public   bool
	Priority int
	Limits   Limits
}

// CreateCache creates a cache on the default storage, outside any plan.
func (db *DB) CreateCache(account, name string, public bool, priority int) (*Cache, error) {
	return db.AddCache(CacheSpec{Account: account, Name: name, Storage: DefaultStorage, Public: public, Priority: priority})
}

// AddCache creates a cache, and its account when that is missing. The cache
// starts with the instance's default retention.
func (db *DB) AddCache(spec CacheSpec) (*Cache, error) {
	if db.keyHost == "" {
		return nil, errKeyHostUnset
	}
	if !ValidCacheName(spec.Name) {
		return nil, ErrBadCacheName
	}
	retention := min(db.SettingInt(SettingCacheRetention), MaxRetention)
	if err := validCacheSettings(spec.Priority, retention, 0); err != nil {
		return nil, err
	}
	acc, err := db.EnsureAccount(spec.Account, KindOrg)
	if err != nil {
		return nil, err
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	c := &Cache{
		AccountID: acc.ID,
		Account:   acc.Slug,
		Name:      spec.Name,
		Storage:   spec.Storage,
		Public:    spec.Public,
		Priority:  spec.Priority,
		Retention: retention,
		PubKey:    narinfo.PublicKeyString(narinfo.CacheKeyName(db.keyHost, acc.Slug, spec.Name, 1), pub),
		PrivKey:   priv,
		Created:   time.Now().Unix(),
	}
	sealed, err := db.seal(c.PrivKey)
	if err != nil {
		return nil, err
	}
	err = db.write(func(tx *sql.Tx) error {
		if err := lockAccount(tx, c.AccountID); err != nil {
			return err
		}
		// Check the name before inserting, the way createUser does: the bare
		// UNIQUE violation is driver-specific text with no sentinel to match,
		// so the admin UI could only ever have shown it raw.
		var taken int
		if err := tx.QueryRow(`SELECT 1 FROM caches WHERE account_id=? AND name=?`, c.AccountID, c.Name).Scan(&taken); err == nil {
			return ErrNameTaken
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := tx.QueryRow(`SELECT status FROM accounts WHERE id=?`, c.AccountID).Scan(&c.Status); err != nil {
			return fmt.Errorf("account %d status: %w", c.AccountID, err)
		}
		if spec.Limits == PlanLimits {
			if err := checkQuota(context.Background(), tx, c.AccountID, ResourceCaches, 1, 0); err != nil {
				return err
			}
		}
		// RETURNING instead of LastInsertId — works on both SQLite and
		// Postgres (pgx does not implement LastInsertId).
		return tx.QueryRow(
			`INSERT INTO caches (account_id, name, storage, public, priority, retention, pubkey, privkey, created) VALUES (?,?,?,?,?,?,?,?,?) RETURNING id`,
			c.AccountID, c.Name, c.Storage, b2i(c.Public), c.Priority, c.Retention, c.PubKey, sealed, c.Created).Scan(&c.ID)
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (db *DB) scanCache(row interface{ Scan(...any) error }) (*Cache, error) {
	var c Cache
	var pub int
	var priv []byte
	if err := row.Scan(&c.ID, &c.AccountID, &c.Account, &c.Status, &c.Name, &c.Storage, &pub, &c.Priority, &c.Retention, &c.MaxBytes, &c.PubKey, &priv, &c.Created); err != nil {
		return nil, err
	}
	priv, err := db.unseal(priv)
	if err != nil {
		return nil, err
	}
	c.Public = pub != 0
	c.PrivKey = ed25519.PrivateKey(priv)
	return &c, nil
}

const cacheByRefQuery = `SELECT ` + cacheCols + cacheFrom + `WHERE a.slug=? AND c.name=?`

// GetCache resolves account/name.
func (db *DB) GetCache(ctx context.Context, account, name string) (*Cache, error) {
	row := db.r.QueryRowContext(ctx, cacheByRefQuery, account, name)
	c, err := db.scanCache(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

func (db *DB) ListCaches() ([]Cache, error) {
	return db.listCaches(`SELECT ` + cacheCols + cacheFrom + `ORDER BY a.slug, c.name`)
}

// ListAccountCaches lists one account's caches.
func (db *DB) ListAccountCaches(accountID int64) ([]Cache, error) {
	return db.listCaches(`SELECT `+cacheCols+cacheFrom+`WHERE c.account_id=? ORDER BY c.name`, accountID)
}

func (db *DB) listCaches(q string, args ...any) ([]Cache, error) {
	rows, err := db.r.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cache
	for rows.Next() {
		c, err := db.scanCache(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// MaxRetention is the longest a cache keeps a path before "forever" says it
// better.
const MaxRetention int64 = 100 * 365 * 24 * 60 * 60

var ErrBadCacheSettings = errors.New("priority is 0 to 2147483647, retention 0 to 100 years, and the size limit is not negative")

func validCacheSettings(priority int, retention, maxBytes int64) error {
	if priority < 0 || priority > math.MaxInt32 || retention < 0 || retention > MaxRetention || maxBytes < 0 {
		return ErrBadCacheSettings
	}
	return nil
}

// UpdateCache changes the mutable cache settings (visibility, priority,
// per-cache retention seconds, storage cap bytes).
func (db *DB) UpdateCache(id int64, public bool, priority int, retention, maxBytes int64) error {
	if err := validCacheSettings(priority, retention, maxBytes); err != nil {
		return err
	}
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE caches SET public=?, priority=?, retention=?, max_bytes=? WHERE id=?`,
			b2i(public), priority, retention, maxBytes, id)
		return err
	})
}

// SetCacheStorage assigns a cache's blob backend. Create-time only: moving an
// existing cache between storages would strand its chunks.
func (db *DB) SetCacheStorage(id int64, storage string) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE caches SET storage=? WHERE id=?`, storage, id)
		return err
	})
}

// GetCacheByID fetches a cache by row id.
func (db *DB) GetCacheByID(ctx context.Context, id int64) (*Cache, error) {
	row := db.r.QueryRowContext(ctx, `SELECT `+cacheCols+cacheFrom+`WHERE c.id=?`, id)
	c, err := db.scanCache(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

func (db *DB) RotateKey(ctx context.Context, id int64) (*Cache, error) {
	if db.keyHost == "" {
		return nil, errKeyHostUnset
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	sealed, err := db.seal(priv)
	if err != nil {
		return nil, err
	}
	err = db.write(func(tx *sql.Tx) error {
		var account, name, current string
		err := tx.QueryRow(`SELECT a.slug, c.name, c.pubkey FROM caches c JOIN accounts a ON a.id = c.account_id WHERE c.id=?`, id).Scan(&account, &name, &current)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("rotate key of cache %d: %w", id, err)
		}
		pubStr := narinfo.PublicKeyString(narinfo.NextCacheKeyName(db.keyHost, account, name, current), pub)
		_, err = tx.Exec(`UPDATE caches SET pubkey=?, privkey=? WHERE id=?`, pubStr, sealed, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return db.GetCacheByID(ctx, id)
}

// DeleteCache removes a cache and its path rows (ON DELETE CASCADE). Orphaned
// chunks are reclaimed by the next GC sweep. Tokens scoped to it are revoked, or
// they would open the next cache created under its name.
func (db *DB) DeleteCache(id int64) error {
	return db.write(func(tx *sql.Tx) error {
		var accountID int64
		var account, name string
		err := tx.QueryRow(`SELECT c.account_id, c.name, a.slug FROM caches c JOIN accounts a ON a.id = c.account_id WHERE c.id=?`, id).
			Scan(&accountID, &name, &account)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("look up cache %d: %w", id, err)
		}
		if _, err := tx.Exec(`DELETE FROM caches WHERE id=?`, id); err != nil {
			return fmt.Errorf("delete cache %s/%s: %w", account, name, err)
		}
		if _, err := tx.Exec(`UPDATE tokens SET revoked=1 WHERE (account_id=? AND caches=?) OR (account_id=0 AND caches=?)`,
			accountID, name, account+"/"+name); err != nil {
			return fmt.Errorf("revoke the tokens of cache %s/%s: %w", account, name, err)
		}
		return nil
	})
}

// ---- chunks ----

// PutChunk records a stored chunk (uncompressed + compressed sizes) in a
// named storage backend. Idempotent; a re-upload re-stamps created so the GC
// grace window restarts, and carries the fresh sizes, because the bytes now at
// the key are the frame that upload wrote (a client may compress the same chunk
// at a different level) and the zstd transfer path sums csize for its
// Content-Length.
func (db *DB) PutChunk(storage, hash string, size, csize int64, storageKey string, now int64) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO chunks (storage,hash,size,csize,storage_key,created) VALUES (?,?,?,?,?,?)
			 ON CONFLICT(storage,hash) DO UPDATE SET
			   size=excluded.size, csize=excluded.csize,
			   storage_key=excluded.storage_key, created=excluded.created`,
			storage, hash, size, csize, storageKey, now)
		return err
	})
}

// TouchChunks re-stamps created on existing chunks. Called whenever the server
// promises a pusher that these chunks are present (so it will skip uploading
// them) — the restarted grace window guarantees GC can't sweep them before the
// push registers its path.
func (db *DB) TouchChunks(storage string, hashes []string, now int64) error {
	if len(hashes) == 0 {
		return nil
	}
	return db.eachBatch(hashes, func(batch []string) error {
		return db.write(func(tx *sql.Tx) error {
			args := append([]any{now, storage}, toArgs(batch)...)
			_, err := tx.Exec(`UPDATE chunks SET created=? WHERE storage=? AND hash IN (`+placeholders(len(batch))+`)`, args...)
			return err
		})
	})
}

// The stamp only filters: with a plain comparison SQLite may pick the index on
// it and walk every stale path of the cache.
func touchPathsQuery(n int) string {
	return `UPDATE paths SET accessed=? WHERE cache_id=? AND +accessed<=? AND store_hash IN (` + placeholders(n) + `)`
}

// TouchPaths bumps the accessed time (LRU by last pull) of the paths whose
// recorded one is at least minAge seconds old.
func (db *DB) TouchPaths(cacheID int64, storeHashes []string, now, minAge int64) error {
	return db.eachBatch(storeHashes, func(batch []string) error {
		return db.write(func(tx *sql.Tx) error {
			_, err := tx.Exec(touchPathsQuery(len(batch)), append([]any{now, cacheID, now - minAge}, toArgs(batch)...)...)
			return err
		})
	})
}

// HasChunk reports whether a chunk row exists in a storage backend.
func (db *DB) HasChunk(storage, hash string) bool {
	var one int
	err := db.r.QueryRow(`SELECT 1 FROM chunks WHERE storage=? AND hash=?`, storage, hash).Scan(&one)
	return err == nil
}

// MissingChunks returns the subset of hashes not yet present in a storage
// backend (dedup is per-backend: a chunk in one storage cannot serve a cache
// on another).
func (db *DB) MissingChunks(ctx context.Context, storage string, hashes []string) ([]string, error) {
	present := map[string]bool{}
	err := db.eachBatch(hashes, func(batch []string) error {
		q := `SELECT hash FROM chunks WHERE storage=? AND hash IN (` + placeholders(len(batch)) + `)`
		return db.scanSetInto(ctx, present, q, append([]any{storage}, toArgs(batch)...)...)
	})
	if err != nil {
		return nil, err
	}
	return diff(hashes, present), nil
}

// CountChunks returns how many chunks a storage backend holds.
func (db *DB) CountChunks(storage string) (int64, error) {
	var n int64
	err := db.r.QueryRow(`SELECT COUNT(*) FROM chunks WHERE storage=?`, storage).Scan(&n)
	return n, err
}

// EachChunkHash streams every chunk hash in a storage backend to fn. Streamed
// rather than returned as a slice: the caller (the presence-filter builder)
// folds millions of hashes into a fixed-size bloom filter and never needs them
// all in memory at once.
func (db *DB) EachChunkHash(storage string, fn func(hash string) error) error {
	rows, err := db.r.Query(`SELECT hash FROM chunks WHERE storage=?`, storage)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return err
		}
		if err := fn(h); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ---- paths ----

// MissingPaths returns the subset of storeHashes not present in the cache.
func (db *DB) MissingPaths(cacheID int64, storeHashes []string) ([]string, error) {
	present := map[string]bool{}
	err := db.eachBatch(storeHashes, func(batch []string) error {
		q := `SELECT store_hash FROM paths WHERE cache_id=? AND store_hash IN (` + placeholders(len(batch)) + `)`
		return db.scanSetInto(context.Background(), present, q, append([]any{cacheID}, toArgs(batch)...)...)
	})
	if err != nil {
		return nil, err
	}
	return diff(storeHashes, present), nil
}

// AdoptCandidate is a path another cache on the same storage backend already
// holds, offered as a copy source: its chunks are already stored, so the
// pusher can skip the dump, the chunking and the upload entirely.
type AdoptCandidate struct {
	StoreHash string
	Account   string // source cache's account slug, for the pull-permission check
	Cache     string // source cache's name
	Public    bool   // source cache is public: anyone may pull it
	Path      Path
}

// AdoptCandidates finds paths with the given store hashes in *other* caches
// sharing the storage backend. A suspended account serves nothing, and being
// copied from is serving. Callers must still check that the row is the path the
// requester means and that they may pull the source cache.
func (db *DB) AdoptCandidates(storage string, excludeCacheID int64, storeHashes []string) ([]AdoptCandidate, error) {
	var out []AdoptCandidate
	err := db.eachBatch(storeHashes, func(batch []string) error {
		q := `SELECT p.store_hash,p.store_path,p.nar_hash,p.nar_size,p.deriver,p.refs,p.chunks,a.slug,c.name,c.public` +
			cacheFrom + `JOIN paths p ON p.cache_id = c.id
			 WHERE c.storage=? AND c.id<>? AND a.status<>? AND p.store_hash IN (` + placeholders(len(batch)) + `)`
		args := append([]any{storage, excludeCacheID, StatusSuspended}, toArgs(batch)...)
		rows, err := db.r.Query(q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cd AdoptCandidate
			var narSize int64
			var pub int // stored as INTEGER, like every other read of caches.public
			var refs, chunks string
			if err := rows.Scan(&cd.StoreHash, &cd.Path.StorePath, &cd.Path.NarHash, &narSize,
				&cd.Path.Deriver, &refs, &chunks, &cd.Account, &cd.Cache, &pub); err != nil {
				return err
			}
			cd.Public = pub != 0
			cd.Path.NarSize = uint64(narSize)
			cd.Path.Refs = splitLines(refs)
			cd.Path.Chunks = splitLines(chunks)
			out = append(out, cd)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PutPath registers a store path in a cache. store_hash is the 32-char hash part
// of the store path base name. It refuses with a QuotaError what the account's
// plan has no room for.
func (db *DB) PutPath(cacheID int64, storeHash string, p *Path) error {
	return db.write(func(tx *sql.Tx) error {
		var accountID, replaced int64
		err := tx.QueryRow(`SELECT account_id, COALESCE((SELECT nar_size FROM paths WHERE cache_id=caches.id AND store_hash=?),0)
			FROM caches WHERE id=?`, storeHash, cacheID).Scan(&accountID, &replaced)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("look up cache %d: %w", cacheID, err)
		}
		if err := lockAccount(tx, accountID); err != nil {
			return err
		}
		if err := checkQuota(context.Background(), tx, accountID, ResourceStorage, int64(p.NarSize), replaced); err != nil {
			return err
		}
		_, err = tx.Exec(
			`INSERT INTO paths (cache_id,store_hash,store_path,nar_hash,nar_size,deriver,refs,chunks,accessed)
			 VALUES (?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(cache_id,store_hash) DO UPDATE SET
			   store_path=excluded.store_path, nar_hash=excluded.nar_hash,
			   nar_size=excluded.nar_size, deriver=excluded.deriver,
			   refs=excluded.refs, chunks=excluded.chunks, accessed=excluded.accessed`,
			cacheID, storeHash, p.StorePath, p.NarHash, int64(p.NarSize), p.Deriver,
			strings.Join(p.Refs, "\n"), strings.Join(p.Chunks, "\n"), time.Now().Unix())
		return err
	})
}

// DeletePath removes one path row. Used when the store finds the chunk data
// behind a registered path is gone: a narinfo must not outlive its bytes.
func (db *DB) DeletePath(cacheID int64, storeHash string) error {
	return db.write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM paths WHERE cache_id=? AND store_hash=?`, cacheID, storeHash)
		return err
	})
}

func (db *DB) GetPath(ctx context.Context, cacheID int64, storeHash string) (*Path, error) {
	var p Path
	var chunks string
	if err := scanPathMeta(db.r.QueryRowContext(ctx, pathQuery, cacheID, storeHash), &p.PathMeta, &chunks); err != nil {
		return nil, err
	}
	p.Chunks = splitLines(chunks)
	return &p, nil
}

func (db *DB) GetPathMeta(ctx context.Context, cacheID int64, storeHash string) (*PathMeta, error) {
	var m PathMeta
	if err := scanPathMeta(db.r.QueryRowContext(ctx, pathMetaQuery, cacheID, storeHash), &m); err != nil {
		return nil, err
	}
	return &m, nil
}

const (
	pathMetaCols  = `store_path,nar_hash,nar_size,deriver,refs`
	pathMetaQuery = `SELECT ` + pathMetaCols + ` FROM paths WHERE cache_id=? AND store_hash=?`
	pathQuery     = `SELECT ` + pathMetaCols + `,chunks FROM paths WHERE cache_id=? AND store_hash=?`
)

func scanPathMeta(row *sql.Row, m *PathMeta, rest ...any) error {
	var narSize int64
	var refs string
	err := row.Scan(append([]any{&m.StorePath, &m.NarHash, &narSize, &m.Deriver, &refs}, rest...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	m.NarSize = uint64(narSize)
	m.Refs = splitLines(refs)
	return nil
}

// PathInfo is a dashboard listing row: the store path, its NAR size, and when
// it was last pulled.
type PathInfo struct {
	StorePath string
	NarSize   int64
	Accessed  int64
}

// fuzzyPattern turns a search term into a LIKE pattern that matches its
// characters in order with anything between ("ffx" → %f%f%x%). LIKE wildcards
// in the term are escaped. Lowercased so `lower(col) LIKE pattern` is
// case-insensitive on both SQLite and Postgres.
func fuzzyPattern(term string) string {
	var b strings.Builder
	b.WriteByte('%')
	for _, r := range strings.ToLower(term) {
		if r == '%' || r == '_' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
		b.WriteByte('%')
	}
	return b.String()
}

// substrPattern is fuzzyPattern's contiguous cousin: %term% with wildcards
// escaped, lowercased.
func substrPattern(term string) string {
	term = strings.ToLower(term)
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term)
	return "%" + esc + "%"
}

// SearchPaths lists a page of a cache's paths. The query is split on
// whitespace; every term must fuzzy-match the store path (characters in
// order, case-insensitive). sortKey (path|size|pulled) + sortDir (asc|desc)
// pick an explicit order; with no sortKey, substring hits rank above pure
// fuzzy ones and ties order by most recently pulled. total is the match
// count before limit/offset.
func (db *DB) SearchPaths(cacheID int64, q string, limit, offset int, sortKey, sortDir string) (paths []PathInfo, total int64, err error) {
	where := `cache_id=?`
	args := []any{cacheID}
	rank := `0`
	var rankArgs []any
	var rankSb488 strings.Builder
	var whereSb488 strings.Builder
	for term := range strings.FieldsSeq(q) {
		whereSb488.WriteString(` AND lower(store_path) LIKE ? ESCAPE '\'`)
		args = append(args, fuzzyPattern(term))
		// Portable substring test (instr() is SQLite-only).
		rankSb488.WriteString(` + (CASE WHEN lower(store_path) LIKE ? ESCAPE '\' THEN 1 ELSE 0 END)`)
		rankArgs = append(rankArgs, substrPattern(term))
	}
	rank += rankSb488.String()
	where += whereSb488.String()
	// Explicit column sort wins; otherwise fuzzy rank (when searching) then
	// recency. Column and direction come from a whitelist — never the query.
	dir := ` DESC`
	if sortDir == SortAsc {
		dir = ` ASC`
	}
	var order string
	switch sortKey {
	case SortByPath:
		// Order by the name after "/nix/store/<32-char-hash>-" (char 45) so
		// the column sorts by package name, not by hash noise.
		order = `lower(substr(store_path, 45))` + dir
		rankArgs = nil
	case SortBySize:
		order = `nar_size` + dir + `, accessed DESC`
		rankArgs = nil
	case SortByPulled:
		order = `accessed` + dir
		rankArgs = nil
	default:
		// A bare integer in ORDER BY is a column ordinal to SQLite, so the
		// rank expression is only included when there are search terms.
		order = `accessed DESC`
		if len(rankArgs) > 0 {
			order = `(` + rank + `) DESC, accessed DESC`
		}
	}
	// The total is its own query. As a `COUNT(*) OVER ()` window it rode along
	// with the page, which forced the whole matching set to be materialized —
	// so paging a large cache read every row it was not going to show, and no
	// index on the sort key could help. Counting separately lets the page
	// query stop at LIMIT.
	if err := db.r.QueryRow(`SELECT COUNT(*) FROM paths WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, rankArgs...)
	args = append(args, limit, offset)
	rows, err := db.r.Query(
		`SELECT store_path, nar_size, accessed
		   FROM paths
		  WHERE `+where+`
		  ORDER BY `+order+` LIMIT ? OFFSET ?`,
		args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var p PathInfo
		if err := rows.Scan(&p.StorePath, &p.NarSize, &p.Accessed); err != nil {
			return nil, 0, err
		}
		paths = append(paths, p)
	}
	return paths, total, rows.Err()
}

// ChunkKeys returns the storage keys for chunk hashes in a backend,
// preserving order. Batched (one query per ~batchVars hashes) instead of N+1
// point lookups.
func (db *DB) ChunkKeys(ctx context.Context, storage string, hashes []string) ([]ChunkRef, error) {
	byHash := make(map[string]ChunkRef, len(hashes))
	err := db.eachBatch(hashes, func(batch []string) error {
		q := `SELECT storage, hash, storage_key, size, csize FROM chunks WHERE storage=? AND hash IN (` + placeholders(len(batch)) + `)`
		rows, err := db.r.QueryContext(ctx, q, append([]any{storage}, toArgs(batch)...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c ChunkRef
			if err := rows.Scan(&c.Storage, &c.Hash, &c.Key, &c.Size, &c.CSize); err != nil {
				return err
			}
			byHash[c.Hash] = c
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := make([]ChunkRef, len(hashes))
	for i, h := range hashes {
		c, ok := byHash[h]
		if !ok {
			return nil, ErrNotFound
		}
		out[i] = c
	}
	return out, nil
}

// ---- helpers ----

func (db *DB) presentSet(table, col string, vals []string) (map[string]bool, error) {
	present := map[string]bool{}
	err := db.eachBatch(vals, func(batch []string) error {
		q := `SELECT ` + col + ` FROM ` + table + ` WHERE ` + col + ` IN (` + placeholders(len(batch)) + `)`
		return db.scanSetInto(context.Background(), present, q, toArgs(batch)...)
	})
	return present, err
}

// scanSetInto folds a query's single string column into set. Shared by every
// "which of these exist?" lookup (presentSet, MissingChunks, MissingPaths),
// which differ only in the query they run; batches merge into one
// caller-owned map so a huge hash list still allocates a single set.
func (db *DB) scanSetInto(ctx context.Context, set map[string]bool, q string, args ...any) error {
	rows, err := db.r.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return err
		}
		set[v] = true
	}
	return rows.Err()
}

// batchVars bounds placeholders per query, well under SQLite's
// SQLITE_MAX_VARIABLE_NUMBER (32766 in modernc), leaving room for extra args.
const batchVars = 900

// eachBatch calls fn on successive slices of items, each at most batchVars long.
func (db *DB) eachBatch(items []string, fn func([]string) error) error {
	for batch := range slices.Chunk(items, batchVars) {
		if err := fn(batch); err != nil {
			return err
		}
	}
	return nil
}

// eachIDBatch is eachBatch for int64 ids, keeping them native args —
// Postgres won't compare BIGINT columns against text parameters.
func (db *DB) eachIDBatch(ids []int64, fn func(args []any) error) error {
	for batch := range slices.Chunk(ids, batchVars) {
		args := make([]any, len(batch))
		for j, id := range batch {
			args[j] = id
		}
		if err := fn(args); err != nil {
			return err
		}
	}
	return nil
}

func toArgs(vals []string) []any {
	args := make([]any, len(vals))
	for i, v := range vals {
		args[i] = v
	}
	return args
}

func diff(all []string, present map[string]bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range all {
		if !present[v] && !seen[v] {
			out = append(out, v)
			seen[v] = true
		}
	}
	return out
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// seqLines is splitLines without the slice, for the full-table sweeps (GC,
// stats, fsck) that walk every path's chunk list and keep none of them.
func seqLines(s string) iter.Seq[string] {
	if s == "" {
		return func(func(string) bool) {}
	}
	return strings.SplitSeq(s, "\n")
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

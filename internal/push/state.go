package push

// Client-side push state: per-store-path chunk manifests and the server's chunk
// presence filter, cached under the user cache dir. Everything here is a pure
// optimization — a cold, empty or corrupt cache only costs work, never
// correctness, so every function fails silently.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/stubbedev/xilo/internal/bloom"
	"github.com/stubbedev/xilo/internal/chunk"
	"github.com/stubbedev/xilo/internal/narinfo"
)

// manifestMaxAge prunes manifests untouched for this long. Store paths are
// immutable so a manifest never goes stale, but a build machine churns through
// paths it will never push again.
const manifestMaxAge = 30 * 24 * time.Hour

// Environment variables that change how a push works on this machine.
const (
	EnvCacheDir     = "XILO_CACHE_DIR"
	EnvExternalDump = "XILO_EXTERNAL_DUMP"
)

const filterDir = "filters"

// StateDir is where the client caches manifests and filters. XILO_CACHE_DIR
// overrides it (tests, CI, read-only HOME); empty disables caching entirely.
func StateDir() string {
	if d := os.Getenv(EnvCacheDir); d != "" {
		return d
	}
	d, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "xilo")
}

// manifestDir namespaces manifests by chunking params: the same NAR splits into
// a different chunk list under different params, and params are server-dictated.
func manifestDir(p chunk.Params) string {
	d := StateDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "manifests", fmt.Sprintf("%d-%d-%d", p.MinSize, p.AvgSize, p.MaxSize))
}

// loadManifest returns the cached chunk list (in NAR order) for a store path,
// or nil. A hit means the whole dump + chunk pass can be skipped: put-path
// either accepts the list or answers 409, and the caller falls back.
//
// The NAR hash is part of the key, not just the path: an input-addressed path
// that was GC'd and rebuilt non-reproducibly keeps its store hash while its
// bytes change, and reusing the old chunk list for it would register a path
// whose contents don't match the NAR hash being claimed.
func loadManifest(p chunk.Params, storeHash, narHash string) []string {
	dir := manifestDir(p)
	if dir == "" || !narinfo.ValidStoreHash(storeHash) || narHash == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(dir, storeHash))
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 || lines[0] != narHash {
		return nil // different contents (or a pre-NAR-hash file): re-chunk
	}
	for _, l := range lines[1:] {
		if !validChunkHash(l) {
			return nil // truncated or garbage file: ignore the whole thing
		}
	}
	return lines[1:]
}

func saveManifest(p chunk.Params, storeHash, narHash string, chunks []string) {
	dir := manifestDir(p)
	if dir == "" || !narinfo.ValidStoreHash(storeHash) || narHash == "" || len(chunks) == 0 {
		return
	}
	if strings.ContainsAny(narHash, "\n\r") {
		return
	}
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	body := narHash + "\n" + strings.Join(chunks, "\n")
	_ = WriteFileAtomic(filepath.Join(dir, storeHash), []byte(body), stateFileMode)
}

// pruneState drops manifests older than manifestMaxAge, at most once a day
// (tracked by the mtime of a stamp file). Called from Push in the background.
func pruneState(p chunk.Params) {
	dir := manifestDir(p)
	if dir == "" {
		return
	}
	stamp := filepath.Join(dir, ".pruned")
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		return
	}
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	_ = WriteFileAtomic(stamp, nil, stateFileMode)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-manifestMaxAge)
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || !narinfo.ValidStoreHash(e.Name()) || fi.ModTime().After(cutoff) {
			continue
		}
		os.Remove(filepath.Join(dir, e.Name()))
	}
}

// logMax caps the detached-push log: it is append-only across runs, and a
// build machine pushing all day would otherwise grow it forever. Truncated (not
// rotated) — it is a debugging aid, not an audit trail.
const logMax = 4 << 20

// OpenLog opens the log a detached push writes to, creating the state dir and
// truncating the file if it has outgrown logMax. Returns the file and its path.
func OpenLog() (*os.File, string, error) {
	dir := StateDir()
	if dir == "" {
		return nil, "", errors.New("no user cache directory for the push log")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	path := filepath.Join(dir, "push.log")
	if fi, err := os.Stat(path); err == nil && fi.Size() > logMax {
		os.Remove(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, "", err
	}
	return f, path, nil
}

// ---- chunk presence filter ----

// StateKey names an on-disk state file kept per server, cache and whatever else
// it depends on. Hashed: a base URL is not a filename.
func StateKey(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// cachedFilter returns the stored filter body, its ETag, and how long ago it
// was fetched. A body with no ETag is still usable — just not revalidatable.
func cachedFilter(key string) (body []byte, etag string, age time.Duration) {
	dir := StateDir()
	if dir == "" {
		return nil, "", 0
	}
	path := filepath.Join(dir, filterDir, key)
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, "", 0
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, "", 0
	}
	tag, _ := os.ReadFile(path + ".etag")
	return body, strings.TrimSpace(string(tag)), time.Since(fi.ModTime())
}

func saveFilter(key, etag string, body []byte) {
	dir := StateDir()
	if dir == "" {
		return
	}
	dir = filepath.Join(dir, filterDir)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	path := filepath.Join(dir, key)
	_ = WriteFileAtomic(path, body, stateFileMode)
	_ = WriteFileAtomic(path+".etag", []byte(etag), stateFileMode)
}

// touchFilter marks a revalidated (304) copy as fresh so the next push inside
// the freshness window skips the request entirely.
func touchFilter(key string) {
	dir := StateDir()
	if dir == "" {
		return
	}
	now := time.Now()
	os.Chtimes(filepath.Join(dir, filterDir, key), now, now)
}

func parseFilter(body []byte) *bloom.Filter {
	if len(body) == 0 {
		return nil
	}
	f, err := bloom.Unmarshal(body)
	if err != nil {
		return nil
	}
	return f
}

// ---- helpers ----

const stateFileMode os.FileMode = 0o600

// WriteFileAtomic writes via a temp file + rename so a killed process (or two
// concurrent ones) can never leave a half-written file behind, and nobody can
// read the contents before they carry perm. A symlink keeps pointing where it
// did; its target is what gets replaced.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	err = errors.Join(werr, tmp.Chmod(perm), tmp.Close())
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, errors.Join(err, os.Remove(name)))
	}
	return nil
}

func validChunkHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Package config defines xilo's YAML config. Every field's doc comment becomes
// the description in the generated JSON schema (see `just sync-schema`), so the
// struct is the single source of truth for both runtime config and editor
// hinting. Keep comments user-facing.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/stubbedev/xilo/internal/mail"
)

// SMTP configures the transactional-email relay (any provider — Brevo,
// Mailgun, SES-SMTP, Postmark…). Empty host disables mail. Mirrors
// mail.Config so it lives in this package (the schema generator flattens
// same-package structs).
type SMTP struct {
	// Relay host, e.g. "smtp-relay.brevo.com". Empty = mail disabled.
	Host string `yaml:"host" json:"host"`
	// Submission port; 587 (STARTTLS) is standard.
	Port int `yaml:"port" json:"port"`
	// SMTP username (Brevo: your account login).
	Username string `yaml:"username" json:"username"`
	// SMTP password / API key. Overridable with XILO_SMTP_PASSWORD.
	Password string `yaml:"password" json:"password"`
	// From address, e.g. "Xilo <cache@example.com>" — a sender your relay allows.
	From string `yaml:"from" json:"from"`
}

// Mail converts to the mailer's config (identical field layout).
func (c SMTP) Mail() mail.Config { return mail.Config(c) }

// Config is the root of xilo.yaml.
type Config struct {
	// Address the server listens on, host:port. Empty host = all interfaces.
	Listen string `yaml:"listen" json:"listen"`
	// Public base URL clients reach this cache at, e.g.
	// "https://cache.example.com". Used to render setup snippets in the admin
	// UI, and its host prefixes the name of every signing key a cache is given
	// ("cache.example.com/<account>/<cache>-1"). Defaults to
	// http://localhost<listen> when empty.
	BaseURL string `yaml:"base_url" json:"base_url"`
	keyHost string
	// Directory for the metadata database (and local storage, unless
	// storage.local.root is set). Created if missing.
	DataDir string `yaml:"data_dir" json:"data_dir"`
	// Metadata database settings. Defaults to a zero-config SQLite file in
	// data_dir; point at PostgreSQL for large multi-writer deployments.
	Database Database `yaml:"database" json:"database"`
	// Outbound transactional email (registration/approval/membership
	// notices). Empty host = mail disabled; everything keeps working, users
	// just get no emails.
	SMTP SMTP `yaml:"smtp" json:"smtp"`
	// Self-service mode: lets people sign themselves up (governed by the
	// instance settings in the dashboard), offers plans with quotas, and lets
	// users create their own organizations. Off (default) = the admin creates
	// every user and organization.
	//
	// This does NOT switch the product between single- and multi-tenant:
	// accounts, organizations and per-cache token scopes exist either way.
	// Only who may create users and organizations changes.
	SelfService bool `yaml:"self_service" json:"self_service"`
	// Deprecated: the old name for self_service, still honored so existing
	// configs keep working. It was misread as "turn multi-tenancy off",
	// which it never did.
	MultiTenant bool `yaml:"multi_tenant" json:"multi_tenant,omitempty"`
	// Admin dashboard settings.
	Admin Admin `yaml:"admin" json:"admin"`
	// Where chunk bytes are stored (the backend named "default").
	Storage Storage `yaml:"storage" json:"storage"`
	// Additional named blob backends. Each cache is pinned to one backend at
	// creation; chunk dedup is per-backend.
	Storages map[string]Storage `yaml:"storages" json:"storages,omitempty"`
	// Which backend newly created caches use when none is specified.
	// Defaults to "default" (the storage: block above).
	DefaultStorage string `yaml:"default_storage" json:"default_storage,omitempty"`
	// Content-defined chunking parameters (server-dictated; push clients fetch
	// these so every client chunks identically and dedup stays global).
	Chunking Chunking `yaml:"chunking" json:"chunking"`
	// At-rest chunk compression.
	Compression Compression `yaml:"compression" json:"compression"`
	// Background garbage collection.
	GC GC `yaml:"gc" json:"gc"`
	// Background consistency check of chunk rows against stored bytes.
	Fsck Fsck `yaml:"fsck" json:"fsck"`
	// Recommended parallel uploads advertised to push clients. 0 = auto
	// (number of CPUs). Clients use this unless overridden with --jobs.
	Parallelism int `yaml:"parallelism" json:"parallelism"`
	// Upstream cache signing-key names (e.g. "cache.nixos.org-1"). Paths signed
	// by any of these are skipped on push — no point re-caching nixpkgs. Sent to
	// clients so the skip is automatic.
	UpstreamKeys []string `yaml:"upstream_keys" json:"upstream_keys"`
	// Number of trusted reverse-proxy hops in front of xilo. The real client
	// IP for rate limiting is read as the Nth-from-last entry of
	// X-Forwarded-For (the entry your proxy appends), so a client cannot forge
	// it by sending its own leftmost entries. 0 (default) trusts one colocated
	// proxy; set 2+ for chained proxies (each must append, not overwrite, XFF);
	// -1 disables proxy trust entirely and keys on the raw socket peer.
	TrustedProxyHops int `yaml:"trusted_proxy_hops" json:"trusted_proxy_hops"`
	// Networks (CIDR, or a single address) a reverse proxy may connect from.
	// Only a peer in one of them has its X-Forwarded-For or X-Real-IP believed.
	// Empty = any loopback, private or link-local address, which on a shared
	// network lets every neighbour name its own IP; list the proxy's address
	// there instead.
	TrustedProxies []string `yaml:"trusted_proxies" json:"trusted_proxies"`
	proxyPrefixes  []netip.Prefix
	// Security hardening.
	Security Security `yaml:"security" json:"security"`
	// Server-wide storage limits.
	Limits Limits `yaml:"limits" json:"limits"`
	// Request logging: "full" logs every request (default), "quiet" logs only
	// errors (status >= 400) and slow requests (> 1s). At tens of thousands of
	// requests/second the synchronous log write is measurable — flip to quiet
	// on busy production instances.
	Logging string `yaml:"logging" json:"logging" jsonschema:"enum=full,enum=quiet"`
	// Commit durability: "normal" (default; no fsync per commit — power loss
	// can drop the last few acknowledged pushes, which heal on the next run)
	// or "full" (fsync every commit; acknowledged pushes survive power loss
	// at a per-write latency cost).
	Durability string `yaml:"durability" json:"durability" jsonschema:"enum=normal,enum=full"`
}

// Database selects the metadata store.
type Database struct {
	// Connection URL. Empty (default) = SQLite at <data_dir>/xilo.db.
	// "postgres://user:pass@host/db" switches to PostgreSQL — recommended when
	// running at larger scale than a personal cache. Overridable with
	// XILO_DATABASE_URL (preferred for credentials).
	URL string `yaml:"url" json:"url"`
	// Salt is the stable secret behind all database encryption: cache signing
	// keys and TOTP secrets are encrypted at rest with a key derived from it,
	// and token hashes are keyed with it. Optional — empty stores them
	// unencrypted. Once set it must never change: a different salt cannot
	// decrypt existing rows and invalidates every issued token. Overridable
	// with XILO_SALT (preferred for secrets).
	Salt string `yaml:"salt" json:"salt,omitempty"`
}

// Postgres reports whether the configured database is PostgreSQL.
func (d Database) Postgres() bool {
	return strings.HasPrefix(d.URL, "postgres://") || strings.HasPrefix(d.URL, "postgresql://")
}

// Limits caps total storage. Per-cache caps are set per cache in the dashboard.
type Limits struct {
	// Total stored (compressed) size across all caches before least-recently-
	// pulled paths are evicted. Human sizes: "500GB", "2TB", "100MB". Empty or
	// "0" = unlimited.
	Total string `yaml:"total" json:"total"`
}

// TotalBytes parses Limits.Total; 0 means unlimited or unparseable.
func (l Limits) TotalBytes() int64 {
	n, _ := ParseBytes(l.Total)
	return n
}

// ParseBytes parses "500GB"/"2TB"/"1024" (binary KiB/MiB/… units) into bytes.
func ParseBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	units := []struct {
		suffix string
		mult   int64
	}{
		{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
		{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
		{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1},
	}
	up := strings.ToUpper(s)
	for _, u := range units {
		if strings.HasSuffix(up, u.suffix) {
			num := strings.TrimSpace(up[:len(up)-len(u.suffix)])
			f, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, fmt.Errorf("bad size %q: %w", s, err)
			}
			// A size is a finite, non-negative number of bytes. Without this
			// "-1K" parsed to -1024, and "NaNMB" or "1e309T" converted to an
			// implementation-defined int64: a limits.total typo then became
			// either "unlimited" or "refuse every push" depending on which
			// side of a comparison it landed, with nothing said either way.
			// (Found by FuzzParseBytes.)
			total := f * float64(u.mult)
			if math.IsNaN(total) || math.IsInf(total, 0) || total < 0 || total > math.MaxInt64 {
				return 0, fmt.Errorf("bad size %q: not a byte count", s)
			}
			return int64(total), nil
		}
	}
	n, err := strconv.ParseInt(up, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad size %q", s)
	}
	if n < 0 {
		return 0, fmt.Errorf("bad size %q: not a byte count", s)
	}
	return n, nil
}

// Security configures upload verification and bootstrap behavior.
type Security struct {
	// Skip reassembling + hashing uploaded chunks against the claimed NarHash on
	// push. Verification is proof-of-possession: without the real NAR a client
	// can't produce a chunk list that hashes correctly, so it can't claim
	// another tenant's path. Leave false unless you need the throughput.
	SkipUploadVerify bool `yaml:"skip_upload_verify" json:"skip_upload_verify"`
	// Allow anonymous push before the first token exists. Convenient for a
	// trusted single-user setup, but on a fresh public deploy it means anyone
	// can push until you mint a token. Default false: push requires a token.
	AllowOpenBootstrap bool `yaml:"allow_open_bootstrap" json:"allow_open_bootstrap"`
}

// Chunking tunes FastCDC. Smaller average size = better dedup, more overhead.
type Chunking struct {
	// Minimum chunk size in bytes.
	MinSize int `yaml:"min_size" json:"min_size"`
	// Target average chunk size in bytes.
	AvgSize int `yaml:"avg_size" json:"avg_size"`
	// Maximum chunk size in bytes.
	MaxSize int `yaml:"max_size" json:"max_size"`
	// NARs smaller than this are stored as a single chunk (skip CDC overhead).
	NarThreshold int `yaml:"nar_threshold" json:"nar_threshold"`
}

// Compression configures how chunks are compressed at rest (zstd only —
// no-dep, and high levels rival xz).
type Compression struct {
	// zstd level: "fastest", "default", "better", or "best".
	Level string `yaml:"level" json:"level" jsonschema:"enum=fastest,enum=default,enum=better,enum=best"`
}

// GC configures the background sweeper. Durations are Go strings ("12h", "30m").
type GC struct {
	// How often to sweep unreferenced chunks. Empty/"0" disables.
	Interval string `yaml:"interval" json:"interval"`
	// Evict store paths not pulled within this window before sweeping.
	// Empty/"0" disables time-based eviction. Per-cache retention overrides this.
	Retention string `yaml:"retention" json:"retention"`
	// Grace window: chunks created more recently than this are never swept, so
	// a chunk uploaded during an in-flight push is never collected before its
	// path is registered. Must exceed your longest single push. Default 1h.
	Grace string `yaml:"grace" json:"grace"`
	// Delete activity entries older than this on each sweep. Empty defaults
	// to one year ("8760h"); "0" keeps entries forever.
	AuditRetention string `yaml:"audit_retention" json:"audit_retention"`
	// Free-space floor for local storage backends, as a share of the
	// filesystem ("10%") or a size ("50GB"). When a sweep finds less free
	// space than this, it evicts least-recently-pulled paths stored on that
	// backend until enough is reclaimable, then sweeps their chunks.
	// Empty/"0" disables it.
	MinFree string `yaml:"min_free" json:"min_free"`
}

// Fsck configures the background pass that verifies chunk rows against the
// bytes behind them. Off by default: the check costs one stat (local) or one
// HEAD (S3) per stored chunk, and reading every byte with Content enabled costs
// the whole store.
type Fsck struct {
	// How often to run the pass. Empty/"0" (default) never runs it.
	Interval string `yaml:"interval" json:"interval"`
	// Re-hash every blob, not only confirm it exists. Catches corruption an
	// existence check cannot see; reads every byte of every backend.
	Content bool `yaml:"content" json:"content"`
	// Drop the rows of confirmed-bad chunks and the paths referencing them, so
	// a re-push restores them. Only a confirmed absence or corruption counts:
	// an unreachable backend aborts the pass instead.
	Repair bool `yaml:"repair" json:"repair"`
}

// FsckPolicy is the fsck block parsed, validated once when the config loads.
type FsckPolicy struct {
	Interval time.Duration
	Content  bool
	Repair   bool
}

// Policy parses the fsck block. Empty or "0" disables the interval.
func (f Fsck) Policy() (FsckPolicy, error) {
	interval, err := parseDuration(f.Interval)
	if err != nil {
		return FsckPolicy{}, fmt.Errorf("fsck.interval: %w", err)
	}
	return FsckPolicy{Interval: interval, Content: f.Content, Repair: f.Repair}, nil
}

// GCPolicy is the gc block parsed: every duration and the free-space floor,
// validated once when the config loads.
type GCPolicy struct {
	Interval       time.Duration
	Retention      time.Duration
	Grace          time.Duration
	AuditRetention time.Duration
	MinFree        FreeFloor
}

// Policy parses the gc block. Empty or "0" disables a duration.
func (g GC) Policy() (GCPolicy, error) {
	var p GCPolicy
	for _, d := range []struct {
		key string
		raw string
		out *time.Duration
	}{
		{"gc.interval", g.Interval, &p.Interval},
		{"gc.retention", g.Retention, &p.Retention},
		{"gc.grace", g.Grace, &p.Grace},
		{"gc.audit_retention", g.AuditRetention, &p.AuditRetention},
	} {
		v, err := parseDuration(d.raw)
		if err != nil {
			return GCPolicy{}, fmt.Errorf("%s: %w", d.key, err)
		}
		*d.out = v
	}
	floor, err := ParseFreeFloor(g.MinFree)
	if err != nil {
		return GCPolicy{}, fmt.Errorf("gc.min_free: %w", err)
	}
	p.MinFree = floor
	return p, nil
}

func parseDuration(s string) (time.Duration, error) {
	if s == "" || s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("bad duration %q: %w", s, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("bad duration %q: negative", s)
	}
	return d, nil
}

// FreeFloor is the free space a filesystem must keep: a share of its size or
// an absolute byte count. The zero value is no floor.
type FreeFloor struct {
	percent float64
	bytes   int64
}

// ParseFreeFloor parses "10%" or a size such as "50GB". Empty or "0" is no floor.
func ParseFreeFloor(s string) (FreeFloor, error) {
	s = strings.TrimSpace(s)
	if num, ok := strings.CutSuffix(s, "%"); ok {
		f, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
		if err != nil || math.IsNaN(f) || f <= 0 || f >= 100 {
			return FreeFloor{}, fmt.Errorf("bad share %q: want a percentage above 0 and below 100", s)
		}
		return FreeFloor{percent: f}, nil
	}
	n, err := ParseBytes(s)
	if err != nil {
		return FreeFloor{}, err
	}
	return FreeFloor{bytes: n}, nil
}

// Set reports whether there is a floor at all.
func (f FreeFloor) Set() bool { return f.percent > 0 || f.bytes > 0 }

// Bytes is the floor on a filesystem of the given total size.
func (f FreeFloor) Bytes(total uint64) uint64 {
	if f.percent > 0 {
		return uint64(float64(total) * f.percent / 100)
	}
	return uint64(f.bytes)
}

// Admin configures the management dashboard.
type Admin struct {
	// Password for the admin dashboard. Overridable at runtime with
	// XILO_ADMIN_PASSWORD (preferred for secrets / Docker).
	Password string `yaml:"password" json:"password"`
}

// Storage selects and configures the chunk blob backend.
type Storage struct {
	// Backend: "local" (filesystem) or "s3" (any S3-compatible bucket).
	Backend string `yaml:"backend" json:"backend" jsonschema:"enum=local,enum=s3"`
	// Local filesystem backend settings (used when backend=local).
	Local Local `yaml:"local" json:"local"`
	// S3 backend settings (used when backend=s3).
	S3 S3 `yaml:"s3" json:"s3"`
}

// Local is the filesystem storage backend.
type Local struct {
	// Root directory for stored chunks. Defaults to <data_dir>/storage.
	Root string `yaml:"root" json:"root"`
}

// S3 is the S3-compatible storage backend. Every field is overridable from the
// environment (XILO_S3_*) so a Docker deployment needs no config file.
type S3 struct {
	// S3 endpoint host:port, e.g. "s3.amazonaws.com" or "minio.local:9000".
	// Overridable with XILO_S3_ENDPOINT.
	Endpoint string `yaml:"endpoint" json:"endpoint"`
	// Bucket name. Must already exist. Overridable with XILO_S3_BUCKET;
	// setting it via env also selects the s3 backend unless the config file
	// says otherwise.
	Bucket string `yaml:"bucket" json:"bucket"`
	// Region, e.g. "us-east-1". Optional for MinIO. Overridable with XILO_S3_REGION.
	Region string `yaml:"region" json:"region"`
	// Access key. Overridable with XILO_S3_ACCESS_KEY.
	AccessKey string `yaml:"access_key" json:"access_key"`
	// Secret key. Overridable with XILO_S3_SECRET_KEY.
	SecretKey string `yaml:"secret_key" json:"secret_key"`
	// Use plain HTTP instead of TLS (for local MinIO). Default false.
	// Overridable with XILO_S3_INSECURE=true.
	Insecure bool `yaml:"insecure" json:"insecure"`
}

// StorageMap returns every configured blob backend by name: "default" (the
// storage: block) plus the storages: entries.
func (c *Config) StorageMap() map[string]Storage {
	m := map[string]Storage{"default": c.Storage}
	maps.Copy(m, c.Storages)
	return m
}

// DBPath is the sqlite file path derived from DataDir.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "xilo.db") }

// unknownSettings names the keys no field reads. A misspelt database.salt would
// otherwise store every signing key unencrypted without a word.
func unknownSettings(data []byte) []string {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if typeErr, ok := errors.AsType[*yaml.TypeError](dec.Decode(&Config{})); ok {
		return typeErr.Errors
	}
	return nil
}

// Values of the settings that take one of a few words.
const (
	BackendLocal = "local"
	BackendS3    = "s3"

	LoggingFull  = "full"
	LoggingQuiet = "quiet"

	DurabilityNormal = "normal"
	DurabilityFull   = "full"
)

// Environment variables that override the file.
const (
	EnvListen        = "XILO_LISTEN"
	EnvBaseURL       = "XILO_BASE_URL"
	EnvDataDir       = "XILO_DATA_DIR"
	EnvAdminPassword = "XILO_ADMIN_PASSWORD"
	EnvSalt          = "XILO_SALT"
	EnvDatabaseURL   = "XILO_DATABASE_URL"
	EnvSMTPPassword  = "XILO_SMTP_PASSWORD"
	EnvS3Endpoint    = "XILO_S3_ENDPOINT"
	EnvS3Bucket      = "XILO_S3_BUCKET"
	EnvS3Region      = "XILO_S3_REGION"
	EnvS3Insecure    = "XILO_S3_INSECURE"
	EnvS3AccessKey   = "XILO_S3_ACCESS_KEY"
	EnvS3SecretKey   = "XILO_S3_SECRET_KEY"

	// The credentials of a backend under storages: envStoragePrefix, its name,
	// then the suffix.
	envStoragePrefix     = "XILO_STORAGE_"
	envStorageAccessKeys = "_S3_ACCESS_KEY"
	envStorageSecretKeys = "_S3_SECRET_KEY"
)

// Load reads a YAML config file, applies defaults, then env overrides for
// secrets. An empty path means there is no file: defaults and env still yield a
// usable config.
func Load(path string) (*Config, error) {
	c := &Config{}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading config: %w", err)
		}
		if err := yaml.Unmarshal(data, c); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", path, err)
		}
		if unknown := unknownSettings(data); len(unknown) > 0 {
			log.Printf("%s: ignored settings xilo does not have: %s", path, strings.Join(unknown, "; "))
		}
	}
	c.applyEnv()      // env first, so derived defaults build on overridden values
	c.applyDefaults() // fills anything still empty
	return c, c.validate()
}

func (c *Config) applyDefaults() {
	if c.MultiTenant {
		c.SelfService = true // deprecated alias
	}
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.DataDir == "" {
		c.DataDir = "./data"
	}
	if c.BaseURL == "" {
		c.BaseURL = "http://localhost" + c.Listen
	}
	if c.Storage.Backend == "" {
		c.Storage.Backend = BackendLocal
	}
	if c.Storage.Local.Root == "" {
		c.Storage.Local.Root = filepath.Join(c.DataDir, "storage")
	}
	if c.Chunking.MinSize == 0 {
		c.Chunking.MinSize = 64 << 10
	}
	if c.Chunking.AvgSize == 0 {
		c.Chunking.AvgSize = 256 << 10
	}
	if c.Chunking.MaxSize == 0 {
		c.Chunking.MaxSize = 1 << 20
	}
	if c.Chunking.NarThreshold == 0 {
		c.Chunking.NarThreshold = c.Chunking.MinSize
	}
	if c.Compression.Level == "" {
		c.Compression.Level = "default"
	}
	if c.Parallelism <= 0 {
		// Pushes are network-bound: to keep the uplink full and the server's
		// upload slots (2×NumCPU) busy, clients need several in-flight chunks
		// per core to hide RTT. NumCPU alone left a fast link idle waiting on
		// round-trips. Server-side CPU is separately gated by uploadSem.
		c.Parallelism = 4 * runtime.NumCPU()
	}
	if c.GC.Grace == "" {
		c.GC.Grace = "1h"
	}
	if c.GC.AuditRetention == "" {
		c.GC.AuditRetention = "8760h" // one year
	}
	if c.DefaultStorage == "" {
		c.DefaultStorage = "default"
	}
	// Named local backends need explicit roots — deriving them all from
	// data_dir would silently share one directory.
	for name, s := range c.Storages {
		if s.Backend == "" {
			s.Backend = BackendLocal
		}
		if s.Backend == BackendLocal && s.Local.Root == "" {
			s.Local.Root = filepath.Join(c.DataDir, "storage-"+name)
		}
		c.Storages[name] = s
	}
	if c.Logging == "" {
		c.Logging = LoggingFull
	}
	if c.Durability == "" {
		c.Durability = DurabilityNormal
	}
}

func (c *Config) applyEnv() {
	if v := os.Getenv(EnvAdminPassword); v != "" {
		c.Admin.Password = v
	}
	if v := os.Getenv(EnvS3AccessKey); v != "" {
		c.Storage.S3.AccessKey = v
	}
	if v := os.Getenv(EnvS3SecretKey); v != "" {
		c.Storage.S3.SecretKey = v
	}
	for name, st := range c.Storages {
		prefix := envStoragePrefix + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		if v := os.Getenv(prefix + envStorageAccessKeys); v != "" {
			st.S3.AccessKey = v
		}
		if v := os.Getenv(prefix + envStorageSecretKeys); v != "" {
			st.S3.SecretKey = v
		}
		c.Storages[name] = st
	}
	if v := os.Getenv(EnvS3Endpoint); v != "" {
		c.Storage.S3.Endpoint = v
	}
	if v := os.Getenv(EnvS3Bucket); v != "" {
		c.Storage.S3.Bucket = v
		// A bucket from the environment means "use S3" — unless the config
		// file explicitly chose a backend.
		if c.Storage.Backend == "" {
			c.Storage.Backend = BackendS3
		}
	}
	if v := os.Getenv(EnvS3Region); v != "" {
		c.Storage.S3.Region = v
	}
	if v := os.Getenv(EnvS3Insecure); v == "true" || v == "1" {
		c.Storage.S3.Insecure = true
	}
	if v := os.Getenv(EnvListen); v != "" {
		c.Listen = v
	}
	if v := os.Getenv(EnvBaseURL); v != "" {
		c.BaseURL = v
	}
	if v := os.Getenv(EnvDataDir); v != "" {
		c.DataDir = v
	}
	if v := os.Getenv(EnvDatabaseURL); v != "" {
		c.Database.URL = v
	}
	if v := os.Getenv(EnvSalt); v != "" {
		c.Database.Salt = v
	}
	if v := os.Getenv(EnvSMTPPassword); v != "" {
		c.SMTP.Password = v
	}
}

func (c *Config) KeyHost() string { return c.keyHost }

var localNetworks = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// ProxyNetworks are the networks whose forwarding headers are believed.
func (c *Config) ProxyNetworks() []netip.Prefix {
	if len(c.proxyPrefixes) == 0 {
		return localNetworks
	}
	return c.proxyPrefixes
}

func parseNetwork(s string) (netip.Prefix, error) {
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Prefix(addr.BitLen())
	}
	p, err := netip.ParsePrefix(s)
	return p.Masked(), err
}

func (c *Config) validate() error {
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return fmt.Errorf("base_url %q invalid: %w", c.BaseURL, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("base_url %q invalid (want http(s)://host[:port][/path])", c.BaseURL)
	}
	c.keyHost = u.Hostname()
	for _, s := range c.TrustedProxies {
		p, err := parseNetwork(s)
		if err != nil {
			return fmt.Errorf("trusted_proxies: %q is not an address or CIDR network: %w", s, err)
		}
		c.proxyPrefixes = append(c.proxyPrefixes, p)
	}
	switch c.Storage.Backend {
	case BackendLocal, BackendS3:
	default:
		return fmt.Errorf("storage.backend %q invalid (want local|s3)", c.Storage.Backend)
	}
	if c.Database.URL != "" && !c.Database.Postgres() {
		return errors.New("database.url invalid (want postgres://… or empty for SQLite)")
	}
	for name, s := range c.Storages {
		if name == "" || strings.ContainsAny(name, "/ ") {
			return fmt.Errorf("storages: invalid backend name %q", name)
		}
		switch s.Backend {
		case BackendLocal, BackendS3:
		default:
			return fmt.Errorf("storages.%s.backend %q invalid (want local|s3)", name, s.Backend)
		}
	}
	if _, ok := c.StorageMap()[c.DefaultStorage]; !ok {
		return fmt.Errorf("default_storage %q is not a configured storage", c.DefaultStorage)
	}
	switch c.Logging {
	case LoggingFull, LoggingQuiet:
	default:
		return fmt.Errorf("logging %q invalid (want full|quiet)", c.Logging)
	}
	switch c.Durability {
	case DurabilityNormal, DurabilityFull:
	default:
		return fmt.Errorf("durability %q invalid (want normal|full)", c.Durability)
	}
	if _, err := c.GC.Policy(); err != nil {
		return err
	}
	if _, err := c.Fsck.Policy(); err != nil {
		return err
	}
	return nil
}

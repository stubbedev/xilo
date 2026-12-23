// Package api defines the JSON wire types shared by the push client and server
// so the two can never drift.
package api

// ConfigResp is the server-dictated push configuration. Clients fetch it so
// chunking stays consistent (global dedup), parallelism matches server
// capacity, and upstream-signed paths are skipped automatically.
type ConfigResp struct {
	MinSize      int      `json:"minSize"`
	AvgSize      int      `json:"avgSize"`
	MaxSize      int      `json:"maxSize"`
	NarThreshold int      `json:"narThreshold"`
	Parallelism  int      `json:"parallelism"`
	UpstreamKeys []string `json:"upstreamKeys"`
	PublicKey    string   `json:"publicKey"` // "<key name>:<base64>" for trusted-public-keys
	Public       bool     `json:"public"`    // false → pull needs a token (netrc)
	// AcceptZstd advertises that the server decodes zstd-compressed chunk
	// bodies (Content-Encoding: zstd). Clients only compress the wire when set,
	// so a new client stays compatible with an old server that omits it.
	AcceptZstd bool `json:"acceptZstd"`
	// ChunkFilter advertises GET api/chunk-filter (the chunk presence filter).
	// Absent on older servers, so clients only try the endpoint when set.
	ChunkFilter bool `json:"chunkFilter,omitempty"`
}

// PathRef pairs a store hash with the narinfo.FingerprintDigest of the path the
// client holds. Sent with get-missing-paths so the server can adopt the
// identical path another cache on the same storage backend already holds
// instead of making the client dump, chunk and upload it again. The digest
// covers the references as well as the contents, because the adopting cache
// signs both.
type PathRef struct {
	Hash        string `json:"hash"`
	Fingerprint string `json:"fingerprint"`
}

// MissingReq is the body for get-missing-paths / get-missing-chunks.
type MissingReq struct {
	// Store hashes (get-missing-paths) or chunk hashes (get-missing-chunks).
	Hashes []string `json:"hashes"`
	// Paths mirrors Hashes for get-missing-paths, adding each path's fingerprint.
	// Optional: an older client sends only Hashes and simply gets no adoption.
	Paths []PathRef `json:"paths,omitempty"`
}

// MissingResp lists the subset of the requested hashes the server does NOT
// have. Also the 409 body from put-path, naming the referenced chunks that
// turned out to be absent.
type MissingResp struct {
	Missing []string `json:"missing"`
}

// Cache is a cache's settings as returned by the admin API.
type Cache struct {
	Account   string `json:"account"`
	Name      string `json:"name"`
	Storage   string `json:"storage,omitempty"` // named blob backend
	Public    bool   `json:"public"`
	Priority  int    `json:"priority"`
	Retention int64  `json:"retention"` // seconds; 0 = global default
	MaxBytes  int64  `json:"maxBytes"`  // 0 = unlimited
	PubKey    string `json:"publicKey"`
	Created   int64  `json:"created"`
}

// CacheDetail is Cache plus usage stats (GET /api/v1/caches/{name}).
type CacheDetail struct {
	Cache
	Paths         int64 `json:"paths"`
	Chunks        int64 `json:"chunks"`
	LogicalBytes  int64 `json:"logicalBytes"`
	PhysicalBytes int64 `json:"physicalBytes"`
}

// CreateCacheReq creates a cache (POST /api/v1/caches).
type CreateCacheReq struct {
	Account  string `json:"account"` // "" = the calling token's account (an admin token must name one)
	Name     string `json:"name"`
	Storage  string `json:"storage"` // "" = the server's default_storage
	Public   bool   `json:"public"`
	Priority int    `json:"priority"` // 0 = default 40
}

// AccountResp is one account (GET /api/v1/accounts).
type AccountResp struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Created int64  `json:"created"`
}

// CreateAccountReq creates an org account (POST /api/v1/accounts).
type CreateAccountReq struct {
	Name string `json:"name"`
}

// ConfigureCacheReq updates cache settings; nil fields keep current values.
type ConfigureCacheReq struct {
	Public    *bool  `json:"public,omitempty"`
	Priority  *int   `json:"priority,omitempty"`
	Retention *int64 `json:"retention,omitempty"` // seconds
	MaxBytes  *int64 `json:"maxBytes,omitempty"`
}

// Token is token metadata (never the secret).
type Token struct {
	ID      int64    `json:"id"`
	Account string   `json:"account,omitempty"` // "" = instance-wide
	Name    string   `json:"name"`
	Caches  []string `json:"caches"`
	Perms   []string `json:"perms"`
	Revoked bool     `json:"revoked"`
	Expires int64    `json:"expires"` // unix; 0 = never
	Created int64    `json:"created"`
}

// CreateTokenReq mints a token (POST /api/v1/tokens).
type CreateTokenReq struct {
	Account string   `json:"account"` // "" = instance-wide token
	Name    string   `json:"name"`
	Caches  []string `json:"caches"`  // exactly one cache ("account/cache" for instance tokens); empty only for admin-only tokens
	Perms   []string `json:"perms"`   // pull, push, "manage" (= create+configure+destroy), admin
	Expires int64    `json:"expires"` // unix; 0 = never
}

// WhoamiResp describes the calling token to itself (GET /api/v1/whoami). Any
// live token may read it — a credential that cannot say what it is turns every
// 401 into a guessing game. It carries no secret and no other token's data.
type WhoamiResp struct {
	Token   string   `json:"token"`             // the token's name
	Account string   `json:"account,omitempty"` // owning account; "" = instance-wide
	Caches  []string `json:"caches"`            // scope, as stored ("*" = no cache scope)
	Cache   string   `json:"cache,omitempty"`   // scope resolved to "account/cache"; "" for admin-only tokens
	Perms   []string `json:"perms"`
	Expires int64    `json:"expires"` // unix; 0 = never
	Admin   bool     `json:"admin"`   // carries instance-wide management rights
}

// CreateTokenResp returns the one-time secret plus the stored metadata.
type CreateTokenResp struct {
	Secret string `json:"secret"`
	Token  Token  `json:"token"`
}

// GCReq triggers a sweep (POST /api/v1/gc).
type GCReq struct {
	// Also evict paths not pulled within this many seconds. 0 = skip.
	EvictOlderThan int64 `json:"evictOlderThan,omitempty"`
}

// GCResp reports what a sweep reclaimed.
type GCResp struct {
	Evicted    int64 `json:"evicted"`
	Deleted    int   `json:"deleted"`
	FreedBytes int64 `json:"freedBytes"`
}

// PathReq registers one store path in a cache after its chunks are uploaded.
type PathReq struct {
	StorePath  string   `json:"storePath"` // full /nix/store/<hash>-<name>
	NarHash    string   `json:"narHash"`   // sha256:<base32>
	NarSize    uint64   `json:"narSize"`
	Deriver    string   `json:"deriver"`    // base name, may be ""
	References []string `json:"references"` // full store paths
	Chunks     []string `json:"chunks"`     // ordered chunk sha256 hex
}

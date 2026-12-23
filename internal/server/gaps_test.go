package server

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// TestClosedDBErrorPaths builds a server by hand (no cleanup-Close) so the DB
// can be shut down mid-test to reach the read-error branches.
func TestClosedDBErrorPaths(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dir
	cfg.BaseURL = "http://example"
	cfg.Storage.Local.Root = filepath.Join(dir, "storage")
	db, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetKeyHost("xilo.test"); err != nil {
		t.Fatal(err)
	}
	st, err := storage.New(cfg.Storage)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, db, map[string]storage.Storage{store.DefaultStorage: st})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	db.Close() // reads now fail

	resp, _ := http.Get(ts.URL + api.RouteHealth)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("healthz on dead db → %d want 503", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = http.Get(ts.URL + api.RouteHealth + "?format=json")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("healthz json on dead db → %d want 503", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = http.Get(ts.URL + api.Link(api.RouteCacheInfo, "default", "c"))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("cache lookup on dead db → %d want 500", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = http.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldPassword: {"x"}})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("login on dead db → %d want 500", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestNarServeAfterStorageLoss exercises the chunk-fetch error branches: the
// DB row exists but the blob is gone.
func TestNarServeAfterStorageLoss(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)
	pushFake(t, ts, "c", h32, []byte("bytes that will vanish"), "")
	if err := os.RemoveAll(s.cfg.Storage.Local.Root); err != nil {
		t.Fatal(err)
	}
	// Headers may already be committed when the fetch fails; we only care that
	// the server survives and the stream stops. Body/transport errors are fine.
	for _, enc := range []string{"identity", "zstd", "gzip"} {
		resp, err := http.DefaultClient.Do(func() *http.Request {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/c/default/c/nar/"+h32+".nar", nil)
			req.Header.Set(api.HeaderAcceptEncoding, enc)
			return req
		}())
		if err == nil {
			resp.Body.Close()
		}
	}
	// registering another path over the same (now blobless) chunk answers 409
	// with the hashes to re-send, after dropping the rows that told the pusher
	// the bytes were here.
	data := []byte("bytes that will vanish")
	ch, narHash, narSize := fakeNar(data)
	pr, _ := json.Marshal(map[string]any{
		"storePath": "/nix/store/" + h32b + "-again", "narHash": narHash,
		"narSize": narSize, "chunks": []string{ch},
	})
	if r := put(t, ts, api.Link(api.RoutePath, "default", "c"), pr, ""); r.StatusCode != http.StatusConflict {
		t.Errorf("put path over lost blob → %d want 409", r.StatusCode)
	}

	// still healthy afterwards
	resp, _ := http.Get(ts.URL + api.RouteHealth)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("server unhealthy after storage loss: %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestDirectSmallGaps(t *testing.T) {
	// logWriter.Unwrap
	rec := httptest.NewRecorder()
	lw := &logWriter{ResponseWriter: rec}
	if lw.Unwrap() != http.ResponseWriter(rec) {
		t.Error("Unwrap should return the inner writer")
	}

	// passkeyName strips the port
	s, _, _ := newTestServerCfg(t, func(cfg *config.Config) { cfg.BaseURL = "https://cache.example.com:8443" })
	if got := s.passkeyName(&store.User{Name: "admin"}); got != "admin@cache.example.com" {
		t.Errorf("passkeyName = %q", got)
	}

	// maxChunkBody uses NarThreshold when it exceeds MaxSize
	s2, _, _ := newTestServerCfg(t, func(cfg *config.Config) {
		cfg.Chunking.MaxSize = 1 << 20
		cfg.Chunking.NarThreshold = 8 << 20
	})
	if got := s2.maxChunkBody(); got != (8<<20)+(1<<20) {
		t.Errorf("maxChunkBody = %d", got)
	}

	// rangeSeries with an empty/inverted window
	if r, _, _, _, _ := s.rangeSeries(100, 100); r != nil {
		t.Error("rangeSeries(to<=from) should be nil")
	}

	// statusChartData with no samples
	if c := statusChartData("x", "status.req", nil, nil, fmtReq); c.Cur != "" || c.Peak != "" {
		t.Errorf("empty chart data: %+v", c)
	}

	// totpQRDataURI: payload too large to encode
	if _, err := totpQRDataURI(strings.Repeat("x", 5000)); err == nil {
		t.Error("giant QR payload should fail")
	}
}

func TestSampleStatusMinuteFlush(t *testing.T) {
	s, db, _ := newTestServerCfg(t, nil)
	past := (time.Now().Unix()/60 - 5) * 60
	s.stat.mu.Lock()
	s.stat.curMin = past
	s.stat.minReq = 42
	s.stat.mu.Unlock()
	s.sampleStatus() // minute rolled over → flush the finished minute

	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, err := db.MetricRange(past, past+60)
		if err == nil && len(rows) == 1 && rows[0].Req == 42 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("flushed minute never persisted: %v err=%v", rows, err)
		}
		time.Sleep(5 * time.Millisecond) // ponytail: async flush, poll with deadline
	}
}

func TestAdminGatesAnonymousAndMissing(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)

	// every mutating admin route bounces anonymous callers to the login page
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, p := range []string{
		views.RouteGC, api.Link(views.RouteCacheRotate, "default", "x"), api.Link(views.RouteCacheDelete, "default", "x"),
		api.Link(views.RouteCacheConfigure, "default", "x"), views.RouteTokens, api.Link(views.RouteTokenEdit, "1"),
		api.Link(views.RouteTokenRevoke, "1"), views.RoutePassword,
		views.RouteTOTPEnroll, views.RouteTOTPEnable,
		views.RouteTOTPDisable, views.RouteAccountAppearance, views.RoutePasskeyRegisterBegin,
		views.RoutePasskeyRegisterFinish, api.Link(views.RoutePasskeyDelete, "1"),
	} {
		resp, err := nr.Post(ts.URL+p, "application/x-www-form-urlencoded", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusSeeOther {
			t.Errorf("anon POST %s → %d want 303", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
	for _, p := range []string{views.RouteStatus, api.Link(views.RouteCache, "default", "x"), "/admin/cache/default/x/path/" + h32, views.RouteSettings, views.RouteAudit} {
		resp, _ := nr.Get(ts.URL + p)
		if resp.StatusCode != http.StatusSeeOther {
			t.Errorf("anon GET %s → %d want 303", p, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// logged in, but the target cache doesn't exist
	c := adminClient(t, ts)
	for _, p := range []string{api.Link(views.RouteCacheRotate, "default", "ghost"), api.Link(views.RouteCacheDelete, "default", "ghost")} {
		resp, _ := c.PostForm(ts.URL+p, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("POST %s → %d want 404", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestCreateAndEditTokenDefaults(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	if _, err := db.CreateCache("admin", "somecache", true, 40); err != nil {
		t.Fatal(err)
	}

	// no perms, no ttl → pull-only, never expires; the cache is mandatory
	resp, _ := c.PostForm(ts.URL+views.RouteTokens, url.Values{views.FieldName: {"nocache"}})
	resp.Body.Close()
	if toks, _ := db.ListTokens(); len(toks) != 0 {
		t.Fatalf("cache-less token was created: %+v", toks)
	}

	// a scope naming a cache that does not exist can only ever 401 — refuse it
	resp, _ = c.PostForm(ts.URL+views.RouteTokens, url.Values{views.FieldName: {"ghost"}, views.FieldCache: {"admin/nosuch"}})
	resp.Body.Close()
	if toks, _ := db.ListTokens(); len(toks) != 0 {
		t.Fatalf("token scoped to a nonexistent cache was created: %+v", toks)
	}
	resp, _ = c.PostForm(ts.URL+views.RouteTokens, url.Values{views.FieldName: {"minimal"}, views.FieldCache: {"admin/somecache"}})
	resp.Body.Close()
	toks, _ := db.ListTokens()
	if len(toks) != 1 {
		t.Fatalf("tokens: %+v", toks)
	}
	tok := toks[0]
	if len(tok.Perms) != 1 || tok.Perms[0] != "pull" || tok.Expires != 0 || len(tok.Caches) != 1 || tok.Caches[0] != "somecache" {
		t.Fatalf("default token: %+v", tok)
	}

	// edit: blank name keeps old, push perm, fresh TTL
	id := tok.ID
	resp, _ = c.PostForm(ts.URL+"/admin/tokens/"+strconv.FormatInt(id, 10)+"/edit", url.Values{
		views.FieldName: {""}, views.FieldCache: {"admin/somecache"}, "push": {"on"},
		views.FieldTTL: {"2592000"},
	})
	resp.Body.Close()
	got, _ := db.GetToken(id)
	if got.Name != "minimal" || got.Expires <= time.Now().Unix() || len(got.Perms) != 1 || got.Perms[0] != "push" {
		t.Fatalf("edited token: %+v", got)
	}
}

func TestWebAuthnBadRelyingParty(t *testing.T) {
	// default test BaseURL "http://example" is not a valid RP domain — every
	// webauthn route must surface the config error, not panic.
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	for _, p := range []string{
		views.RoutePasskeyLoginBegin, views.RoutePasskeyLoginFinish,
		views.RoutePasskeyRegisterBegin, views.RoutePasskeyRegisterFinish,
	} {
		resp, _ := c.PostForm(ts.URL+p, url.Values{views.FieldCurrent: {adminPass}})
		if resp.StatusCode != http.StatusInternalServerError {
			t.Errorf("bad RP %s → %d want 500", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestRunContextListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s, _, _ := newTestServerCfg(t, func(cfg *config.Config) { cfg.Listen = ln.Addr().String() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.RunContext(ctx); err == nil {
		t.Fatal("RunContext on an occupied port should fail")
	}
}

func TestStartGCDisabled(t *testing.T) {
	s, _, _ := newTestServerCfg(t, nil) // no gc.interval → no-op
	s.startGC(context.Background())
}

func TestStartGCSweepsOnTick(t *testing.T) {
	s, db, _ := newTestServerCfg(t, func(cfg *config.Config) {
		cfg.GC.Interval = "1ms"
		cfg.GC.Grace = "0"
	})
	db.CreateCache("default", "c", true, 40)
	if err := db.PutChunk(store.DefaultStorage, strings.Repeat("ab", 32), 25, 25, storage.ChunkKey(strings.Repeat("ab", 32)), 1); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	s.startGC(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		g, err := db.GlobalStats()
		if err == nil && g.StoredBytes == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background GC never swept the orphan chunk (%d bytes left)", g.StoredBytes)
		}
		time.Sleep(2 * time.Millisecond) // ponytail: ticker-driven sweep, poll with deadline
	}
}

func TestAPIUnknownCache404(t *testing.T) {
	_, _, ts := newTestServerCfg(t, nil)
	for _, p := range []string{api.Link(api.RouteMissingPaths, "default", "nope"), api.Link(api.RouteMissingChunks, "default", "nope")} {
		resp, _ := http.Post(ts.URL+p, "application/json", strings.NewReader(`{"hashes":[]}`))
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("POST %s → %d want 404", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
	if r := put(t, ts, "/c/default/nope/api/chunk/"+strings.Repeat("0", 64), []byte("x"), ""); r.StatusCode != http.StatusNotFound {
		t.Errorf("put chunk unknown cache → %d want 404", r.StatusCode)
	}
	if r := put(t, ts, api.Link(api.RoutePath, "default", "nope"), []byte("{}"), ""); r.StatusCode != http.StatusNotFound {
		t.Errorf("put path unknown cache → %d want 404", r.StatusCode)
	}
	resp, _ := http.Get(ts.URL + "/c/default/nope/" + h32 + ".narinfo")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("narinfo unknown cache → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestPrivateCachePullGates(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(cfg *config.Config) { cfg.Security.AllowOpenBootstrap = false })
	db.CreateCache("default", "priv", false, 40)
	db.CreateToken(0, "t", []string{"default/c"}, []string{store.PermPush}, 0)
	for _, p := range []string{"/c/default/priv/" + h32 + ".narinfo", "/c/default/priv/nar/" + h32 + ".nar"} {
		resp, _ := http.Get(ts.URL + p)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("anon GET %s → %d want 401", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestStatusRingTrimAndFutureRange(t *testing.T) {
	s, _, _ := newTestServerCfg(t, nil)
	s.stat.mu.Lock()
	s.stat.pts = make([]statusPoint, ringCap+1)
	s.stat.mu.Unlock()
	s.sampleStatus() // append + trim back to ringCap
	s.stat.mu.Lock()
	n := len(s.stat.pts)
	s.stat.mu.Unlock()
	if n != ringCap {
		t.Fatalf("ring len %d want %d", n, ringCap)
	}
	// live window smaller than the ring → tail slice
	set := s.statusSeries(statusRangeQ{WinMin: 10})
	if len(set.req) == 0 {
		t.Fatal("windowed series empty")
	}
	// custom range reaching into the future clamps maxT to now and patches live
	from := time.Now().Truncate(24 * time.Hour)
	set = s.statusSeries(statusRangeQ{Custom: true, From: from, To: from.AddDate(0, 0, 2)})
	if set.maxT > time.Now().Unix() {
		t.Fatalf("future range not clamped: maxT=%d", set.maxT)
	}
}

func TestPushAPIAnonWhenClosed(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(cfg *config.Config) { cfg.Security.AllowOpenBootstrap = false })
	db.CreateCache("default", "c", true, 40)
	db.CreateToken(0, "exists", []string{"default/c"}, []string{store.PermPush}, 0)
	for _, p := range []string{api.Link(api.RouteMissingPaths, "default", "c"), api.Link(api.RouteMissingChunks, "default", "c")} {
		resp, _ := http.Post(ts.URL+p, "application/json", strings.NewReader(`{"hashes":[]}`))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("anon %s → %d want 401", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
	if r := put(t, ts, api.Link(api.RoutePath, "default", "c"), []byte(`{}`), ""); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("anon put path → %d want 401", r.StatusCode)
	}
}

func TestIndexUnknownSingleSegment(t *testing.T) {
	_, _, ts := newTestServerCfg(t, nil)
	resp, _ := http.Get(ts.URL + "/standalone-nonsense")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("single-segment unknown path → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

// The sweeper must run once at startup, not only on the first tick: a host
// redeployed or rebooted more often than gc.interval would otherwise never
// sweep. Interval here is long enough that a tick can't be what fires.
func TestStartGCSweepsAtStartup(t *testing.T) {
	s, db, _ := newTestServerCfg(t, func(cfg *config.Config) {
		cfg.GC.Interval = "24h"
		cfg.GC.Grace = "0"
	})
	db.CreateCache("default", "c", true, 40)
	if err := db.PutChunk(store.DefaultStorage, strings.Repeat("ab", 32), 25, 25, storage.ChunkKey(strings.Repeat("ab", 32)), 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); s.gcDone.Wait() }()
	s.startGC(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		g, err := db.GlobalStats()
		if err == nil && g.StoredBytes == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("startup GC never swept the orphan chunk (%d bytes left)", g.StoredBytes)
		}
		time.Sleep(2 * time.Millisecond) // ponytail: async sweep, poll with deadline
	}
}

// A NAR with a hole in its chunk list is answered as a miss before the first
// byte, whatever the encoding and wherever the hole is: nix retries anything
// else as a transport failure, and an immutable 200 that stops mid-stream is
// cached by every proxy in front of the cache.
func TestNarChunkLossIsAMissBeforeTheFirstByte(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)
	rng := rand.New(rand.NewPCG(5, 6))
	parts := make([][]byte, runtime.GOMAXPROCS(0)+4)
	for i := range parts {
		parts[i] = make([]byte, 1<<20)
		for j := range parts[i] {
			parts[i][j] = byte(rng.Uint32())
		}
	}
	early := pushChunked(t, ts, "c", h32, parts[:1], nil, "")
	late := pushChunked(t, ts, "c", h32b, parts[1:], nil, "")
	lost := late.Chunks[len(late.Chunks)-1]
	if err := os.Remove(filepath.Join(s.cfg.Storage.Local.Root, filepath.FromSlash(storage.ChunkKey(lost)))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.cfg.Storage.Local.Root, filepath.FromSlash(storage.ChunkKey(early.Chunks[0])))); err != nil {
		t.Fatal(err)
	}

	served := httptest.NewServer(s.middleware(s.Handler()))
	t.Cleanup(served.Close)
	holes := map[string]string{"first chunk": h32, "last chunk": h32b}
	for _, enc := range []string{"identity", "zstd", "gzip"} {
		for name, hash := range holes {
			resp := rawGet(t, served, "/c/default/c/nar/"+hash+".nar", enc, "")
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s: %s lost → %d, want 404 before the first byte", enc, name, resp.StatusCode)
			}
			for _, k := range []string{"Content-Encoding", "ETag", "Cache-Control"} {
				if v := resp.Header.Get(k); v != "" {
					t.Errorf("%s: %s: miss carries %s: %q", enc, name, k, v)
				}
			}
			if err != nil {
				t.Errorf("%s: %s: miss body was cut off: %v", enc, name, err)
			}
			if len(body) >= 1<<20 {
				t.Errorf("%s: %s: miss carried %d bytes of NAR", enc, name, len(body))
			}
		}
	}
}

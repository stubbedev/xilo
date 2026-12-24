package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/narinfo"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

const h32b = "0123456789abcdfghijklmnpqrsvwxyz"

// newTestServerCfg is newTestServer with a config hook.
func newTestServerCfg(t *testing.T, mut func(*config.Config)) (*Server, *store.DB, *httptest.Server) {
	t.Helper()
	return newTestServerWith(t, mut, nil)
}

// newTestServerWith is newTestServerCfg with the default storage backend
// passed through wrap, so a test can observe or reshape it.
func newTestServerWith(t *testing.T, mut func(*config.Config), wrap func(storage.Storage) storage.Storage) (*Server, *store.DB, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dir
	cfg.BaseURL = "http://example"
	cfg.Storage.Local.Root = filepath.Join(dir, "storage")
	cfg.Security.AllowOpenBootstrap = true
	if mut != nil {
		mut(cfg)
	}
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
	if wrap != nil {
		st = wrap(st)
	}
	s, err := New(cfg, db, map[string]storage.Storage{store.DefaultStorage: st})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); s.Close(); db.Close() })
	return s, db, ts
}

// pushChunked uploads parts as individual chunks then registers the path.
func pushChunked(t testing.TB, ts *httptest.Server, cache, storeHash string, parts [][]byte, refs []string, deriver string) api.PathReq {
	t.Helper()
	h := sha256.New()
	var chunks []string
	var size uint64
	for _, p := range parts {
		sum := sha256.Sum256(p)
		ch := hex.EncodeToString(sum[:])
		chunks = append(chunks, ch)
		h.Write(p)
		size += uint64(len(p))
		if r := put(t, ts, "/c/default/"+cache+"/api/chunk/"+ch, p, ""); r.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("put chunk: %d %s", r.StatusCode, b)
		}
	}
	pr := api.PathReq{
		StorePath:  "/nix/store/" + storeHash + "-pkg",
		NarHash:    "sha256:" + narinfo.Base32Encode(h.Sum(nil)),
		NarSize:    size,
		Deriver:    deriver,
		References: refs,
		Chunks:     chunks,
	}
	body, _ := json.Marshal(pr)
	if r := put(t, ts, "/c/default/"+cache+"/api/path", body, ""); r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("put path: %d %s", r.StatusCode, b)
	}
	return pr
}

func rawGet(t *testing.T, ts *httptest.Server, path, accept, token string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
	if accept != "" {
		req.Header.Set(api.HeaderAcceptEncoding, accept)
	}
	if token != "" {
		req.Header.Set(api.HeaderAuthorization, api.BearerPrefix+token)
	}
	tr := &http.Transport{DisableCompression: true}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestMultiChunkNarEncodings(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)
	parts := [][]byte{
		bytes.Repeat([]byte("aaaa-part-one-"), 500),
		bytes.Repeat([]byte("bbbb-part-two-"), 700),
		bytes.Repeat([]byte("cccc-part-three-"), 300),
	}
	var want []byte
	for _, p := range parts {
		want = append(want, p...)
	}
	refs := []string{"/nix/store/" + h32b + "-dep"}
	pushChunked(t, ts, "c", h32, parts, refs, "/nix/store/"+h32b+"-pkg.drv")

	// identity: byte-exact with Content-Length.
	resp := rawGet(t, ts, "/c/default/c/nar/"+h32+".nar", "identity", "")
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, want) {
		t.Fatalf("identity mismatch: %d vs %d bytes", len(body), len(want))
	}
	if cl := resp.Header.Get(api.HeaderContentLength); cl != strconv.Itoa(len(want)) {
		t.Errorf("identity Content-Length %q want %d", cl, len(want))
	}
	if !strings.Contains(resp.Header.Get(api.HeaderCacheControl), "immutable") {
		t.Errorf("nar missing immutable cache-control")
	}

	// zstd: stored frames concatenated form a valid multi-frame stream with
	// exact Content-Length.
	resp = rawGet(t, ts, "/c/default/c/nar/"+h32+".nar", "zstd", "")
	raw, _ := io.ReadAll(resp.Body)
	if resp.Header.Get(api.HeaderContentEncoding) != api.EncodingZstd {
		t.Fatalf("want zstd encoding, got %q", resp.Header.Get(api.HeaderContentEncoding))
	}
	if cl := resp.Header.Get(api.HeaderContentLength); cl != strconv.Itoa(len(raw)) {
		t.Errorf("zstd Content-Length %q want %d", cl, len(raw))
	}
	if got := getNar(t, ts, "/c/default/c/nar/"+h32+".nar", "zstd"); !bytes.Equal(got, want) {
		t.Fatalf("zstd decoded mismatch")
	}

	// gzip: decodes to the same bytes.
	resp = rawGet(t, ts, "/c/default/c/nar/"+h32+".nar", "gzip", "")
	if resp.Header.Get(api.HeaderContentEncoding) != api.EncodingGzip {
		t.Fatalf("want gzip encoding, got %q", resp.Header.Get(api.HeaderContentEncoding))
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(gz)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("gzip decoded mismatch (err=%v)", err)
	}

	// narinfo carries References, Deriver, and a verifying signature.
	resp, _ = http.Get(ts.URL + "/c/default/c/" + h32 + ".narinfo")
	ni, _ := io.ReadAll(resp.Body)
	text := string(ni)
	if !strings.Contains(text, "References: "+h32b+"-dep") {
		t.Errorf("narinfo missing references:\n%s", text)
	}
	if !strings.Contains(text, "Deriver: "+h32b+"-pkg.drv") {
		t.Errorf("narinfo missing deriver:\n%s", text)
	}
	if !strings.Contains(text, "URL: nar/"+h32+".nar") {
		t.Errorf("narinfo missing URL:\n%s", text)
	}
	verifyNarinfoSig(t, db, "c", text)
}

func TestConfigEndpoint(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(c *config.Config) { c.Security.AllowOpenBootstrap = false })
	db.CreateCache("default", "pub", true, 40)
	db.CreateCache("default", "priv", false, 40)
	pullTok, _, _ := db.CreateToken(0, "rd", []string{"default/priv"}, []string{store.PermPull}, 0)
	pushTok, _, _ := db.CreateToken(0, "wr", []string{"default/priv"}, []string{store.PermPush}, 0)

	// public cache: anonymous config is fine and carries the pubkey.
	resp := rawGet(t, ts, api.Link(api.RoutePushConfig, "default", "pub"), "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public config: %d", resp.StatusCode)
	}
	var cr api.ConfigResp
	json.NewDecoder(resp.Body).Decode(&cr)
	if cr.PublicKey == "" || !cr.Public || cr.MaxSize == 0 {
		t.Fatalf("bad config resp: %+v", cr)
	}

	cases := []struct {
		token string
		code  int
	}{
		{"", 401},
		{pullTok, 200},
		{pushTok, 200},
		{"bogus", 401},
	}
	for _, c := range cases {
		if resp := rawGet(t, ts, api.Link(api.RoutePushConfig, "default", "priv"), "", c.token); resp.StatusCode != c.code {
			t.Errorf("priv config token=%q → %d want %d", c.token, resp.StatusCode, c.code)
		}
	}
	if resp := rawGet(t, ts, api.Link(api.RoutePushConfig, "default", "nope"), "", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown cache config → %d want 404", resp.StatusCode)
	}
}

func postJSON(t *testing.T, ts *httptest.Server, path string, v any) *http.Response {
	t.Helper()
	body, _ := json.Marshal(v)
	resp, err := http.Post(ts.URL+path, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestMissingPathsAndChunks(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)
	data := []byte("chunky content")
	pushFake(t, ts, "c", h32, data, "")
	chunkHash, _, _ := fakeNar(data)

	resp := postJSON(t, ts, api.Link(api.RouteMissingPaths, "default", "c"), api.MissingReq{Hashes: []string{h32, h32b}})
	var mr api.MissingResp
	json.NewDecoder(resp.Body).Decode(&mr)
	if len(mr.Missing) != 1 || mr.Missing[0] != h32b {
		t.Fatalf("missing paths = %v, want [%s]", mr.Missing, h32b)
	}

	absent := strings.Repeat("ab", 32)
	resp = postJSON(t, ts, api.Link(api.RouteMissingChunks, "default", "c"), api.MissingReq{Hashes: []string{chunkHash, absent}})
	mr = api.MissingResp{}
	json.NewDecoder(resp.Body).Decode(&mr)
	if len(mr.Missing) != 1 || mr.Missing[0] != absent {
		t.Fatalf("missing chunks = %v, want [%s]", mr.Missing, absent)
	}

	// malformed JSON bodies → 400
	for _, p := range []string{api.Link(api.RouteMissingPaths, "default", "c"), api.Link(api.RouteMissingChunks, "default", "c")} {
		resp, err := http.Post(ts.URL+p, "application/json", strings.NewReader("{nope"))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s bad json → %d want 400", p, resp.StatusCode)
		}
	}
}

// scrapeMetrics fetches /metrics with an admin bearer token (now required).
func scrapeMetrics(t *testing.T, ts *httptest.Server, token, query string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+api.RouteMetrics+query, nil)
	req.Header.Set(api.HeaderAuthorization, api.BearerPrefix+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestPutChunkDedupAndMetrics(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)
	data := []byte("dedup me")
	ch, _, _ := fakeNar(data)
	for i := range 2 {
		if r := put(t, ts, "/c/default/c/api/chunk/"+ch, data, ""); r.StatusCode != http.StatusOK {
			t.Fatalf("upload %d: %d", i, r.StatusCode)
		}
	}
	adminTok, _, _ := db.CreateToken(0, "metrics", nil, []string{store.PermAdmin}, 0)
	resp := scrapeMetrics(t, ts, adminTok, "")
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	if !strings.Contains(text, "xilo_chunks_received_total 1") ||
		!strings.Contains(text, "xilo_chunks_deduped_total 1") {
		t.Fatalf("metrics missing dedup counters:\n%s", text)
	}

	// JSON shape
	resp = scrapeMetrics(t, ts, adminTok, "?format=json")
	var m map[string]int64
	json.NewDecoder(resp.Body).Decode(&m)
	if m["xilo_chunks_received_total"] != 1 {
		t.Fatalf("json metrics: %v", m)
	}
	if _, ok := m["uptime_seconds"]; !ok {
		t.Fatal("json metrics missing uptime")
	}
}

// TestPutChunkZstdWire covers the Content-Encoding: zstd upload path: the
// server decodes the wire body, verifies the RAW chunk hash, and stores the
// blob so it decodes back to the original.
func TestPutChunkZstdWire(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)

	data := bytes.Repeat([]byte("compress me well "), 512) // ~8.5KiB, compresses hard
	sum := sha256.Sum256(data)
	ch := hex.EncodeToString(sum[:])

	enc, _ := zstd.NewWriter(nil)
	compressed := enc.EncodeAll(data, nil)
	if len(compressed) >= len(data) {
		t.Fatalf("test data didn't compress: %d >= %d", len(compressed), len(data))
	}

	putEnc := func(hash string, body []byte, encoding string) int {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/c/default/c/api/chunk/"+hash, bytes.NewReader(body))
		if encoding != "" {
			req.Header.Set(api.HeaderContentEncoding, encoding)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := putEnc(ch, compressed, "zstd"); code != 200 {
		t.Fatalf("put zstd chunk: %d", code)
	}

	// Stored blob must decode back to the raw chunk (verifies store-as-is).
	if !db.HasChunk(store.DefaultStorage, ch) {
		t.Fatal("chunk not recorded")
	}
	rc, err := s.stOf("default").Get(context.Background(), storage.ChunkKey(ch))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	blob, _ := io.ReadAll(rc)
	dec, _ := zstd.NewReader(nil)
	got, err := dec.DecodeAll(blob, nil)
	if err != nil {
		t.Fatalf("stored blob decode: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("stored chunk != original raw")
	}

	// Server hashes the RAW chunk, not the wire body: wrong hash → 400.
	if code := putEnc(strings.Repeat("00", 32), compressed, "zstd"); code != 400 {
		t.Fatalf("bad hash want 400 got %d", code)
	}
	// Unsupported encoding → 400.
	if code := putEnc(ch, data, "br"); code != 400 {
		t.Fatalf("unsupported encoding want 400 got %d", code)
	}
}

func TestPutPathErrors(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)
	data := []byte("actual bytes")
	ch, narHash, narSize := fakeNar(data)
	put(t, ts, "/c/default/c/api/chunk/"+ch, data, "")

	mk := func(pr api.PathReq) int {
		body, _ := json.Marshal(pr)
		return put(t, ts, api.Link(api.RoutePath, "default", "c"), body, "").StatusCode
	}
	sp := "/nix/store/" + h32 + "-x"

	// unknown chunk referenced → 409 naming it, so an optimistic pusher can
	// tell "you guessed wrong, redo this path" from a real error.
	absent := strings.Repeat("cd", 32)
	{
		body, _ := json.Marshal(api.PathReq{StorePath: sp, NarHash: narHash, NarSize: narSize, Chunks: []string{absent}})
		resp := put(t, ts, api.Link(api.RoutePath, "default", "c"), body, "")
		if resp.StatusCode != http.StatusConflict {
			t.Errorf("missing chunks → %d want 409", resp.StatusCode)
		}
		var out api.MissingResp
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode 409 body: %v", err)
		}
		if len(out.Missing) != 1 || out.Missing[0] != absent {
			t.Errorf("409 body missing = %v, want [%s]", out.Missing, absent)
		}
	}
	// bad narHash format → 400
	if c := mk(api.PathReq{StorePath: sp, NarHash: "garbage", NarSize: narSize, Chunks: []string{ch}}); c != 400 {
		t.Errorf("bad narHash → %d want 400", c)
	}
	// size mismatch → verification 400
	if c := mk(api.PathReq{StorePath: sp, NarHash: narHash, NarSize: narSize + 1, Chunks: []string{ch}}); c != 400 {
		t.Errorf("size mismatch → %d want 400", c)
	}
	// bad json → 400
	if r := put(t, ts, api.Link(api.RoutePath, "default", "c"), []byte("{nope"), ""); r.StatusCode != http.StatusBadRequest {
		t.Errorf("bad json → %d want 400", r.StatusCode)
	}
	// happy path still works after all that
	if c := mk(api.PathReq{StorePath: sp, NarHash: narHash, NarSize: narSize, Chunks: []string{ch}}); c != 200 {
		t.Errorf("valid path → %d want 200", c)
	}
}

func TestSkipUploadVerify(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(c *config.Config) { c.Security.SkipUploadVerify = true })
	db.CreateCache("default", "c", true, 40)
	data := []byte("whatever")
	ch, _, _ := fakeNar(data)
	put(t, ts, "/c/default/c/api/chunk/"+ch, data, "")
	// forged-but-well-formed narHash is accepted when verification is off.
	pr := api.PathReq{
		StorePath: "/nix/store/" + h32 + "-x",
		NarHash:   "sha256:" + strings.Repeat("0", 52),
		NarSize:   999, Chunks: []string{ch},
	}
	body, _ := json.Marshal(pr)
	if r := put(t, ts, api.Link(api.RoutePath, "default", "c"), body, ""); r.StatusCode != http.StatusOK {
		t.Fatalf("skip-verify push → %d want 200", r.StatusCode)
	}
}

func TestOversizedChunkRejected(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)
	big := bytes.Repeat([]byte("x"), int(s.maxChunkBody())+1)
	sum := sha256.Sum256(big)
	// The body is truncated at the cap, so the hash can't match → 400.
	if r := put(t, ts, "/c/default/c/api/chunk/"+hex.EncodeToString(sum[:]), big, ""); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized chunk → %d want 400", r.StatusCode)
	}
}

func TestNarAndNarinfo404(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	db.CreateCache("default", "c", true, 40)

	resp, _ := http.Get(ts.URL + "/c/default/c/nar/" + h32b + ".nar")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing nar → %d want 404", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/c/default/nope/nar/" + h32b + ".nar")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown cache nar → %d want 404", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/c/default/c/" + h32b + ".narinfo")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing narinfo → %d want 404", resp.StatusCode)
	}
	if cc := resp.Header.Get(api.HeaderCacheControl); !strings.Contains(cc, "max-age=30") {
		t.Errorf("negative narinfo cache-control = %q, want max-age=30", cc)
	}
}

func TestTokenLifecycleAuth(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(c *config.Config) { c.Security.AllowOpenBootstrap = false })
	db.CreateCache("default", "priv", false, 40)

	expired, _, _ := db.CreateToken(0, "old", []string{"default/priv"}, []string{store.PermPull}, time.Now().Unix()-10)
	if resp := rawGet(t, ts, api.Link(api.RouteCacheInfo, "default", "priv"), "", expired); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expired token → %d want 401", resp.StatusCode)
	}

	revoked, tok, _ := db.CreateToken(0, "gone", []string{"default/priv"}, []string{store.PermPull}, 0)
	db.RevokeToken(tok.ID)
	if resp := rawGet(t, ts, api.Link(api.RouteCacheInfo, "default", "priv"), "", revoked); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("revoked token → %d want 401", resp.StatusCode)
	}

	// pull token cannot push
	pullTok, _, _ := db.CreateToken(0, "rd", []string{"default/priv"}, []string{store.PermPull}, 0)
	data := []byte("d")
	ch, _, _ := fakeNar(data)
	if r := put(t, ts, "/c/default/priv/api/chunk/"+ch, data, pullTok); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("pull token push → %d want 401", r.StatusCode)
	}

	// Basic auth (netrc-style) carries the pull token
	valid, _, _ := db.CreateToken(0, "net", []string{"default/priv"}, []string{store.PermPull}, 0)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+api.Link(api.RouteCacheInfo, "default", "priv"), nil)
	req.SetBasicAuth("nix", valid)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("basic-auth pull → %d want 200", resp.StatusCode)
	}
	if resp := rawGet(t, ts, api.Link(api.RouteCacheInfo, "default", "priv"), "", ""); resp.Header.Get(api.HeaderWWWAuthenticate) == "" || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anon private pull should 401 with WWW-Authenticate")
	}
}

func TestBootstrapClosesAfterFirstToken(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil) // open bootstrap
	db.CreateCache("default", "c", true, 40)
	data := []byte("first")
	ch, _, _ := fakeNar(data)
	if r := put(t, ts, "/c/default/c/api/chunk/"+ch, data, ""); r.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap push → %d want 200", r.StatusCode)
	}
	db.CreateToken(0, "first", []string{"default/priv"}, []string{store.PermPush}, 0)
	data2 := []byte("second")
	ch2, _, _ := fakeNar(data2)
	if r := put(t, ts, "/c/default/c/api/chunk/"+ch2, data2, ""); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("post-token anon push → %d want 401", r.StatusCode)
	}
}

func TestHealthJSONAndIndex(t *testing.T) {
	_, _, ts := newTestServerCfg(t, nil)

	resp, _ := http.Get(ts.URL + api.RouteHealth + "?format=json")
	var h map[string]any
	json.NewDecoder(resp.Body).Decode(&h)
	if h["status"] != "ok" {
		t.Fatalf("healthz json: %v", h)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+api.RouteHealth, nil)
	req.Header.Set(api.HeaderAccept, api.MediaJSON)
	resp, _ = http.DefaultClient.Do(req)
	if ct := resp.Header.Get(api.HeaderContentType); !strings.Contains(ct, "json") {
		t.Errorf("accept-negotiated healthz content-type %q", ct)
	}

	// index redirects to /admin
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ = nr.Get(ts.URL + "/")
	if resp.StatusCode != http.StatusFound || resp.Header.Get(api.HeaderLocation) != views.RouteAdmin {
		t.Fatalf("index → %d %q", resp.StatusCode, resp.Header.Get(api.HeaderLocation))
	}

	// negotiated 404: html for browsers, plain otherwise
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/c/not-a-narinfo", nil)
	req.Header.Set(api.HeaderAccept, api.MediaHTML)
	resp, _ = http.DefaultClient.Do(req)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "<") {
		t.Errorf("html 404 → %d %q", resp.StatusCode, body)
	}
	resp, _ = http.Get(ts.URL + "/c/not-a-narinfo")
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "404 page not found") {
		t.Errorf("plain 404 → %d %q", resp.StatusCode, body)
	}
}

func TestStaticAssets(t *testing.T) {
	_, _, ts := newTestServerCfg(t, nil)
	resp, _ := http.Get(ts.URL + "/static/xilo-tw.css")
	if resp.StatusCode != http.StatusOK || resp.Header.Get(api.HeaderETag) == "" {
		t.Fatalf("static asset: %d etag=%q", resp.StatusCode, resp.Header.Get(api.HeaderETag))
	}
	etag := resp.Header.Get(api.HeaderETag)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/static/xilo-tw.css", nil)
	req.Header.Set(api.HeaderIfNoneMatch, etag)
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional static → %d want 304", resp.StatusCode)
	}
}

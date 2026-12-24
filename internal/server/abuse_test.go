package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/chunk"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// heldRequest sends a request whose body only arrives once finish is called,
// after the server has had the time to act on the headers.
func heldRequest(t *testing.T, ts *httptest.Server, method, path, body string, header http.Header) (finish func() (int, string)) {
	t.Helper()
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	header.Set(api.HeaderContentLength, strconv.Itoa(len(body)))
	fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\n", method, path, ts.Listener.Addr())
	if err := header.Write(conn); err != nil {
		t.Fatal(err)
	}
	io.WriteString(conn, "\r\n")
	time.Sleep(100 * time.Millisecond)
	return func() (int, string) {
		io.WriteString(conn, body)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(b)
	}
}

func heldForm(t *testing.T, ts *httptest.Server, c *userClient, path string, form url.Values) func() (int, string) {
	t.Helper()
	h := http.Header{api.HeaderContentType: {api.MediaForm}}
	for _, k := range c.Jar.Cookies(must(url.Parse(ts.URL + path))) {
		h.Add(api.HeaderCookie, k.Name+"="+k.Value)
	}
	return heldRequest(t, ts, http.MethodPost, path, form.Encode(), h)
}

func bearer(secret string) http.Header {
	return http.Header{api.HeaderAuthorization: {api.BearerPrefix + secret}}
}

func TestAFormIsJudgedWhenItArrives(t *testing.T) {
	_, db, ts := mtServer(t)
	alice := must(db.CreateUser("alice", "a@x.test", passHash(t, "alicepass1"), store.RoleUser))
	mallory := must(db.CreateUser("mallory", "m@x.test", passHash(t, "mallorypw1"), store.RoleUser))
	acme := must(db.CreateOrg("acme", alice.ID, noPlan))
	if err := db.SetMember(acme.ID, mallory.ID, store.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	must(db.CreateCache("acme", "main", false, 40))

	mc := loginAs(t, ts, "mallory", "mallorypw1")
	rejoin := heldForm(t, ts, mc, api.Link(views.RouteOrgMembers, "acme"), url.Values{views.FieldUser: {"mallory"}, views.FieldRole: {store.RoleAdmin}})
	mint := heldForm(t, ts, mc, api.Link(views.RouteCacheTokens, "acme", "main"), url.Values{views.FieldName: {"x"}, "pull": {"1"}})
	if err := db.RemoveMember(acme.ID, mallory.ID); err != nil {
		t.Fatal(err)
	}
	for what, finish := range map[string]func() (int, string){"membership": rejoin, "token": mint} {
		if status, _ := finish(); status != http.StatusNotFound {
			t.Errorf("%s form from a removed admin → %d, want 404", what, status)
		}
	}
	if role := db.MemberRole(acme.ID, mallory.ID); role != "" {
		t.Errorf("a removed admin is %q again", role)
	}
	if toks := must(db.ListAccountTokens(acme.ID)); len(toks) != 0 {
		t.Errorf("a removed admin minted %+v", toks)
	}

	ac := loginAs(t, ts, "alice", "alicepass1")
	change := heldForm(t, ts, ac, views.RoutePassword, url.Values{views.FieldCurrent: {"alicepass1"}, views.FieldNew: {"attackerpw1"}, views.FieldConfirm: {"attackerpw1"}})
	rotated := passHash(t, "rotated-by-alice")
	if err := db.SetUserPassword(alice.ID, rotated); err != nil {
		t.Fatal(err)
	}
	change()
	if u := must(db.GetUser(alice.ID)); u.PassHash != rotated {
		t.Error("the old password still changed the new one")
	}
}

func TestATokenIsJudgedWhenTheBodyArrives(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(c *config.Config) { c.Security.AllowOpenBootstrap = false })
	c := must(db.CreateCache("default", "c", true, 40))
	chunkHash, narHash, size := fakeNar([]byte("x"))
	pathBody := string(must(json.Marshal(api.PathReq{StorePath: fakeStorePath(h32), NarHash: narHash, NarSize: size, Chunks: []string{chunkHash}})))
	for _, tt := range []struct {
		name, method, path, body string
		perms                    []string
	}{
		{"mint a token", http.MethodPost, api.RouteTokens, `{"name":"back","perms":["admin"]}`, []string{store.PermAdmin}},
		{"create a cache", http.MethodPost, api.RouteCaches, `{"account":"default","name":"back"}`, []string{store.PermAdmin}},
		{"configure", http.MethodPatch, api.Link(api.RouteCache, "default", "c"), `{"public":false}`, []string{store.PermConfigure}},
		{"query paths", http.MethodPost, api.Link(api.RouteMissingPaths, "default", "c"), `{}`, []string{store.PermPush}},
		{"query chunks", http.MethodPost, api.Link(api.RouteMissingChunks, "default", "c"), `{}`, []string{store.PermPush}},
		{"register a path", http.MethodPut, api.Link(api.RoutePath, "default", "c"), pathBody, []string{store.PermPush}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			secret, tok, err := db.CreateToken(0, "t", []string{"default/c"}, tt.perms, 0)
			if err != nil {
				t.Fatal(err)
			}
			finish := heldRequest(t, ts, tt.method, tt.path, tt.body, bearer(secret))
			if err := db.RevokeToken(tok.ID); err != nil {
				t.Fatal(err)
			}
			if status, b := finish(); status != http.StatusUnauthorized {
				t.Errorf("revoked while the body was on its way → %d %s", status, b)
			}
		})
	}
	if toks := must(db.ListTokens()); len(toks) != 6 {
		t.Errorf("%d tokens, want the 6 made here", len(toks))
	}
	if got := must(db.GetCacheByID(t.Context(), c.ID)); !got.Public {
		t.Error("a revoked token reconfigured the cache")
	}
}

type untouchedBody struct{ t *testing.T }

func (b untouchedBody) Read([]byte) (int, error) {
	b.t.Error("the body was read")
	return 0, io.EOF
}

func TestBodiesAreNotReadForStrangers(t *testing.T) {
	s, db, _ := newTestServerCfg(t, func(c *config.Config) { c.Security.AllowOpenBootstrap = false })
	must(db.CreateCache("admin", "private", true, 40))
	h := s.Handler()
	for _, r := range everyRoute(t, s) {
		if r.isUI() || (r.method != http.MethodPost && r.method != http.MethodPut && r.method != http.MethodPatch) {
			continue
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(r.method, r.path, untouchedBody{t}))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s → %d", r.method, r.path, w.Code)
		}
	}
	secret, _, err := db.CreateToken(0, "root", nil, []string{store.PermAdmin}, 0)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, api.RouteTokens, strings.NewReader(`{"name":"`+strings.Repeat("a", maxManageBody)+`"}`))
	req.Header = bearer(secret)
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized management body → %d", w.Code)
	}
}

type deadlines struct {
	http.ResponseWriter
	read, write []time.Time
}

func (d *deadlines) SetReadDeadline(t time.Time) error  { d.read = append(d.read, t); return nil }
func (d *deadlines) SetWriteDeadline(t time.Time) error { d.write = append(d.write, t); return nil }

func TestBodiesAndDownloadsHaveDeadlines(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	must(db.CreateCache("default", "c", true, 40))
	chunks, narHash, size := putChunks(t, ts, "c", [][]byte{bytes.Repeat([]byte("a"), 9000), bytes.Repeat([]byte("b"), 9000)})
	if status := putPathReq(t, ts, "c", h32, chunks, narHash, size); status != http.StatusOK {
		t.Fatal(status)
	}
	secret, _, err := db.CreateToken(0, "root", nil, []string{store.PermAdmin}, 0)
	if err != nil {
		t.Fatal(err)
	}
	push, _, err := db.CreateToken(0, "p", []string{"default/c"}, []string{store.PermPush}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for path, tok := range map[string]string{
		views.RouteLogin: "", api.RouteTokens: secret, api.Link(api.RouteMissingChunks, "default", "c"): push,
	} {
		w := &deadlines{ResponseWriter: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header = bearer(tok)
		s.Handler().ServeHTTP(w, req)
		if len(w.read) != 2 || w.read[0].IsZero() || !w.read[1].IsZero() {
			t.Errorf("%s: read deadlines %v, want one set and then lifted", path, w.read)
		}
	}
	for _, enc := range []string{"zstd", "identity", "gzip"} {
		w := &deadlines{ResponseWriter: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodGet, "/c/default/c/nar/"+h32+".nar", nil)
		req.Header.Set(api.HeaderAcceptEncoding, enc)
		s.Handler().ServeHTTP(w, req)
		if len(w.write) == 0 || time.Until(w.write[len(w.write)-1]) <= 0 {
			t.Errorf("%s download: write deadlines %v", enc, w.write)
		}
		if enc != "gzip" && len(w.write) != len(chunks) {
			t.Errorf("%s download: %d deadlines for %d chunks", enc, len(w.write), len(chunks))
		}
	}
}

func TestGzipPastTheLimitServesPlainBytes(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	must(db.CreateCache("default", "c", true, 40))
	data := bytes.Repeat([]byte("contents "), 1000)
	pushFake(t, ts, "c", h32, data, "")
	path := "/c/default/c/nar/" + h32 + ".nar"
	for i, want := range []string{"gzip", "", "gzip"} {
		if want == "" {
			for range cap(s.gzipSem) {
				s.gzipSem <- struct{}{}
			}
		}
		resp := rawGet(t, ts, path, "gzip", "")
		if got := resp.Header.Get(api.HeaderContentEncoding); got != want {
			t.Errorf("request %d: Content-Encoding %q, want %q", i, got, want)
		}
		var nar io.Reader = resp.Body
		if want == "gzip" {
			nar = must(gzip.NewReader(resp.Body))
		}
		if got := must(io.ReadAll(nar)); !bytes.Equal(got, data) {
			t.Errorf("request %d served %d other bytes", i, len(got))
		}
		resp.Body.Close()
		if want == "" {
			for range cap(s.gzipSem) {
				<-s.gzipSem
			}
		}
	}
}

func paddedFrame(s *Server, raw []byte, padding int) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{0x50, 0x2a, 0x4d, 0x18}, uint32(padding))
	return append(append(b, make([]byte, padding)...), chunk.Compress(s.enc, raw)...)
}

func TestAChunkCannotCarryExtraBytes(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	must(db.CreateCache("default", "c", true, 40))
	raw := []byte("tiny")
	hash, _, _ := fakeNar(raw)
	for name, tt := range map[string]struct {
		body []byte
		want int
	}{
		"padded a lot":    {paddedFrame(s, raw, 1<<20), http.StatusBadRequest},
		"padded a little": {paddedFrame(s, raw, 8), http.StatusBadRequest},
		"honest":          {chunk.Compress(s.enc, raw), http.StatusOK},
	} {
		req := must(http.NewRequest(http.MethodPut, ts.URL+"/c/default/c/api/chunk/"+hash, bytes.NewReader(tt.body)))
		req.Header.Set(api.HeaderContentEncoding, api.EncodingZstd)
		resp := must(http.DefaultClient.Do(req))
		resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("%s → %d, want %d", name, resp.StatusCode, tt.want)
		}
	}
}

func TestUnregisteredChunksCountAgainstThePlan(t *testing.T) {
	now := time.Now()
	used, limit := int64(0), int64(100)
	a := newUploadAllowances(time.Hour, func(context.Context, int64) (*store.Usage, error) {
		return &store.Usage{Resource: store.ResourceStorage, Used: used, Max: limit}, nil
	})
	a.now = func() time.Time { return now }
	take := func(n int64, want bool) {
		t.Helper()
		err := a.take(t.Context(), 1, n)
		var quota *store.QuotaError
		if (err == nil) != want || (err != nil && !errors.As(err, &quota)) {
			t.Fatalf("take %d: %v, want admitted: %t", n, err, want)
		}
	}
	take(60, true)
	take(41, false)
	take(40, true)
	take(1, false)
	used = 100 // the uploads became a path
	a.registered(1)
	take(1, false)
	used = 0 // and the path was evicted
	now = now.Add(usageAge + time.Second)
	take(100, true)
	take(1, false)
	now = now.Add(time.Hour + time.Second) // the sweep took the chunks
	take(100, true)

	a.measure = func(context.Context, int64) (*store.Usage, error) { return nil, nil }
	if err := a.take(t.Context(), 2, 1<<40); err != nil {
		t.Fatalf("no plan: %v", err)
	}
	a.measure = func(context.Context, int64) (*store.Usage, error) { return nil, errors.New("down") }
	if err := a.take(t.Context(), 3, 1); err == nil {
		t.Fatal("an unreadable plan admits uploads")
	}
}

func TestAnUploadPastThePlanIsRefused(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	c := must(db.CreateCache("default", "c", true, 40))
	plan := must(db.CreatePlan(&store.Plan{Name: "tiny", MaxStorage: 10}))
	if err := db.SetAccountPlan(c.AccountID, plan.ID); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		data string
		want int
	}{{"six by", http.StatusOK}, {"six by", http.StatusOK}, {"five!", http.StatusForbidden}, {"four", http.StatusOK}, {"1", http.StatusForbidden}} {
		hash, _, _ := fakeNar([]byte(step.data))
		if r := put(t, ts, api.Link(api.RouteChunk, "default", "c", hash), []byte(step.data), ""); r.StatusCode != step.want {
			t.Errorf("upload %q → %d, want %d", step.data, r.StatusCode, step.want)
		}
	}
}

func TestPutPathRefusesBeforeTheDatabaseWorks(t *testing.T) {
	_, db, ts, st := newCountingServer(t)
	must(db.CreateCache("default", "c", true, 40))
	data := bytes.Repeat([]byte("z"), 5000)
	hash, narHash, size := fakeNar(data)
	put(t, ts, "/c/default/c/api/chunk/"+hash, data, "").Body.Close()
	before := st.gets.Load()
	manyRefs := make([]string, maxReferences+1)
	for i := range manyRefs {
		manyRefs[i] = fakeStorePath(h32b)
	}
	good := api.PathReq{StorePath: fakeStorePath(h32), NarHash: narHash, NarSize: size, Chunks: []string{hash}}
	for name, edit := range map[string]func(*api.PathReq){
		"chunk hash":          func(r *api.PathReq) { r.Chunks = []string{"a"} },
		"too many references": func(r *api.PathReq) { r.References = manyRefs },
		"long name":           func(r *api.PathReq) { r.StorePath = "/nix/store/" + h32 + "-" + strings.Repeat("n", 212) },
		"long reference":      func(r *api.PathReq) { r.References = []string{"/nix/store/" + h32b + "-" + strings.Repeat("n", 212)} },
		"chunks do not add up": func(r *api.PathReq) {
			r.Chunks = []string{hash, hash, hash}
		},
	} {
		req := good
		edit(&req)
		resp := put(t, ts, api.Link(api.RoutePath, "default", "c"), must(json.Marshal(req)), "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s → %d, want 400", name, resp.StatusCode)
		}
	}
	if n := st.gets.Load() - before; n != 0 {
		t.Errorf("refused paths read %d chunks", n)
	}
	resp := postJSON(t, ts, api.Link(api.RouteMissingChunks, "default", "c"), api.MissingReq{Hashes: []string{"nope"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("get-missing-chunks with a malformed hash → %d", resp.StatusCode)
	}
}

type failingHas struct {
	storage.Storage
	fail bool
}

const secretPath = "/srv/secret-mount/chunks"

func (f *failingHas) Has(ctx context.Context, key string) (bool, error) {
	if f.fail {
		return false, &os.PathError{Op: "stat", Path: secretPath, Err: errors.New("permission denied")}
	}
	return f.Storage.Has(ctx, key)
}

func TestFailuresAreNotDescribedToStrangers(t *testing.T) {
	st := &failingHas{}
	s, db, ts := newTestServerWith(t, nil, func(inner storage.Storage) storage.Storage { st.Storage = inner; return st })
	must(db.CreateCache("default", "c", true, 40))
	pushFake(t, ts, "c", h32, []byte("hello"), "")
	check := func(path string) {
		t.Helper()
		resp := rawGet(t, ts, path, "", "")
		if b := strings.TrimSpace(body(t, resp)); resp.StatusCode != http.StatusInternalServerError || b != internalErrorMsg {
			t.Errorf("%s → %d %q", path, resp.StatusCode, b)
		}
	}
	st.fail = true
	check("/c/default/c/nar/" + h32 + ".nar")
	raw := must(sql.Open("sqlite", s.cfg.DBPath()))
	defer raw.Close()
	must(raw.Exec(`ALTER TABLE caches RENAME COLUMN pubkey TO gone`))
	check("/c/default/other/" + h32 + ".narinfo")
	secret, _, err := db.CreateToken(0, "root", nil, []string{store.PermAdmin}, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp := rawGet(t, ts, api.RouteCaches, "", secret)
	if b := body(t, resp); resp.StatusCode != http.StatusInternalServerError || !strings.Contains(b, internalErrorMsg) || strings.Contains(b, "pubkey") {
		t.Errorf("%s → %d %q", api.RouteCaches, resp.StatusCode, b)
	}
}

func TestMalformedStoreHashesAreNotRemembered(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	c := must(db.CreateCache("default", "c", true, 40))
	for _, hash := range []string{strings.Repeat("a", 5000), h32[1:], "e" + h32[1:]} {
		for _, path := range []string{"/c/default/c/" + hash + ".narinfo", "/c/default/c/nar/" + hash + ".nar"} {
			resp := rawGet(t, ts, path, "", "")
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%.40s → %d", path, resp.StatusCode)
			}
		}
		if version, ok := s.db.Version(); ok {
			if _, kept := s.absent.get(version, pathRef{cacheID: c.ID, storeHash: hash}); kept {
				t.Errorf("a miss for %.10s… was kept", hash)
			}
		}
	}
}

func TestWalletReadsOnlyWhatItCanHold(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, views.RouteAdmin, nil)
	r.AddCookie(&http.Cookie{Name: walletCookie, Value: strings.Repeat("a"+walletSep, 5000)})
	if n := len(walletIDs(r)); n != maxWallet {
		t.Fatalf("read %d sessions from the cookie, want %d", n, maxWallet)
	}
}

func TestOnlyListedProxiesNameTheClient(t *testing.T) {
	path := t.TempDir() + "/xilo.yaml"
	if err := os.WriteFile(path, []byte("trusted_proxies: [10.0.0.9, 2001:db8::/64]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: must(config.Load(path))}
	for _, tt := range []struct{ peer, forwarded, want string }{
		{"10.0.0.9:1", "198.51.100.7", "198.51.100.7"},
		{"[::ffff:10.0.0.9]:1", "198.51.100.7", "198.51.100.7"},
		{"[2001:db8::5]:1", "198.51.100.7:4711", "198.51.100.7"},
		{"10.0.0.8:1", "198.51.100.7", "10.0.0.8"},
		{"127.0.0.1:1", "198.51.100.7", "127.0.0.1"},
		{"10.0.0.9:1", "not an address", "10.0.0.9"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tt.peer
		r.Header.Set(api.HeaderForwardedFor, tt.forwarded)
		if got := s.clientIP(r); got != tt.want {
			t.Errorf("peer %s forwarding %q: %s, want %s", tt.peer, tt.forwarded, got, tt.want)
		}
	}
}

func TestSweepsTakeTurnsAndDeletionsAskForOne(t *testing.T) {
	s, db, _ := newTestServerCfg(t, func(c *config.Config) { c.GC.Grace = "0"; c.GC.Interval = "" })
	s.sweeping <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.runGC(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second sweep did not wait: %v", err)
	}
	<-s.sweeping

	if err := db.PutChunk(store.DefaultStorage, strings.Repeat("ab", 32), 25, 25, "k", 1); err != nil {
		t.Fatal(err)
	}
	s.sweepDelay = time.Millisecond
	ctx, stop := context.WithCancel(t.Context())
	defer func() { stop(); s.background.Wait() }()
	s.startGC(ctx)
	for range 100 {
		s.sweepSoon() // never blocks
	}
	for deadline := time.Now().Add(3 * time.Second); db.HasChunk(store.DefaultStorage, strings.Repeat("ab", 32)); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no sweep followed a deletion with gc.interval unset")
		}
	}
}

func TestTouchesAreBatchedAndForgotten(t *testing.T) {
	_, db, _ := newTestServerCfg(t, nil)
	c := must(db.CreateCache("default", "c", true, 40))
	if err := db.PutPath(c.ID, h32, &store.Path{StorePath: fakeStorePath(h32), NarHash: "sha256:h", NarSize: 1}); err != nil {
		t.Fatal(err)
	}
	if err := db.TouchPaths(c.ID, []string{h32}, 1, -1<<62); err != nil {
		t.Fatal(err)
	}
	l := newTouchLog(db)
	now := time.Now().Unix()
	for _, step := range []struct {
		after   int64
		pending int
	}{{0, 1}, {1, 1}, {touchInterval - 1, 1}, {touchInterval, 2}, {touchInterval + 5, 2}, {5 * touchInterval, 3}} {
		l.touch(c.ID, h32, now+step.after)
		if n := len(l.pending[c.ID]); n != step.pending {
			t.Fatalf("%d s in: %d bumps pending, want %d", step.after, n, step.pending)
		}
	}
	for hour := range int64(10) {
		l.touch(c.ID, fmt.Sprintf("%032d", hour), now+(6+hour)*touchInterval)
		if n := len(l.current) + len(l.previous); n > 2 {
			t.Fatalf("remembers %d paths after %d hours, want only the last two hours", n, hour)
		}
	}
	l.flush()
	if len(l.pending) != 0 {
		t.Fatalf("still pending after a flush: %v", l.pending)
	}
	evicted, err := db.EvictPathsOlderThan(now - 1)
	if err != nil || evicted.Total() != 0 {
		t.Fatalf("a pulled path was evicted as unused: %v, %v", evicted, err)
	}
}

func TestSignupAndPasswordRulesAgree(t *testing.T) {
	_, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	if err := db.SetSetting(store.SettingRegistrations, "1"); err != nil {
		t.Fatal(err)
	}
	admin := adminClient(t, ts)
	target := must(db.CreateUser("target", "t@x.test", passHash(t, "target-pass"), store.RoleUser))
	alice := must(db.CreateUser("alice", "a@x.test", passHash(t, "alicepass1"), store.RoleUser))
	ac := loginAs(t, ts, "alice", "alicepass1")
	for pw, want := range map[string]string{strings.Repeat("a", 7): "at least 8", strings.Repeat("a", 73): "at most 72"} {
		resp := must(http.PostForm(ts.URL+views.RouteRegister, url.Values{views.FieldUsername: {"new"}, views.FieldEmail: {"n@x.test"}, views.FieldPassword: {pw}}))
		if b := body(t, resp); !strings.Contains(b, want) {
			t.Errorf("register with %d bytes: %.120q", len(pw), b)
		}
		for path, form := range map[string]url.Values{
			views.RouteUsers: {views.FieldUsername: {"new"}, views.FieldEmail: {"n@x.test"}, views.FieldPassword: {pw}},
			fmt.Sprintf("/admin/users/%d/reset", target.ID): {views.FieldPassword: {pw}},
		} {
			if _, b := postFlash(t, admin, ts.URL+path, form); !strings.Contains(b, want) {
				t.Errorf("%s with %d bytes does not say %q", path, len(pw), want)
			}
		}
		if _, b := postFlash(t, ac.Client, ts.URL+views.RoutePassword, url.Values{views.FieldCurrent: {"alicepass1"}, views.FieldNew: {pw}, views.FieldConfirm: {pw}}); !strings.Contains(b, want) {
			t.Errorf("change to %d bytes does not say %q", len(pw), want)
		}
	}
	if _, err := db.GetUserByName("new"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a user with a refused password exists: %v", err)
	}
	if u := must(db.GetUser(alice.ID)); u.PassHash != alice.PassHash {
		t.Error("a refused password was stored")
	}
}

func TestQuotaRefusalsReachTheAPIAndThePage(t *testing.T) {
	_, db, ts := mtServer(t)
	plan := must(db.CreatePlan(&store.Plan{Name: "one", MaxCaches: 1, MaxMembers: 1}))
	alice := must(db.CreateUser("alice", "a@x.test", passHash(t, "alicepass1"), store.RoleUser))
	must(db.CreateUser("bob", "b@x.test", passHash(t, "bobspass11"), store.RoleUser))
	acme := must(db.CreateOrg("acme", alice.ID, plan.ID))
	must(db.CreateCache("acme", "first", true, 40))
	secret, _, err := db.CreateToken(acme.ID, "t", []string{"second"}, []string{store.PermCreate}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if resp, b := apiReq(t, ts, http.MethodPost, api.RouteCaches, secret, api.CreateCacheReq{Account: "acme", Name: "second"}); resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "at most 1 caches") {
		t.Errorf("api → %d %s", resp.StatusCode, b)
	}
	ac := loginAs(t, ts, "alice", "alicepass1")
	if _, b := postFlash(t, ac.Client, ts.URL+views.RouteCaches, url.Values{views.FieldName: {"second"}, views.FieldNamespace: {"acme"}}); !strings.Contains(b, "at most 1 caches") {
		t.Errorf("form: %.200q", b)
	}
	if _, b := postFlash(t, ac.Client, ts.URL+api.Link(views.RouteOrgMembers, "acme"), url.Values{views.FieldUser: {"bob"}}); !strings.Contains(b, "at most 1 members") {
		t.Errorf("member form: %.200q", b)
	}
	if n := len(must(db.ListAccountCaches(acme.ID))); n != 1 {
		t.Errorf("%d caches on a plan for one", n)
	}
}

func TestOversizedDurationsAreClamped(t *testing.T) {
	for value, want := range map[string]int64{"293": store.MaxRetention, "1e300": store.MaxRetention, "1": 31536000} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(url.Values{"x" + views.SuffixValue: {value}, "x" + views.SuffixUnit: {"y"}}.Encode()))
		r.Header.Set(api.HeaderContentType, api.MediaForm)
		if got, ok := formSeconds(r, "x"); !ok || got != want {
			t.Errorf("%s years = %d, %t; want %d", value, got, ok, want)
		}
		if got, ok := formBytes(r, "x"); !ok || got <= 0 {
			t.Errorf("%s units of bytes = %d, %t", value, got, ok)
		}
	}
}

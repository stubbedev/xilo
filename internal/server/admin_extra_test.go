package server

import (
	"context"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/store"
	"golang.org/x/crypto/bcrypt"
)

const (
	adminName = "admin"
	adminPass = "hunter2boogaloo"
)

// bootstrapAdmin sets the admin password directly in the store.
// bootstrapAdmin seeds what a single-tenant boot seeds: the instance
// superadmin, plus the workspace they own — a superadmin owns nothing on its
// own, so without one there would be nowhere to put a cache.
func bootstrapAdmin(t *testing.T, db *store.DB) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(adminPass), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	u, err := db.CreateUser("admin", "", string(hash), store.RoleSuperadmin)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := db.EnsureAccount(u.Name, store.KindOrg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MakeOwner(acc.ID, u.ID); err != nil {
		t.Fatal(err)
	}
}

// adminID returns the bootstrapped admin account's id.
func adminID(t *testing.T, db *store.DB) int64 {
	t.Helper()
	u, err := db.GetUserByName("admin")
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// adminClient logs in and returns a cookie-jar client plus the final response body.
func adminClient(t *testing.T, ts *httptest.Server) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	resp, err := c.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {adminPass}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != views.RouteAdmin {
		t.Fatalf("login → %d at %s", resp.StatusCode, resp.Request.URL)
	}
	return c
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAdminLoginLogout(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)

	// no admin yet: login POST re-renders the bootstrap login page
	resp, _ := http.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {"x"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pre-bootstrap login → %d", resp.StatusCode)
	}
	resp.Body.Close()

	bootstrapAdmin(t, db)

	// wrong password
	resp, _ = http.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {"nope"}})
	if b := body(t, resp); !strings.Contains(b, "Invalid username or password") {
		t.Fatalf("wrong password should re-render login: %q", b)
	}

	// anonymous GET /admin shows the login page, not the dashboard
	resp, _ = http.Get(ts.URL + views.RouteAdmin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anon /admin → %d", resp.StatusCode)
	}
	resp.Body.Close()

	c := adminClient(t, ts)

	// logged in: settings reachable
	resp, _ = c.Get(ts.URL + views.RouteSettings)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("settings → %d", resp.StatusCode)
	}
	resp.Body.Close()

	// logout drops the session
	resp, _ = c.PostForm(ts.URL+views.RouteLogout, nil)
	resp.Body.Close()
	nr := &http.Client{Jar: c.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ = nr.Get(ts.URL + views.RouteSettings)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("post-logout settings → %d want 303", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestAdminCSRF(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	// cross-origin POST → 403
	req, _ := http.NewRequest(http.MethodPost, ts.URL+views.RouteCaches, strings.NewReader("name=x"))
	req.Header.Set(api.HeaderContentType, api.MediaForm)
	req.Header.Set(api.HeaderOrigin, "http://evil.example")
	resp, _ := c.Do(req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST → %d want 403", resp.StatusCode)
	}
	resp.Body.Close()

	// same-origin POST → cache created
	req, _ = http.NewRequest(http.MethodPost, ts.URL+views.RouteCaches, strings.NewReader(url.Values{views.FieldName: {"csrf-ok"}, views.FieldNamespace: {"default"}}.Encode()))
	req.Header.Set(api.HeaderContentType, api.MediaForm)
	req.Header.Set(api.HeaderOrigin, ts.URL)
	resp, _ = c.Do(req)
	resp.Body.Close()
	if _, err := db.GetCache(context.Background(), "default", "csrf-ok"); err != nil {
		t.Fatalf("same-origin create failed: %v", err)
	}
}

func TestAdminCacheCRUD(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	// create via form (private, clamped priority)
	resp, _ := c.PostForm(ts.URL+views.RouteCaches, url.Values{views.FieldName: {"web"}, views.FieldNamespace: {"default"}, views.FieldPriority: {"500"}, views.FieldPrivate: {"on"}})
	resp.Body.Close()
	cc, err := db.GetCache(context.Background(), "default", "web")
	if err != nil {
		t.Fatal(err)
	}
	if cc.Public || cc.Priority != 100 {
		t.Fatalf("created cache: public=%v priority=%d", cc.Public, cc.Priority)
	}

	// duplicate name → flash + redirect back to the dashboard (PRG), and the
	// landing page carries the error message.
	resp, _ = c.PostForm(ts.URL+views.RouteCaches, url.Values{views.FieldName: {"web"}, views.FieldNamespace: {"default"}})
	if b := body(t, resp); resp.StatusCode != http.StatusOK || resp.Request.URL.Path != views.RouteAdmin || !contains(b, "That name is taken") {
		t.Errorf("duplicate cache name → %d at %s", resp.StatusCode, resp.Request.URL.Path)
	}

	// detail page renders (with paths, search, sort, past-the-end page)
	pushFake(t, ts, "web", h32, []byte("some path data"), "")
	for _, q := range []string{"", "?q=pkg&sort=size&dir=asc", "?page[number]=99&page[size]=5", "?q=zzznomatch"} {
		resp, _ := c.Get(ts.URL + api.Link(views.RouteCache, "default", "web") + q)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("cache detail %q → %d", q, resp.StatusCode)
		}
		resp.Body.Close()
	}
	resp, _ = c.Get(ts.URL + api.Link(views.RouteCache, "default", "ghost"))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown cache detail → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// path detail: the pushed path renders (narinfo URL, chunk table, paging
	// past the end clamps); an unknown hash and an unknown cache are 404s.
	resp, _ = c.Get(ts.URL + "/admin/cache/default/web/path/" + h32 + "?chunks[number]=9")
	if b := body(t, resp); resp.StatusCode != http.StatusOK || !contains(b, h32+".narinfo") || !contains(b, "Chunks") {
		t.Errorf("path detail → %d", resp.StatusCode)
	}
	for _, p := range []string{"/admin/cache/default/web/path/" + strings.Repeat("z", 32), "/admin/cache/default/ghost/path/" + h32} {
		resp, _ = c.Get(ts.URL + p)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s → %d want 404", p, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// configure: retention 1 day, cap 1 MiB, public again, priority 7
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteCacheConfigure, "default", "web"), url.Values{
		views.FieldPriority:                      {"7"},
		views.FieldRetention + views.SuffixValue: {"1"}, views.FieldRetention + views.SuffixUnit: {"d"},
		views.FieldMaxSize + views.SuffixValue: {"1"}, views.FieldMaxSize + views.SuffixUnit: {"MiB"},
	})
	resp.Body.Close()
	cc, _ = db.GetCache(context.Background(), "default", "web")
	if !cc.Public || cc.Priority != 7 || cc.Retention != 86400 || cc.MaxBytes != 1<<20 {
		t.Fatalf("configured cache: %+v", cc)
	}
	// The settings list posts every field on every change, so a box left empty
	// is a decision — keep forever, no cap — not a field to leave alone.
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteCacheConfigure, "default", "web"), url.Values{
		views.FieldPriority:                      {"7"},
		views.FieldRetention + views.SuffixValue: {""}, views.FieldRetention + views.SuffixUnit: {"d"},
		views.FieldMaxSize + views.SuffixValue: {""}, views.FieldMaxSize + views.SuffixUnit: {"MiB"},
	})
	resp.Body.Close()
	cc, _ = db.GetCache(context.Background(), "default", "web")
	if cc.Retention != 0 || cc.MaxBytes != 0 {
		t.Errorf("emptied retention/cap → %d/%d want 0/0", cc.Retention, cc.MaxBytes)
	}
	// A field the request never carried still keeps what is stored.
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteCacheConfigure, "default", "web"), url.Values{views.FieldPriority: {"9"}})
	resp.Body.Close()
	// ...and htmx gets the fresh page in place of the redirect, since the GET a
	// redirect asks for can come out of the browser's own admin cache.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+api.Link(views.RouteCacheConfigure, "default", "web"),
		strings.NewReader("priority=11&retention_value=2&retention_unit=d"))
	req.Header.Set(api.HeaderContentType, api.MediaForm)
	req.Header.Set("HX-Request", "true")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatalf("hx configure: %v", err)
	}
	if b := body(t, resp); resp.StatusCode != http.StatusOK || !contains(b, "Settings") {
		t.Errorf("hx configure → %d, body %d bytes", resp.StatusCode, len(b))
	}
	if got := resp.Header.Get("HX-Push-Url"); got != "false" {
		t.Errorf("hx configure HX-Push-Url = %q want false", got)
	}
	cc, _ = db.GetCache(context.Background(), "default", "web")
	if cc.Priority != 11 || cc.Retention != 2*86400 {
		t.Errorf("hx configure saved %+v", cc)
	}
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteCacheConfigure, "default", "ghost"), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("configure unknown cache → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// rotate key
	oldKey := cc.PubKey
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteCacheRotate, "default", "web"), nil)
	if b := body(t, resp); !strings.Contains(b, "rotated") {
		t.Fatalf("rotate response: %q", b)
	}
	cc, _ = db.GetCache(context.Background(), "default", "web")
	if cc.PubKey == oldKey {
		t.Fatal("pubkey did not rotate")
	}

	// delete
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteCacheDelete, "default", "web"), nil)
	resp.Body.Close()
	if _, err := db.GetCache(context.Background(), "default", "web"); err == nil {
		t.Fatal("cache still exists after delete")
	}

	// unauthenticated mutation redirects to login
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ = nr.PostForm(ts.URL+views.RouteCaches, url.Values{views.FieldName: {"anon"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("anon create cache → %d want 303", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestPathChunkPager(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	if _, err := db.CreateCache("default", "web", true, 40); err != nil {
		t.Fatal(err)
	}
	hashes := pushChunked(t, ts, "web", h32, [][]byte{[]byte("first chunk bytes"), []byte("second chunk bytes")}, nil, "").Chunks

	page := ts.URL + "/admin/cache/default/web/path/" + h32
	resp, _ := c.Get(page + "?chunks[size]=1")
	first := body(t, resp)
	if !contains(first, hashes[0][len(hashes[0])-12:]) || contains(first, hashes[1][len(hashes[1])-12:]) {
		t.Fatal("page 1 should list only the first chunk")
	}
	next := html.UnescapeString(attrAfter(t, first, `id="chunk-list-next"`, "href"))
	if strings.Contains(next, "#") {
		t.Fatalf("next link %q carries a fragment, which swallows its query", next)
	}
	resp, _ = c.Get(ts.URL + next)
	second := body(t, resp)
	if !contains(second, hashes[1][len(hashes[1])-12:]) || contains(second, hashes[0][len(hashes[0])-12:]) {
		t.Fatalf("following next (%s) did not render the second chunk", next)
	}
	if !contains(second, `id="chunk-list"`) || !strings.Contains(attrsAfter(t, second, "<details")+" ", " open ") {
		t.Error("page 2 must render the swap region with the chunk list open")
	}
}

func TestAdminTokenCRUD(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	// Tokens always belong to the acting user's account (viewing context or
	// personal account) — here the admin's personal "admin" account.
	db.CreateCache("admin", "c", true, 40)
	c := adminClient(t, ts)

	resp, _ := c.PostForm(ts.URL+views.RouteTokens, url.Values{
		views.FieldName: {"ci"}, views.FieldCache: {"admin/c"}, "push": {"on"}, "pull": {"on"},
		views.FieldTTL: {"604800"},
	})
	if b := body(t, resp); !strings.Contains(b, "created") {
		t.Fatalf("token create response: %q", b)
	}
	toks, _ := db.ListTokens()
	if len(toks) != 1 || toks[0].Name != "ci" || toks[0].Expires == 0 {
		t.Fatalf("tokens after create: %+v", toks)
	}
	id := toks[0].ID

	// edit: rename, pull only, permanent
	resp, _ = c.PostForm(ts.URL+"/admin/tokens/"+strconv.FormatInt(id, 10)+"/edit", url.Values{
		views.FieldName: {"ci2"}, views.FieldCache: {"admin/c"}, "pull": {"on"}, views.FieldPermanent: {"on"},
	})
	resp.Body.Close()
	tok, _ := db.GetToken(id)
	if tok.Name != "ci2" || tok.Expires != 0 || len(tok.Perms) != 1 || tok.Perms[0] != "pull" {
		t.Fatalf("edited token: %+v", tok)
	}

	// edit unknown id → 404
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteTokenEdit, "99999"), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("edit missing token → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// revoke
	resp, _ = c.PostForm(ts.URL+"/admin/tokens/"+strconv.FormatInt(id, 10)+"/revoke", nil)
	resp.Body.Close()
	tok, _ = db.GetToken(id)
	if !tok.Revoked {
		t.Fatal("token not revoked")
	}

	// dashboard with search/sort/pagination params still renders
	resp, _ = c.Get(ts.URL + views.RouteAdmin + "?caches[q]=c&tokens[q]=ci&tokens[sort]=expires&tokens[dir]=asc&tokens[number]=1&tokens[size]=5")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("filtered dashboard → %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestAdminGC(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(cfg *config.Config) {
		cfg.GC.Grace = "0"
		cfg.GC.Retention = "1h"
		cfg.Limits.Total = "10GB"
	})
	bootstrapAdmin(t, db)
	cache, _ := db.CreateCache("default", "c", true, 40)
	pushFake(t, ts, "c", h32, []byte("cap-evicted path data"), "")
	// 1-byte cap: the pushed path is over it and gets evicted, its chunk swept.
	// The 2h per-cache retention overrides the 1h global (nothing is that old).
	if err := db.UpdateCache(cache.ID, true, 40, 7200, 1); err != nil {
		t.Fatal(err)
	}
	c := adminClient(t, ts)
	time.Sleep(1100 * time.Millisecond)
	resp, _ := c.PostForm(ts.URL+views.RouteGC, nil)
	if b := body(t, resp); !strings.Contains(b, "Removed") {
		t.Fatalf("gc response: %q", b)
	}
	if resp, _ := http.Get(ts.URL + "/c/default/c/" + h32 + ".narinfo"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("path survived GC: %d", resp.StatusCode)
	}
	g, _ := db.GlobalStats()
	if g.StoredBytes != 0 {
		t.Fatalf("chunks survived GC: %d bytes", g.StoredBytes)
	}
}

func TestChangePassword(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	post := func(cur, next, confirm string) string {
		resp, _ := c.PostForm(ts.URL+views.RoutePassword, url.Values{
			views.FieldCurrent: {cur}, views.FieldNew: {next}, views.FieldConfirm: {confirm},
		})
		return body(t, resp)
	}
	if b := post("wrong", "NewPass123456", "NewPass123456"); !strings.Contains(b, "incorrect") {
		t.Errorf("wrong current: %q", b)
	}
	if b := post(adminPass, "short", "short"); !strings.Contains(b, "at least 8") {
		t.Errorf("short new: %q", b)
	}
	if b := post(adminPass, "NewPass123456", "different123"); !strings.Contains(b, "do not match") {
		t.Errorf("mismatch: %q", b)
	}
	if b := post(adminPass, "NewPass123456", "NewPass123456"); !strings.Contains(b, "Password changed") {
		t.Errorf("good change: %q", b)
	}
	// new password logs in
	jar, _ := cookiejar.New(nil)
	c2 := &http.Client{Jar: jar}
	resp, _ := c2.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {"NewPass123456"}})
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != views.RouteAdmin {
		t.Fatalf("login with new password → %d", resp.StatusCode)
	}
	resp.Body.Close()

	// live hint endpoint: anon 401, logged-in 200
	resp, _ = http.PostForm(ts.URL+views.RoutePasswordCheck, url.Values{views.FieldNew: {"x"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anon password check → %d want 401", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = c2.PostForm(ts.URL+views.RoutePasswordCheck, url.Values{views.FieldNew: {"NewPass123456"}, views.FieldConfirm: {""}})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("password check → %d", resp.StatusCode)
	}
	resp.Body.Close()
}

// attrsAfter is the rest of the tag that marker is in.
func attrsAfter(t *testing.T, page, marker string) string {
	t.Helper()
	_, rest, found := strings.Cut(page, marker)
	attrs, _, closed := strings.Cut(rest, ">")
	if !found || !closed {
		t.Fatalf("the page has no %s", marker)
	}
	return attrs
}

func attrAfter(t *testing.T, page, marker, attr string) string {
	t.Helper()
	_, rest, found := strings.Cut(attrsAfter(t, page, marker), attr+`="`)
	value, _, closed := strings.Cut(rest, `"`)
	if !found || !closed {
		t.Fatalf("%s has no %s", marker, attr)
	}
	return value
}

func pendingTicket(t *testing.T, page string) string {
	t.Helper()
	return attrAfter(t, page, `name="`+views.FieldPending+`"`, "value")
}

// wrongCode returns a 6-digit code that is NOT valid for secret around now.
func wrongCode(secret []byte) string {
	valid := map[string]bool{}
	for _, skew := range []int{-1, 0, 1} {
		valid[totpCode(secret, time.Now().Add(time.Duration(skew)*30*time.Second))] = true
	}
	for _, c := range []string{"000000", "111111", "222222", "333333"} {
		if !valid[c] {
			return c
		}
	}
	return "999999"
}

func TestTOTPEnrollAndTwoStepLogin(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	// enroll: stores a secret and renders the QR
	resp, _ := c.PostForm(ts.URL+views.RouteTOTPEnroll, url.Values{views.FieldCurrent: {adminPass}})
	if b := body(t, resp); !strings.Contains(b, "data:image/png") {
		t.Fatalf("enroll page missing QR: %.100q", b)
	}
	secret, enabled, err := db.UserTOTP(adminID(t, db))
	if err != nil || enabled || len(secret) == 0 {
		t.Fatalf("post-enroll totp state: enabled=%v err=%v", enabled, err)
	}

	// enable with a wrong code re-renders the enroll form
	resp, _ = c.PostForm(ts.URL+views.RouteTOTPEnable, url.Values{views.FieldCode: {wrongCode(secret)}})
	if b := body(t, resp); !strings.Contains(b, "t match") { // "didn't" arrives HTML-escaped
		t.Fatalf("wrong enable code: %.200q", b)
	}
	// correct code enables
	resp, _ = c.PostForm(ts.URL+views.RouteTOTPEnable, url.Values{views.FieldCode: {totpCode(secret, time.Now())}})
	if b := body(t, resp); !strings.Contains(b, "enabled") {
		t.Fatalf("enable: %.200q", b)
	}

	// fresh login now requires the second step
	jar, _ := cookiejar.New(nil)
	c2 := &http.Client{Jar: jar}
	resp, _ = c2.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {adminPass}})
	b := body(t, resp)
	pending := pendingTicket(t, b)

	// wrong 2FA code → ticket is burned, user is sent back to the password
	// step (no retrying one ticket against the whole ±1-step window).
	resp, _ = c2.PostForm(ts.URL+views.RouteLoginCode, url.Values{views.FieldPending: {pending}, views.FieldCode: {wrongCode(secret)}})
	if b := body(t, resp); !strings.Contains(b, "Invalid two-factor code") {
		t.Fatalf("wrong 2fa code: %.200q", b)
	}
	// the burned ticket no longer works → back to password step
	resp, _ = c2.PostForm(ts.URL+views.RouteLoginCode, url.Values{views.FieldPending: {pending}, views.FieldCode: {totpCode(secret, time.Now())}})
	if b := body(t, resp); !strings.Contains(b, "expired") {
		t.Fatalf("reused burned ticket: %.200q", b)
	}
	// bogus ticket → back to password step
	resp, _ = c2.PostForm(ts.URL+views.RouteLoginCode, url.Values{views.FieldPending: {"bogus"}, views.FieldCode: {"123456"}})
	if b := body(t, resp); !strings.Contains(b, "expired") {
		t.Fatalf("bogus pending: %.200q", b)
	}
	// re-do the password step for a fresh ticket, then the correct code wins
	resp, _ = c2.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {adminPass}})
	pending = pendingTicket(t, body(t, resp))
	resp, _ = c2.PostForm(ts.URL+views.RouteLoginCode, url.Values{views.FieldPending: {pending}, views.FieldCode: {totpCode(secret, time.Now())}})
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != views.RouteAdmin {
		t.Fatalf("2fa login → %d at %s", resp.StatusCode, resp.Request.URL)
	}
	resp.Body.Close()
	resp, _ = c2.Get(ts.URL + views.RouteSettings)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-2fa settings → %d", resp.StatusCode)
	}
	resp.Body.Close()

	// disable — requires re-auth with the current password
	if resp, _ := c2.PostForm(ts.URL+views.RouteTOTPDisable, nil); func() bool {
		b := body(t, resp)
		return !strings.Contains(b, "incorrect")
	}() {
		t.Fatal("disable without password should be refused")
	}
	if _, on, _ := db.UserTOTP(adminID(t, db)); !on {
		t.Fatal("totp disabled without password")
	}
	resp, _ = c2.PostForm(ts.URL+views.RouteTOTPDisable, url.Values{views.FieldCurrent: {adminPass}})
	if b := body(t, resp); !strings.Contains(b, "disabled") {
		t.Fatalf("disable: %.200q", b)
	}
	if _, on, _ := db.UserTOTP(adminID(t, db)); on {
		t.Fatal("totp still enabled")
	}
}

func TestLoginCodeAfterTOTPDisabledMidFlight(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	resp, _ := c.PostForm(ts.URL+views.RouteTOTPEnroll, url.Values{views.FieldCurrent: {adminPass}})
	resp.Body.Close()
	secret, _, _ := db.UserTOTP(adminID(t, db))
	resp, _ = c.PostForm(ts.URL+views.RouteTOTPEnable, url.Values{views.FieldCode: {totpCode(secret, time.Now())}})
	resp.Body.Close()

	jar, _ := cookiejar.New(nil)
	c2 := &http.Client{Jar: jar}
	resp, _ = c2.PostForm(ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {adminPass}})
	pending := pendingTicket(t, body(t, resp))
	// admin disables 2FA while the second step is pending
	db.SetUserTOTPEnabled(adminID(t, db), false)
	resp, _ = c2.PostForm(ts.URL+views.RouteLoginCode, url.Values{views.FieldPending: {pending}, views.FieldCode: {"whatever"}})
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != views.RouteAdmin {
		t.Fatalf("mid-flight disabled login → %d at %s", resp.StatusCode, resp.Request.URL)
	}
	resp.Body.Close()
}

func TestPasskeyEndpoints(t *testing.T) {
	// webauthn requires a real-looking RP domain; the default test BaseURL
	// ("http://example", no dot) fails relying-party validation.
	_, db, ts := newTestServerCfg(t, func(cfg *config.Config) { cfg.BaseURL = "http://localhost:8080" })
	bootstrapAdmin(t, db)

	// no passkeys: login begin refuses
	resp, _ := http.Post(ts.URL+views.RoutePasskeyLoginBegin, "", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("login begin sans passkeys → %d want 400", resp.StatusCode)
	}
	resp.Body.Close()

	c := adminClient(t, ts)

	// register begin returns creation options
	resp, _ = c.PostForm(ts.URL+views.RoutePasskeyRegisterBegin, url.Values{views.FieldCurrent: {adminPass}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register begin → %d", resp.StatusCode)
	}
	var opts map[string]any
	json.NewDecoder(resp.Body).Decode(&opts)
	resp.Body.Close()
	if opts["publicKey"] == nil {
		t.Fatalf("register begin options: %v", opts)
	}

	resp, _ = c.Post(ts.URL+views.RoutePasskeyRegisterFinish, "application/json", strings.NewReader("{}"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("garbage register finish → %d want 400", resp.StatusCode)
	}
	resp.Body.Close()

	// seed one readable and one unreadable credential row
	blob, _ := json.Marshal(webauthn.Credential{ID: []byte("cred-id")})
	db.AddPasskey(adminID(t, db), "good", blob)
	db.AddPasskey(adminID(t, db), "bad", []byte("not-json"))

	resp, _ = http.Post(ts.URL+views.RoutePasskeyLoginBegin, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login begin with passkey → %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = http.Post(ts.URL+views.RoutePasskeyLoginFinish, "application/json", strings.NewReader("{}"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("garbage login finish → %d want 400 (unparsable body)", resp.StatusCode)
	}
	resp.Body.Close()

	// delete
	pks, _ := db.ListPasskeys()
	resp, _ = c.PostForm(ts.URL+"/admin/passkeys/"+strconv.FormatInt(pks[0].ID, 10)+"/delete", url.Values{views.FieldCurrent: {adminPass}})
	resp.Body.Close()
	after, _ := db.ListPasskeys()
	if len(after) != len(pks)-1 {
		t.Fatalf("passkey delete: %d → %d", len(pks), len(after))
	}
}

func TestStatusPagesAndData(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	db.CreateCache("default", "c", true, 40)
	pushFake(t, ts, "c", h32, []byte("status traffic"), "")
	getNar(t, ts, "/c/default/c/nar/"+h32+".nar", "")
	s.sampleStatus()
	s.sampleStatus()

	c := adminClient(t, ts)
	for _, q := range []string{"", "?window=30&rate=2", "?window=720", "?from=2026-01-01&to=2026-01-02", "?window=junk&rate=junk"} {
		resp, _ := c.Get(ts.URL + views.RouteStatus + q)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status %q → %d", q, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// data endpoint: anon 401, session 200 with 4 charts
	resp, _ := http.Get(ts.URL + views.RouteStatusData)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anon status data → %d want 401", resp.StatusCode)
	}
	resp.Body.Close()
	resp, _ = c.Get(ts.URL + views.RouteStatusData + "?window=10")
	var sj struct {
		Healthy      bool                       `json:"healthy"`
		Charts       map[string]json.RawMessage `json:"charts"`
		PathsPushed  string                     `json:"pathsPushed"`
		PathsAdopted string                     `json:"pathsAdopted"`
		ChunksRecv   string                     `json:"chunksRecv"`
		ChunksDedup  string                     `json:"chunksDedup"`
	}
	json.NewDecoder(resp.Body).Decode(&sj)
	resp.Body.Close()
	if !sj.Healthy || len(sj.Charts) != 4 {
		t.Fatalf("status json: healthy=%v charts=%d", sj.Healthy, len(sj.Charts))
	}
	// The poller refreshes the push-side tiles from these fields, so they must
	// always be present (a missing one would blank its tile on first refresh).
	if sj.PathsPushed == "" || sj.PathsAdopted == "" || sj.ChunksRecv == "" || sj.ChunksDedup == "" {
		t.Fatalf("status json missing push counters: %+v", sj)
	}
}

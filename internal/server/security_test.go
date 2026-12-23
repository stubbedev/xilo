package server

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/store"
)

type recordedRoutes []string

func (rr *recordedRoutes) HandleFunc(pattern string, _ func(http.ResponseWriter, *http.Request)) {
	*rr = append(*rr, pattern)
}

type route struct{ method, path string }

// everyRoute lists what the server registers, with each wildcard filled in, so
// a route added tomorrow is covered by the tests below without being named.
func everyRoute(t *testing.T, s *Server) []route {
	t.Helper()
	var rr recordedRoutes
	s.registerRoutes(&rr)
	values := strings.NewReplacer(
		"{account}", "admin", "{cache}", "private", "{name}", "private", "{slug}", "admin",
		"{id}", "1", "{uid}", "1", "{hash}", h32, "{file}", h32+".narinfo",
	)
	out := make([]route, 0, len(rr))
	for _, pattern := range rr {
		method, path, ok := strings.Cut(values.Replace(pattern), " ")
		if !ok || strings.Contains(path, "{") {
			t.Fatalf("route %q: no method, or a wildcard this test cannot fill in", pattern)
		}
		out = append(out, route{method, path})
	}
	return out
}

func (r route) isUI() bool { return isUIPath(r.path) }

func noRedirects(jar http.CookieJar) *http.Client {
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func send(t *testing.T, c *http.Client, ts *httptest.Server, r route, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequest(r.method, ts.URL+r.path, strings.NewReader(`{"account":"admin","name":"planted"}`))
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(req.Header, header)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func gatedServer(t *testing.T) (*Server, *store.DB, *httptest.Server) {
	t.Helper()
	s, db, ts := newTestServerCfg(t, func(c *config.Config) {
		c.SelfService = true
		c.Security.AllowOpenBootstrap = false
		c.BaseURL = testOrigin
	})
	bootstrapAdmin(t, db)
	if _, err := db.CreateCache("admin", "private", false, 40); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.CreateToken(0, "unrelated", []string{"admin/private"}, []string{"pull"}, 0); err != nil {
		t.Fatal(err)
	}
	return s, db, ts
}

func TestEveryRouteRefusesAnonymous(t *testing.T) {
	s, _, ts := gatedServer(t)
	public := map[route]bool{
		{"GET", "/"}: true, {"GET", "/healthz"}: true,
		{"GET", "/admin"}: true, {"GET", "/admin/signin"}: true,
		{"GET", "/register"}: true, {"POST", "/register"}: true,
		{"POST", "/admin/login"}: true, {"POST", "/admin/login/code"}: true, {"POST", "/admin/logout"}: true,
		{"POST", "/admin/login/passkey/begin"}: true, {"POST", "/admin/login/passkey/finish"}: true,
	}
	for _, r := range everyRoute(t, s) {
		if public[r] {
			delete(public, r)
			continue
		}
		resp := send(t, noRedirects(nil), ts, r, nil)
		resp.Body.Close()
		sentToSignIn := resp.StatusCode == http.StatusSeeOther && resp.Header.Get("Location") == "/admin"
		refused := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound
		if !sentToSignIn && !refused {
			t.Errorf("%s %s answers an anonymous caller with %d", r.method, r.path, resp.StatusCode)
		}
		if resp.Header.Get("Set-Cookie") != "" {
			t.Errorf("%s %s hands an anonymous caller a cookie", r.method, r.path)
		}
	}
	for r := range public {
		t.Errorf("%s %s is listed as public but not registered", r.method, r.path)
	}
}

func TestEveryFormRefusesAnotherOrigin(t *testing.T) {
	s, db, ts := gatedServer(t)
	c := adminClient(t, ts)
	browsers := map[string]http.Header{
		"origin":         {"Origin": {"https://evil.example"}},
		"opaque origin":  {"Origin": {"null"}},
		"fetch metadata": {"Sec-Fetch-Site": {"cross-site"}},
		"sibling site":   {"Sec-Fetch-Site": {"same-site"}},
	}
	for _, r := range everyRoute(t, s) {
		if !r.isUI() || r.method == http.MethodGet {
			continue
		}
		for name, header := range browsers {
			resp := send(t, noRedirects(c.Jar), ts, r, header)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Set-Cookie") != "" {
				t.Errorf("%s: %s %s → %d, cookie %q", name, r.method, r.path, resp.StatusCode, resp.Header.Get("Set-Cookie"))
			}
		}
	}
	if u, err := db.GetUserByName("admin"); err != nil || !u.Superadmin() {
		t.Fatalf("admin after the forged posts: %+v, %v", u, err)
	}
	if resp, err := c.Get(ts.URL + "/admin/account"); err != nil || resp.Request.URL.Path != "/admin/account" {
		t.Fatal("a forged logout ended the session")
	}
}

func TestInstanceRoutesRefuseOrdinaryUsers(t *testing.T) {
	s, db, ts := gatedServer(t)
	if _, err := db.CreateUser("mallory", "", passHash(t, "mallorypass"), "user"); err != nil {
		t.Fatal(err)
	}
	c := loginAs(t, ts, "mallory", "mallorypass")
	own := map[string]bool{
		"/": true, "/healthz": true, "/register": true, "/admin": true, "/admin/signin": true,
		"/admin/login": true, "/admin/login/code": true, "/admin/login/passkey/begin": true, "/admin/login/passkey/finish": true,
		"/admin/logout": true, "/admin/session/switch": true, "/admin/context": true,
		"/admin/account": true, "/admin/account/email": true, "/admin/account/appearance": true,
		"/admin/account/password": true, "/admin/account/password/check": true,
		"/admin/account/totp/enroll": true, "/admin/account/totp/enable": true, "/admin/account/totp/disable": true,
		"/admin/passkeys/register/begin": true, "/admin/passkeys/register/finish": true, "/admin/passkeys/1/delete": true,
		"/admin/orgs": true, "/admin/neworg": true, "/admin/caches": true, "/admin/tokens": true,
	}
	for _, r := range everyRoute(t, s) {
		if own[r.path] {
			continue
		}
		resp := send(t, noRedirects(c.Jar), ts, r, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s answers someone else's ordinary user with %d", r.method, r.path, resp.StatusCode)
		}
	}
	if _, err := db.GetCache(context.Background(), "admin", "private"); err != nil {
		t.Fatalf("the admin's cache is gone: %v", err)
	}
}

func enableTOTP(t *testing.T, db *store.DB, userID int64) []byte {
	t.Helper()
	secret, err := newTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetUserTOTPSecret(userID, secret); err != nil {
		t.Fatal(err)
	}
	if err := db.SetUserTOTPEnabled(userID, true); err != nil {
		t.Fatal(err)
	}
	return secret
}

func TestSessionAloneCannotTouchTheSecondFactor(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	id := adminID(t, db)

	for _, form := range []url.Values{nil, {"current": {"wrong"}}} {
		if _, b := postFlash(t, c, ts.URL+"/admin/account/totp/enroll", form); strings.Contains(b, "data:image/png") || !strings.Contains(b, "incorrect") {
			t.Fatalf("enroll with %v: %.200q", form, b)
		}
		if secret, _, err := db.UserTOTP(id); err != nil || len(secret) != 0 {
			t.Fatalf("enroll with %v stored a secret (%v)", form, err)
		}
	}

	secret := enableTOTP(t, db, id)
	for name, attempt := range map[string]struct {
		path string
		form url.Values
	}{
		"re-enroll":                   {"/admin/account/totp/enroll", nil},
		"re-enroll with the password": {"/admin/account/totp/enroll", url.Values{"current": {adminPass}}},
		"enable with a wrong code":    {"/admin/account/totp/enable", url.Values{"code": {wrongCode(secret)}}},
		"enable with a valid code":    {"/admin/account/totp/enable", url.Values{"code": {totpCode(secret, time.Now())}}},
		"disable":                     {"/admin/account/totp/disable", nil},
	} {
		_, b := postFlash(t, c, ts.URL+attempt.path, attempt.form)
		if strings.Contains(b, secretB32(secret)) || strings.Contains(b, "data:image/png") {
			t.Errorf("%s shows a secret", name)
		}
		if got, on, err := db.UserTOTP(id); err != nil || !on || string(got) != string(secret) {
			t.Errorf("%s changed the active second factor: on=%v err=%v", name, on, err)
		}
	}
	jar, _ := cookiejar.New(nil)
	if _, b := postFlash(t, &http.Client{Jar: jar}, ts.URL+"/admin/login", url.Values{"username": {"admin"}, "password": {adminPass}}); !strings.Contains(b, `name="pending"`) {
		t.Fatal("the password alone signs in again")
	}
}

func TestTOTPCodeSignsInOnce(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	id := adminID(t, db)
	secret := enableTOTP(t, db, id)
	code := totpCode(secret, time.Now())
	login := func() string {
		jar, _ := cookiejar.New(nil)
		pending, err := s.sess.createPending(id)
		if err != nil {
			t.Fatal(err)
		}
		_, b := postFlash(t, &http.Client{Jar: jar}, ts.URL+"/admin/login/code", url.Values{"pending": {pending}, "code": {code}})
		return b
	}
	if b := login(); strings.Contains(b, "Invalid two-factor code") {
		t.Fatalf("first use: %.200q", b)
	}
	if b := login(); !strings.Contains(b, "Invalid two-factor code") {
		t.Fatalf("an observed code signs in a second time: %.200q", b)
	}
}

func TestStepUpIsThrottled(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	for range attemptBurst {
		postFlash(t, c, ts.URL+"/admin/account/password", url.Values{"current": {"guess"}, "new": {"newpassword1"}, "confirm": {"newpassword1"}})
	}
	for path, form := range map[string]url.Values{
		"/admin/account/password":     {"current": {adminPass}, "new": {"newpassword1"}, "confirm": {"newpassword1"}},
		"/admin/account/totp/enroll":  {"current": {adminPass}},
		"/admin/account/totp/disable": {"current": {adminPass}},
	} {
		if _, b := postFlash(t, c, ts.URL+path, form); !strings.Contains(b, "Too many") {
			t.Errorf("%s still answers after %d wrong guesses: %.200q", path, attemptBurst, b)
		}
	}
	if _, enabled, _ := db.UserTOTP(adminID(t, db)); enabled {
		t.Fatal("throttled enrollment went through")
	}
}

func TestPasskeyRegistrationAndLogin(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(c *config.Config) { c.BaseURL = testOrigin })
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	begin, finish := ts.URL+"/admin/passkeys/register/begin", ts.URL+"/admin/passkeys/register/finish"

	for _, form := range []url.Values{nil, {"current": {"wrong"}}} {
		if _, status := beginCeremony(t, c, begin, form); status != http.StatusForbidden {
			t.Fatalf("begin with %v → %d, want 403", form, status)
		}
	}

	key := newAuthenticator(t)
	challenge, _ := beginCeremony(t, c, begin, url.Values{"current": {adminPass}})
	if other, _ := beginCeremony(t, c, begin, url.Values{"current": {adminPass}}); other == challenge {
		t.Fatal("two ceremonies share a challenge")
	}
	credential := key.attest(t, challenge)
	if status, msg := finishCeremony(t, c, finish, credential); status != http.StatusOK {
		t.Fatalf("register → %d %s", status, msg)
	}
	if status, msg := finishCeremony(t, c, finish, credential); status != http.StatusBadRequest || !strings.Contains(msg, "expired") {
		t.Fatalf("replayed registration → %d %s", status, msg)
	}

	loginBegin, loginFinish := ts.URL+"/admin/login/passkey/begin", ts.URL+"/admin/login/passkey/finish"
	jar, _ := cookiejar.New(nil)
	fresh := &http.Client{Jar: jar}
	challenge, _ = beginCeremony(t, fresh, loginBegin, nil)
	if _, status := beginCeremony(t, http.DefaultClient, loginBegin, nil); status != http.StatusOK {
		t.Fatalf("a stranger's begin → %d", status)
	}
	assertion := key.assert(t, challenge)
	if status, msg := finishCeremony(t, fresh, loginFinish, assertion); status != http.StatusOK {
		t.Fatalf("sign-in interrupted by a stranger's begin → %d %s", status, msg)
	}
	if resp, err := fresh.Get(ts.URL + "/admin/account"); err != nil || resp.Request.URL.Path != "/admin/account" {
		t.Fatal("the passkey did not sign in")
	}
	if status, _ := finishCeremony(t, http.DefaultClient, loginFinish, assertion); status != http.StatusBadRequest {
		t.Fatalf("replayed assertion → %d", status)
	}

	pks, err := db.ListUserPasskeys(adminID(t, db))
	if err != nil || len(pks) != 1 {
		t.Fatalf("passkeys: %v, %v", pks, err)
	}
	remove := ts.URL + "/admin/passkeys/" + strconv.FormatInt(pks[0].ID, 10) + "/delete"
	if _, b := postFlash(t, c, remove, nil); !strings.Contains(b, "incorrect") {
		t.Fatalf("delete without the password: %.200q", b)
	}
	if pks, _ = db.ListUserPasskeys(adminID(t, db)); len(pks) != 1 {
		t.Fatal("a session alone removed a passkey")
	}
}

func TestPasskeyCeremonyBelongsToItsUser(t *testing.T) {
	_, db, ts := newTestServerCfg(t, func(c *config.Config) { c.BaseURL = testOrigin })
	bootstrapAdmin(t, db)
	if _, err := db.CreateUser("mallory", "", passHash(t, "mallorypass"), "user"); err != nil {
		t.Fatal(err)
	}
	c, mallory := adminClient(t, ts), loginAs(t, ts, "mallory", "mallorypass")
	challenge, _ := beginCeremony(t, c, ts.URL+"/admin/passkeys/register/begin", url.Values{"current": {adminPass}})
	credential := newAuthenticator(t).attest(t, challenge)
	finish := ts.URL + "/admin/passkeys/register/finish"
	if status, _ := finishCeremony(t, mallory.Client, finish, credential); status != http.StatusBadRequest {
		t.Fatalf("someone else's challenge → %d", status)
	}
	if status, msg := finishCeremony(t, c, finish, credential); status != http.StatusOK {
		t.Fatalf("the owner's ceremony was consumed by someone else: %d %s", status, msg)
	}
}

func TestPasskeyLoginBeginIsThrottled(t *testing.T) {
	_, _, ts := newTestServerCfg(t, func(c *config.Config) { c.BaseURL = testOrigin })
	for range attemptBurst {
		beginCeremony(t, http.DefaultClient, ts.URL+"/admin/login/passkey/begin", nil)
	}
	if _, status := beginCeremony(t, http.DefaultClient, ts.URL+"/admin/login/passkey/begin", nil); status != http.StatusTooManyRequests {
		t.Fatalf("begin after the burst → %d, want 429", status)
	}
}

func TestSuperadminPasswordIsNotResettable(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	before, _ := db.GetUserByName("admin")
	_, b := postFlash(t, c, ts.URL+"/admin/users/"+itoa(before.ID)+"/reset", url.Values{"password": {"replacement1"}})
	if !strings.Contains(b, "own account page") {
		t.Errorf("reset: %.200q", b)
	}
	if after, _ := db.GetUserByName("admin"); after.PassHash != before.PassHash {
		t.Fatal("a session alone replaced the superadmin's password")
	}
	if _, b := postFlash(t, c, ts.URL+"/admin/settings", nil); strings.Contains(b, "/admin/users/"+itoa(before.ID)+"/reset") {
		t.Error("the page offers a reset the server refuses")
	}
}

func TestEveryTokenRespectsTheInstanceMaximum(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	if _, err := db.CreateCache("admin", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	const hour = int64(3600)
	if err := db.SetSetting(settingMaxTokenTTL, itoa(hour)); err != nil {
		t.Fatal(err)
	}
	c := adminClient(t, ts)
	boss, _, err := db.CreateToken(0, "boss", nil, []string{"admin"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	forever := url.Values{"pull": {"on"}, "permanent": {"on"}, "cache": {"admin/c"}}
	named := func(name string) url.Values {
		form := url.Values{"name": {name}}
		maps.Copy(form, forever)
		return form
	}
	postFlash(t, c, ts.URL+"/admin/tokens", named("form"))
	postFlash(t, c, ts.URL+"/admin/cache/admin/c/tokens", named("cache page"))
	for name, expires := range map[string]int64{"api never": 0, "api far": time.Now().Unix() + 1000*hour} {
		if resp, b := apiReq(t, ts, http.MethodPost, "/api/v1/tokens", boss,
			api.CreateTokenReq{Name: name, Perms: []string{"pull"}, Caches: []string{"admin/c"}, Expires: expires}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	toks, err := db.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	limit := time.Now().Unix() + hour
	for _, tok := range toks {
		if tok.Name == "boss" {
			continue
		}
		seen++
		if tok.Expires == neverExpires || tok.Expires > limit {
			t.Errorf("token %q expires at %d, past the instance maximum %d", tok.Name, tok.Expires, limit)
		}
	}
	if seen != 4 {
		t.Fatalf("%d tokens created, want 4", seen)
	}
}

func TestCacheNamesCannotCarrySeparators(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	boss, _, err := db.CreateToken(0, "boss", nil, []string{"admin"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"x\nsubstituters = evil", "a b", "a,b", "a:b", "a/b", "..", "-x", "é", strings.Repeat("a", 65)} {
		if resp, b := apiReq(t, ts, http.MethodPost, "/api/v1/caches", boss, api.CreateCacheReq{Account: "admin", Name: name}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("api %q → %d %s", name, resp.StatusCode, b)
		}
		if _, b := postFlash(t, c, ts.URL+"/admin/caches", url.Values{"name": {name}, "namespace": {"admin"}, "priority": {"40"}}); !strings.Contains(b, "up to 64") {
			t.Errorf("form %q: %.200q", name, b)
		}
	}
	caches, err := db.ListCaches()
	if err != nil || len(caches) != 0 {
		t.Fatalf("caches created: %+v, %v", caches, err)
	}
}

func TestFormBodiesAreBounded(t *testing.T) {
	_, _, ts := newTestServerCfg(t, func(c *config.Config) { c.BaseURL = testOrigin })
	challenge, _ := beginCeremony(t, http.DefaultClient, ts.URL+"/admin/login/passkey/begin", nil)
	oversized := `{"id":"` + strings.Repeat("A", maxFormBody) + challenge + `"}`
	if status, _ := finishCeremony(t, http.DefaultClient, ts.URL+"/admin/login/passkey/finish", oversized); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized assertion → %d", status)
	}
	for size, reaches := range map[int]bool{maxFormBody: true, maxFormBody + 1: false} {
		var consumed int64 = -1
		h := guardForms(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { consumed, _ = io.Copy(io.Discard, r.Body) }))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(strings.Repeat("a", size))))
		if (consumed == int64(size)) != reaches {
			t.Errorf("%d byte form: handler read %d bytes, want it to run: %t", size, consumed, reaches)
		}
	}
}

func TestMembershipDoesNotTrustEmailOrIDs(t *testing.T) {
	_, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	for _, name := range []string{"boss", "mallory", "victim"} {
		if _, err := db.CreateUser(name, name+"@corp.example", passHash(t, name+"-password"), "user"); err != nil {
			t.Fatal(err)
		}
	}
	victim, _ := db.GetUserByName("victim")
	boss := loginAs(t, ts, "boss", "boss-password")
	ns := mustAccount(t, db, "boss")
	members := ts.URL + "/admin/org/boss/members"
	for name, form := range map[string]url.Values{
		"unverified email": {"user": {"mallory@corp.example"}, "role": {"admin"}},
		"counted-up id":    {"user_id": {itoa(victim.ID)}, "role": {"user"}},
	} {
		if _, b := postFlash(t, boss.Client, members, form); strings.Contains(b, "mallory") || strings.Contains(b, "victim") {
			t.Errorf("%s names an account: %.300q", name, b)
		}
	}
	if list, err := db.ListMembers(ns.ID); err != nil || len(list) != 1 {
		t.Fatalf("members: %+v, %v", list, err)
	}
	postFlash(t, boss.Client, members, url.Values{"user": {"victim"}, "role": {"user"}})
	postFlash(t, boss.Client, members, url.Values{"user_id": {itoa(victim.ID)}, "role": {"admin"}})
	if role := db.MemberRole(ns.ID, victim.ID); role != "admin" {
		t.Fatalf("a member's own row cannot change their role: %q", role)
	}
}

func TestAnInvitationDoesNotMoveTheUser(t *testing.T) {
	s, db, _ := mtServer(t)
	for _, name := range []string{"mallory", "victim"} {
		if _, err := db.CreateUser(name, "", "h", "user"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.CreateCache("mallory", "bait", false, 40); err != nil {
		t.Fatal(err)
	}
	victim, _ := db.GetUserByName("victim")
	if err := db.SetMember(mustAccount(t, db, "mallory").ID, victim.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := s.defaultContext(victim); got != "victim" {
		t.Fatalf("victim starts in %q", got)
	}
}

func TestIPv6ClientsShareTheirNetworksBucket(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", true},
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"203.0.113.1", "203.0.113.2", false},
		{"::ffff:203.0.113.1", "203.0.113.1", true},
		{"fe80::1%eth0", "fe80::2%eth1", true},
		{"garbage", "garbage", true},
	} {
		if got := limiterKey(tc.a) == limiterKey(tc.b); got != tc.same {
			t.Errorf("%s and %s share a bucket: %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
}

func TestCeremoniesExpire(t *testing.T) {
	var c ceremonies
	now := time.Now()
	c.put(sessionFor("old"), anyUser, now)
	if _, ok := c.take("old", anyUser, now.Add(ceremonyTTL+time.Second)); ok {
		t.Error("an expired challenge is still answerable")
	}
	c.put(sessionFor("stale"), anyUser, now)
	c.put(sessionFor("new"), anyUser, now.Add(ceremonyTTL+time.Second))
	if len(c.pending) != 1 {
		t.Errorf("%d ceremonies held, want the expired one pruned", len(c.pending))
	}
}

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
	"github.com/stubbedev/xilo/internal/server/views"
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
	if _, _, err := db.CreateToken(0, "unrelated", []string{"admin/private"}, []string{store.PermPull}, 0); err != nil {
		t.Fatal(err)
	}
	return s, db, ts
}

func TestEveryRouteRefusesAnonymous(t *testing.T) {
	s, _, ts := gatedServer(t)
	public := map[route]bool{
		{"GET", "/"}: true, {"GET", api.RouteHealth}: true,
		{"GET", views.RouteAdmin}: true, {"GET", views.RouteSignIn}: true,
		{"GET", views.RouteRegister}: true, {"POST", views.RouteRegister}: true,
		{"POST", views.RouteLogin}: true, {"POST", views.RouteLoginCode}: true, {"POST", views.RouteLogout}: true,
		{"POST", views.RoutePasskeyLoginBegin}: true, {"POST", views.RoutePasskeyLoginFinish}: true,
	}
	for _, r := range everyRoute(t, s) {
		if public[r] {
			delete(public, r)
			continue
		}
		resp := send(t, noRedirects(nil), ts, r, nil)
		resp.Body.Close()
		sentToSignIn := resp.StatusCode == http.StatusSeeOther && resp.Header.Get(api.HeaderLocation) == views.RouteAdmin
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
		"origin":         {api.HeaderOrigin: {"https://evil.example"}},
		"opaque origin":  {api.HeaderOrigin: {"null"}},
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
	if resp, err := c.Get(ts.URL + views.RouteAccount); err != nil || resp.Request.URL.Path != views.RouteAccount {
		t.Fatal("a forged logout ended the session")
	}
}

func TestInstanceRoutesRefuseOrdinaryUsers(t *testing.T) {
	s, db, ts := gatedServer(t)
	if _, err := db.CreateUser("mallory", "", passHash(t, "mallorypass"), store.RoleUser); err != nil {
		t.Fatal(err)
	}
	c := loginAs(t, ts, "mallory", "mallorypass")
	own := map[string]bool{
		"/": true, api.RouteHealth: true, views.RouteRegister: true, views.RouteAdmin: true, views.RouteSignIn: true,
		views.RouteLogin: true, views.RouteLoginCode: true, views.RoutePasskeyLoginBegin: true, views.RoutePasskeyLoginFinish: true,
		views.RouteLogout: true, views.RouteSessionSwitch: true, views.RouteContext: true,
		views.RouteAccount: true, views.RouteAccountEmail: true, views.RouteAccountAppearance: true,
		views.RoutePassword: true, views.RoutePasswordCheck: true,
		views.RouteTOTPEnroll: true, views.RouteTOTPEnable: true, views.RouteTOTPDisable: true,
		views.RoutePasskeyRegisterBegin: true, views.RoutePasskeyRegisterFinish: true, api.Link(views.RoutePasskeyDelete, "1"): true,
		views.RouteOrgs: true, views.RouteNewOrg: true, views.RouteCaches: true, views.RouteTokens: true,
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

	for _, form := range []url.Values{nil, {views.FieldCurrent: {"wrong"}}} {
		if _, b := postFlash(t, c, ts.URL+views.RouteTOTPEnroll, form); strings.Contains(b, "data:image/png") || !strings.Contains(b, "incorrect") {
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
		"re-enroll":                   {views.RouteTOTPEnroll, nil},
		"re-enroll with the password": {views.RouteTOTPEnroll, url.Values{views.FieldCurrent: {adminPass}}},
		"enable with a wrong code":    {views.RouteTOTPEnable, url.Values{views.FieldCode: {wrongCode(secret)}}},
		"enable with a valid code":    {views.RouteTOTPEnable, url.Values{views.FieldCode: {totpCode(secret, time.Now())}}},
		"disable":                     {views.RouteTOTPDisable, nil},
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
	if _, b := postFlash(t, &http.Client{Jar: jar}, ts.URL+views.RouteLogin, url.Values{views.FieldUsername: {adminName}, views.FieldPassword: {adminPass}}); !strings.Contains(b, `name="pending"`) {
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
		_, b := postFlash(t, &http.Client{Jar: jar}, ts.URL+views.RouteLoginCode, url.Values{views.FieldPending: {pending}, views.FieldCode: {code}})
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
		postFlash(t, c, ts.URL+views.RoutePassword, url.Values{views.FieldCurrent: {"guess"}, views.FieldNew: {"newpassword1"}, views.FieldConfirm: {"newpassword1"}})
	}
	for path, form := range map[string]url.Values{
		views.RoutePassword:     {views.FieldCurrent: {adminPass}, views.FieldNew: {"newpassword1"}, views.FieldConfirm: {"newpassword1"}},
		views.RouteAccountEmail: {views.FieldCurrent: {adminPass}, views.FieldEmail: {"mallory@example.com"}},
		views.RouteTOTPEnroll:   {views.FieldCurrent: {adminPass}},
		views.RouteTOTPDisable:  {views.FieldCurrent: {adminPass}},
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
	begin, finish := ts.URL+views.RoutePasskeyRegisterBegin, ts.URL+views.RoutePasskeyRegisterFinish

	for _, form := range []url.Values{nil, {views.FieldCurrent: {"wrong"}}} {
		if _, status := beginCeremony(t, c, begin, form); status != http.StatusForbidden {
			t.Fatalf("begin with %v → %d, want 403", form, status)
		}
	}

	key := newAuthenticator(t)
	challenge, _ := beginCeremony(t, c, begin, url.Values{views.FieldCurrent: {adminPass}})
	if other, _ := beginCeremony(t, c, begin, url.Values{views.FieldCurrent: {adminPass}}); other == challenge {
		t.Fatal("two ceremonies share a challenge")
	}
	credential := key.attest(t, challenge)
	if status, msg := finishCeremony(t, c, finish, credential); status != http.StatusOK {
		t.Fatalf("register → %d %s", status, msg)
	}
	if status, msg := finishCeremony(t, c, finish, credential); status != http.StatusBadRequest || !strings.Contains(msg, "expired") {
		t.Fatalf("replayed registration → %d %s", status, msg)
	}

	loginBegin, loginFinish := ts.URL+views.RoutePasskeyLoginBegin, ts.URL+views.RoutePasskeyLoginFinish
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
	if resp, err := fresh.Get(ts.URL + views.RouteAccount); err != nil || resp.Request.URL.Path != views.RouteAccount {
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
	if _, err := db.CreateUser("mallory", "", passHash(t, "mallorypass"), store.RoleUser); err != nil {
		t.Fatal(err)
	}
	c, mallory := adminClient(t, ts), loginAs(t, ts, "mallory", "mallorypass")
	challenge, _ := beginCeremony(t, c, ts.URL+views.RoutePasskeyRegisterBegin, url.Values{views.FieldCurrent: {adminPass}})
	credential := newAuthenticator(t).attest(t, challenge)
	finish := ts.URL + views.RoutePasskeyRegisterFinish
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
		beginCeremony(t, http.DefaultClient, ts.URL+views.RoutePasskeyLoginBegin, nil)
	}
	if _, status := beginCeremony(t, http.DefaultClient, ts.URL+views.RoutePasskeyLoginBegin, nil); status != http.StatusTooManyRequests {
		t.Fatalf("begin after the burst → %d, want 429", status)
	}
}

func TestSuperadminPasswordIsNotResettable(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	before, _ := db.GetUserByName("admin")
	_, b := postFlash(t, c, ts.URL+"/admin/users/"+itoa(before.ID)+"/reset", url.Values{views.FieldPassword: {"replacement1"}})
	if !strings.Contains(b, "own account page") {
		t.Errorf("reset: %.200q", b)
	}
	if after, _ := db.GetUserByName("admin"); after.PassHash != before.PassHash {
		t.Fatal("a session alone replaced the superadmin's password")
	}
	if _, b := postFlash(t, c, ts.URL+views.RouteSettings, nil); strings.Contains(b, "/admin/users/"+itoa(before.ID)+"/reset") {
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
	if err := db.SetSetting(store.SettingMaxTokenTTL, itoa(hour)); err != nil {
		t.Fatal(err)
	}
	c := adminClient(t, ts)
	boss, _, err := db.CreateToken(0, "boss", nil, []string{store.PermAdmin}, 0)
	if err != nil {
		t.Fatal(err)
	}
	forever := url.Values{"pull": {"on"}, views.FieldPermanent: {"on"}, views.FieldCache: {"admin/c"}}
	named := func(name string) url.Values {
		form := url.Values{views.FieldName: {name}}
		maps.Copy(form, forever)
		return form
	}
	postFlash(t, c, ts.URL+views.RouteTokens, named("form"))
	postFlash(t, c, ts.URL+api.Link(views.RouteCacheTokens, "admin", "c"), named("cache page"))
	for name, expires := range map[string]int64{"api never": 0, "api far": time.Now().Unix() + 1000*hour} {
		if resp, b := apiReq(t, ts, http.MethodPost, api.RouteTokens, boss,
			api.CreateTokenReq{Name: name, Perms: []string{store.PermPull}, Caches: []string{"admin/c"}, Expires: expires}); resp.StatusCode != http.StatusCreated {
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
	boss, _, err := db.CreateToken(0, "boss", nil, []string{store.PermAdmin}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"x\nsubstituters = evil", "a b", "a,b", "a:b", "a/b", "..", "-x", "é", strings.Repeat("a", 65)} {
		if resp, b := apiReq(t, ts, http.MethodPost, api.RouteCaches, boss, api.CreateCacheReq{Account: "admin", Name: name}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("api %q → %d %s", name, resp.StatusCode, b)
		}
		if _, b := postFlash(t, c, ts.URL+views.RouteCaches, url.Values{views.FieldName: {name}, views.FieldNamespace: {adminName}, views.FieldPriority: {"40"}}); !strings.Contains(b, "up to 64") {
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
	challenge, _ := beginCeremony(t, http.DefaultClient, ts.URL+views.RoutePasskeyLoginBegin, nil)
	oversized := `{"id":"` + strings.Repeat("A", maxFormBody) + challenge + `"}`
	if status, _ := finishCeremony(t, http.DefaultClient, ts.URL+views.RoutePasskeyLoginFinish, oversized); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized assertion → %d", status)
	}
	for size, reaches := range map[int]bool{maxFormBody: true, maxFormBody + 1: false} {
		var consumed int64 = -1
		h := guardForms(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { consumed, _ = io.Copy(io.Discard, r.Body) }))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, views.RouteLogin, strings.NewReader(strings.Repeat("a", size))))
		if (consumed == int64(size)) != reaches {
			t.Errorf("%d byte form: handler read %d bytes, want it to run: %t", size, consumed, reaches)
		}
	}
}

func TestMembershipDoesNotTrustEmailOrIDs(t *testing.T) {
	_, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	for _, name := range []string{"boss", "mallory", "victim"} {
		if _, err := db.CreateUser(name, name+"@corp.example", passHash(t, name+"-password"), store.RoleUser); err != nil {
			t.Fatal(err)
		}
	}
	victim, _ := db.GetUserByName("victim")
	boss := loginAs(t, ts, "boss", "boss-password")
	ns := mustAccount(t, db, "boss")
	members := ts.URL + api.Link(views.RouteOrgMembers, "boss")
	for name, form := range map[string]url.Values{
		"unverified email": {views.FieldUser: {"mallory@corp.example"}, views.FieldRole: {store.RoleAdmin}},
		"counted-up id":    {views.FieldUserID: {itoa(victim.ID)}, views.FieldRole: {store.RoleUser}},
	} {
		if _, b := postFlash(t, boss.Client, members, form); strings.Contains(b, "mallory") || strings.Contains(b, "victim") {
			t.Errorf("%s names an account: %.300q", name, b)
		}
	}
	if list, err := db.ListMembers(ns.ID); err != nil || len(list) != 1 {
		t.Fatalf("members: %+v, %v", list, err)
	}
	postFlash(t, boss.Client, members, url.Values{views.FieldUser: {"victim"}, views.FieldRole: {store.RoleUser}})
	postFlash(t, boss.Client, members, url.Values{views.FieldUserID: {itoa(victim.ID)}, views.FieldRole: {store.RoleAdmin}})
	if role := db.MemberRole(ns.ID, victim.ID); role != store.RoleAdmin {
		t.Fatalf("a member's own row cannot change their role: %q", role)
	}
}

func TestAnInvitationDoesNotMoveTheUser(t *testing.T) {
	s, db, _ := mtServer(t)
	for _, name := range []string{"mallory", "victim"} {
		if _, err := db.CreateUser(name, "", "h", store.RoleUser); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.CreateCache("mallory", "bait", false, 40); err != nil {
		t.Fatal(err)
	}
	victim, _ := db.GetUserByName("victim")
	if err := db.SetMember(mustAccount(t, db, "mallory").ID, victim.ID, store.RoleAdmin); err != nil {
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

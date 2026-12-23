package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/store"
)

// mtServer is newTestServerCfg with multi-tenant mode on.
func mtServer(t *testing.T) (*Server, *store.DB, *httptest.Server) {
	t.Helper()
	return newTestServerCfg(t, func(c *config.Config) { c.SelfService = true })
}

// postFlash POSTs a form and returns the landing path + body after the PRG
// redirect (303 + one-shot flash cookie, popped by the GET renderer).
func postFlash(t *testing.T, c *http.Client, u string, form url.Values) (path, b string) {
	t.Helper()
	resp, err := c.PostForm(u, form)
	if err != nil {
		t.Fatal(err)
	}
	return resp.Request.URL.Path, body(t, resp)
}

func TestAdminUserLifecycle(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	// missing username → PRG back to settings with the error flash
	path, b := postFlash(t, c, ts.URL+views.RouteUsers, url.Values{views.FieldPassword: {"longenough1"}})
	if path != views.RouteSettings || !contains(b, "Username is required") {
		t.Errorf("no username → %s %.120q", path, b)
	}
	// short password
	_, b = postFlash(t, c, ts.URL+views.RouteUsers, url.Values{views.FieldUsername: {"walter"}, views.FieldPassword: {"short"}})
	if !contains(b, "at least 8") {
		t.Errorf("short password: %.120q", b)
	}
	// happy path
	path, b = postFlash(t, c, ts.URL+views.RouteUsers, url.Values{views.FieldUsername: {"walter"}, views.FieldPassword: {"walterpass1"}})
	if path != views.RouteSettings || !contains(b, "created") {
		t.Errorf("create user → %s %.120q", path, b)
	}
	walter, err := db.GetUserByName("walter")
	if err != nil || walter.Role != store.RoleUser {
		t.Fatalf("walter: %+v %v", walter, err)
	}
	// duplicate name
	_, b = postFlash(t, c, ts.URL+views.RouteUsers, url.Values{views.FieldUsername: {"walter"}, views.FieldPassword: {"walterpass1"}})
	if !contains(b, "That name is taken") {
		t.Errorf("duplicate user: %.120q", b)
	}

	// reset: short password refused, good one takes effect
	_, b = postFlash(t, c, ts.URL+"/admin/users/"+itoa(walter.ID)+"/reset", url.Values{views.FieldPassword: {"tiny"}})
	if !contains(b, "at least 8") {
		t.Errorf("short reset: %.120q", b)
	}
	path, b = postFlash(t, c, ts.URL+"/admin/users/"+itoa(walter.ID)+"/reset", url.Values{views.FieldPassword: {"resetpass99"}})
	if path != views.RouteSettings || !contains(b, "Password reset") {
		t.Errorf("reset → %s %.120q", path, b)
	}
	loginAs(t, ts, "walter", "resetpass99") // fails the test if the login bounces
	// unknown id → 404
	resp, _ := c.PostForm(ts.URL+api.Link(views.RouteUserReset, "99999"), url.Values{views.FieldPassword: {"resetpass99"}})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("reset missing user → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// delete guards: self, owners, org owners
	_, b = postFlash(t, c, ts.URL+"/admin/users/"+itoa(adminID(t, db))+"/delete", nil)
	if !contains(b, "cannot delete your own account") {
		t.Errorf("self delete: %.120q", b)
	}
	boss2, _ := db.CreateUser("boss2", "", passHash(t, "bosspass123"), store.RoleSuperadmin)
	_, b = postFlash(t, c, ts.URL+"/admin/users/"+itoa(boss2.ID)+"/delete", nil)
	if !contains(b, "superadmin cannot be deleted") {
		t.Errorf("superadmin delete: %.120q", b)
	}
	founder, _ := db.CreateUser("founder", "", passHash(t, "founderpass1"), store.RoleUser)
	forg, _ := db.EnsureAccount("f-org", store.KindOrg)
	db.MakeOwner(forg.ID, founder.ID)
	_, b = postFlash(t, c, ts.URL+"/admin/users/"+itoa(founder.ID)+"/delete", nil)
	if !contains(b, "own organizations") {
		t.Errorf("org-owner delete: %.120q", b)
	}
	// happy delete
	path, b = postFlash(t, c, ts.URL+"/admin/users/"+itoa(walter.ID)+"/delete", nil)
	if path != views.RouteSettings || !contains(b, "deleted") {
		t.Errorf("delete → %s %.120q", path, b)
	}
	if _, err := db.GetUserByName("walter"); err == nil {
		t.Error("walter still exists after delete")
	}
	resp, _ = c.PostForm(ts.URL+api.Link(views.RouteUserDelete, "99999"), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("delete missing user → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// non-owner is refused everywhere
	fo := loginAs(t, ts, "founder", "founderpass1")
	for _, p := range []string{
		views.RouteUsers, "/admin/users/" + itoa(boss2.ID) + "/reset",
		"/admin/users/" + itoa(boss2.ID) + "/delete", views.RouteOrgs, views.RouteGC,
	} {
		resp, _ := fo.PostForm(ts.URL+p, url.Values{views.FieldUsername: {"x"}, views.FieldPassword: {"longenough1"}, views.FieldName: {"x"}})
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("non-owner POST %s → %d want 403", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestAdminUserCreateRequiresEmailMT(t *testing.T) {
	_, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	_, b := postFlash(t, c, ts.URL+views.RouteUsers, url.Values{views.FieldUsername: {"noemail"}, views.FieldPassword: {"longenough1"}})
	if !contains(b, "requires a valid email address") {
		t.Errorf("MT create without email: %.120q", b)
	}
	_, b = postFlash(t, c, ts.URL+views.RouteUsers, url.Values{
		views.FieldUsername: {"mia"}, views.FieldEmail: {"mia@example.com"}, views.FieldPassword: {"longenough1"},
	})
	if !contains(b, "created") {
		t.Errorf("MT create with email: %.120q", b)
	}
	if u, err := db.GetUserByName("mia"); err != nil || u.Email != "mia@example.com" {
		t.Errorf("mia: %+v %v", u, err)
	}
}

func TestAdminOrgAndMembers(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)

	// invalid name
	_, b := postFlash(t, c, ts.URL+views.RouteOrgs, url.Values{views.FieldName: {"bad name"}})
	if !contains(b, "Invalid organization name") {
		t.Errorf("bad org name: %.120q", b)
	}
	// create → creator becomes owner
	path, b := postFlash(t, c, ts.URL+views.RouteOrgs, url.Values{views.FieldName: {"acme"}})
	if path != views.RouteOrgs || !contains(b, "ready") {
		t.Errorf("create org → %s %.120q", path, b)
	}
	acme := mustAccount(t, db, "acme")
	if acme.Kind != store.KindOrg || db.MemberRole(acme.ID, adminID(t, db)) != store.RoleOwner {
		t.Fatalf("acme: %+v role=%q", acme, db.MemberRole(acme.ID, adminID(t, db)))
	}
	// duplicate slug is idempotent (EnsureAccount) — no second account
	postFlash(t, c, ts.URL+views.RouteOrgs, url.Values{views.FieldName: {"acme"}})
	if a2 := mustAccount(t, db, "acme"); a2.ID != acme.ID {
		t.Errorf("duplicate create replaced the org: %d vs %d", a2.ID, acme.ID)
	}

	// members: add with role, edit role, unknown user, remove, owner guard
	carl, _ := db.CreateUser("carl", "", passHash(t, "carlpass123"), store.RoleUser)
	path, b = postFlash(t, c, ts.URL+api.Link(views.RouteOrgMembers, "acme"), url.Values{views.FieldUser: {carl.Name}, views.FieldRole: {store.RoleAdmin}})
	if path != api.Link(views.RouteOrg, "acme") || !contains(b, "is now a") || db.MemberRole(acme.ID, carl.ID) != store.RoleAdmin {
		t.Errorf("add member → %s role=%q %.120q", path, db.MemberRole(acme.ID, carl.ID), b)
	}
	postFlash(t, c, ts.URL+api.Link(views.RouteOrgMembers, "acme"), url.Values{views.FieldUserID: {itoa(carl.ID)}, views.FieldRole: {store.RoleUser}})
	if db.MemberRole(acme.ID, carl.ID) != store.RoleUser {
		t.Errorf("edit role: %q", db.MemberRole(acme.ID, carl.ID))
	}
	_, b = postFlash(t, c, ts.URL+api.Link(views.RouteOrgMembers, "acme"), url.Values{views.FieldUserID: {"99999"}, views.FieldRole: {store.RoleUser}})
	if !contains(b, "No such user") {
		t.Errorf("unknown member: %.120q", b)
	}
	_, b = postFlash(t, c, ts.URL+"/admin/org/acme/members/"+itoa(adminID(t, db))+"/remove", nil)
	if !contains(b, "owner cannot be removed") || db.MemberRole(acme.ID, adminID(t, db)) != store.RoleOwner {
		t.Errorf("remove owner: %.120q", b)
	}
	path, b = postFlash(t, c, ts.URL+"/admin/org/acme/members/"+itoa(carl.ID)+"/remove", nil)
	if path != api.Link(views.RouteOrg, "acme") || !contains(b, "Member removed") || db.MemberRole(acme.ID, carl.ID) != "" {
		t.Errorf("remove member → %s %.120q", path, b)
	}

	// org admins may manage but not delete
	dana, _ := db.CreateUser("dana", "", passHash(t, "danapass123"), store.RoleUser)
	db.SetMember(acme.ID, dana.ID, store.RoleAdmin)
	da := loginAs(t, ts, "dana", "danapass123")
	path, b = postFlash(t, da.Client, ts.URL+api.Link(views.RouteOrgDelete, "acme"), nil)
	if path != api.Link(views.RouteOrg, "acme") || !contains(b, "Only the owner") {
		t.Errorf("admin delete org → %s %.120q", path, b)
	}
	// instance admin deletes → organizations flash, org gone
	path, b = postFlash(t, c, ts.URL+api.Link(views.RouteOrgDelete, "acme"), nil)
	if path != views.RouteOrgs || !contains(b, "deleted") {
		t.Errorf("owner delete org → %s %.120q", path, b)
	}
	if _, err := db.GetAccount("acme"); err == nil {
		t.Error("acme survived delete")
	}

	// a non-instance org owner deletes their own org and lands on the list
	zed, _ := db.CreateUser("zed", "", passHash(t, "zedpass1234"), store.RoleUser)
	zorg, _ := db.EnsureAccount("zorg", store.KindOrg)
	db.MakeOwner(zorg.ID, zed.ID)
	ze := loginAs(t, ts, "zed", "zedpass1234")
	path, b = postFlash(t, ze.Client, ts.URL+api.Link(views.RouteOrgDelete, "zorg"), nil)
	if path != views.RouteOrgs || !contains(b, "deleted") {
		t.Errorf("org owner delete → %s %.120q", path, b)
	}
	if _, err := db.GetAccount("zorg"); err == nil {
		t.Error("zorg survived delete")
	}
}

func TestRefererPath(t *testing.T) {
	cases := []struct{ ref, want string }{
		{"", views.RouteAdmin},
		{"http://other.example/admin/settings", views.RouteAdmin}, // cross-host
		{"http://example/somewhere", views.RouteAdmin},            // same host, not /admin
		{"http://example/admin/settings", views.RouteSettings},
		{"http://example/admin/org/acme", api.Link(views.RouteOrg, "acme")},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodPost, "http://example/admin/context", nil)
		if tc.ref != "" {
			r.Header.Set(api.HeaderReferer, tc.ref)
		}
		if got := refererPath(r); got != tc.want {
			t.Errorf("refererPath(%q) = %q want %q", tc.ref, got, tc.want)
		}
	}
}

func TestContextSwitcher(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	acme, _ := db.EnsureAccount("acme", store.KindOrg)
	db.CreateUser("uma", "", passHash(t, "umapass1234"), store.RoleUser)

	// anonymous → bounced to login
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ := nr.PostForm(ts.URL+views.RouteContext, url.Values{views.FieldContext: {"acme"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("anon context → %d want 303", resp.StatusCode)
	}
	resp.Body.Close()

	ctxCookieOf := func(resp *http.Response) (string, bool) {
		for _, ck := range resp.Cookies() {
			if ck.Name == ctxCookie {
				return ck.Value, true
			}
		}
		return "", false
	}
	post := func(c *http.Client, val, referer string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+views.RouteContext, strings.NewReader(url.Values{views.FieldContext: {val}}.Encode()))
		req.Header.Set(api.HeaderContentType, api.MediaForm)
		if referer != "" {
			req.Header.Set(api.HeaderReferer, referer)
		}
		stop := &http.Client{Jar: c.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := stop.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	// Administering the instance is not the same as being in an account: an
	// instance admin who is not a member cannot take one as their context.
	ac := adminClient(t, ts)
	resp = post(ac, "acme", ts.URL+views.RouteSettings)
	if v, ok := ctxCookieOf(resp); !ok || v != "" {
		t.Errorf("non-member admin ctx cookie = %q ok=%v (want cleared)", v, ok)
	}
	// As a member they can; the redirect returns to the referring page.
	db.SetMember(acme.ID, adminID(t, db), store.RoleAdmin)
	resp = post(ac, "acme", ts.URL+views.RouteSettings)
	if v, ok := ctxCookieOf(resp); !ok || v != "acme" {
		t.Errorf("admin ctx cookie = %q ok=%v", v, ok)
	}
	if loc := resp.Header.Get(api.HeaderLocation); resp.StatusCode != http.StatusSeeOther || loc != views.RouteSettings {
		t.Errorf("context redirect → %d %q", resp.StatusCode, loc)
	}
	// dashboard renders with the active context (activeContext resolves it)
	resp2, _ := ac.Get(ts.URL + views.RouteAdmin)
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("dashboard with context → %d", resp2.StatusCode)
	}
	resp2.Body.Close()

	// non-member picking an org they don't belong to → cleared
	um := loginAs(t, ts, "uma", "umapass1234")
	resp = post(um.Client, "acme", "")
	if v, ok := ctxCookieOf(resp); !ok || v != "" {
		t.Errorf("non-member ctx cookie = %q ok=%v (want cleared)", v, ok)
	}
	// member picking their org → kept
	uma, _ := db.GetUserByName("uma")
	db.SetMember(acme.ID, uma.ID, store.RoleUser)
	resp = post(um.Client, "acme", "")
	if v, _ := ctxCookieOf(resp); v != "acme" {
		t.Errorf("member ctx cookie = %q want acme", v)
	}
	// unknown account → cleared
	resp = post(ac, "ghost", "")
	if v, _ := ctxCookieOf(resp); v != "" {
		t.Errorf("ghost ctx cookie = %q want cleared", v)
	}
}

func TestAccountEmail(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	db.CreateUser("eve", "eve@example.com", passHash(t, "evepass1234"), store.RoleUser)
	c := adminClient(t, ts)

	for _, current := range []string{"", "wrong"} {
		_, b := postFlash(t, c, ts.URL+views.RouteAccountEmail, url.Values{views.FieldCurrent: {current}, views.FieldEmail: {"mallory@example.com"}})
		if u, _ := db.GetUserByName(adminName); u.Email != "" || !contains(b, "incorrect") {
			t.Errorf("password %q: email = %q, %.120q", current, u.Email, b)
		}
	}
	path, b := postFlash(t, c, ts.URL+views.RouteAccountEmail, url.Values{views.FieldCurrent: {adminPass}, views.FieldEmail: {"admin@example.com"}})
	if path != views.RouteAccount || !contains(b, "Email saved") {
		t.Errorf("set email → %s %.120q", path, b)
	}
	u, _ := db.GetUserByName("admin")
	if u.Email != "admin@example.com" {
		t.Errorf("email = %q", u.Email)
	}
	// duplicate email (unique index) surfaces as a flash, not a 500
	_, b = postFlash(t, c, ts.URL+views.RouteAccountEmail, url.Values{views.FieldCurrent: {adminPass}, views.FieldEmail: {"eve@example.com"}})
	if !contains(b, "Could not save your email address") {
		t.Errorf("dup email: %.120q", b)
	}
	// clearing is allowed in single-tenant mode
	// Palette: a known id sticks and reaches the <html> tag; junk falls back
	// to the default instead of erroring.
	_, b = postFlash(t, c, ts.URL+views.RouteAccountAppearance, url.Values{views.FieldTheme: {"nord"}})
	if !contains(b, "Appearance saved") || !contains(b, `data-palette="nord"`) {
		t.Errorf("theme not applied:\n%s", b[:min(len(b), 400)])
	}
	_, b = postFlash(t, c, ts.URL+views.RouteAccountAppearance, url.Values{views.FieldTheme: {"hotdog-stand"}})
	if contains(b, "data-palette=") {
		t.Error("unknown palette was stored")
	}
	_, b = postFlash(t, c, ts.URL+views.RouteAccountEmail, url.Values{views.FieldCurrent: {adminPass}, views.FieldEmail: {""}})
	if !contains(b, "Email cleared") {
		t.Errorf("clear email: %.120q", b)
	}
	if u, _ = db.GetUserByName("admin"); u.Email != "" {
		t.Errorf("email not cleared: %q", u.Email)
	}
}

func TestAccountEmailRequiredMT(t *testing.T) {
	_, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	for _, bad := range []string{"", "not-an-email"} {
		_, b := postFlash(t, c, ts.URL+views.RouteAccountEmail, url.Values{views.FieldCurrent: {adminPass}, views.FieldEmail: {bad}})
		if !contains(b, "requires a valid email address") {
			t.Errorf("MT email %q: %.120q", bad, b)
		}
	}
}

func TestInstanceSettingsToggle(t *testing.T) {
	_, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	db.CreateUser("norm", "", passHash(t, "normpass1234"), store.RoleUser)

	// non-owner refused
	no := loginAs(t, ts, "norm", "normpass1234")
	resp, _ := no.PostForm(ts.URL+views.RouteSettingsInstance, url.Values{store.SettingRegistrations: {"on"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner instance settings → %d want 403", resp.StatusCode)
	}
	resp.Body.Close()

	c := adminClient(t, ts)
	path, b := postFlash(t, c, ts.URL+views.RouteSettingsInstance, url.Values{store.SettingRegistrations: {"on"}})
	if path != views.RouteSettings || !contains(b, "Instance settings saved") {
		t.Fatalf("instance settings → %s %.120q", path, b)
	}
	if !db.SettingBool(store.SettingRegistrations, false) || db.SettingBool(store.SettingRequireApproval, true) {
		t.Errorf("settings: allow=%v require=%v", db.SettingBool(store.SettingRegistrations, false), db.SettingBool(store.SettingRequireApproval, true))
	}
	// unchecked boxes turn both off
	postFlash(t, c, ts.URL+views.RouteSettingsInstance, nil)
	if db.SettingBool(store.SettingRegistrations, false) {
		t.Error("allow_registrations still on")
	}
}

func TestTenancyRoutesAbsentSingleTenant(t *testing.T) {
	s, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	// registerTenancy is skipped in single-tenant mode, so no POST handler is
	// registered for these paths. The `GET /` catch-all still path-matches
	// every route, so the mux answers 405 (method not allowed), never 404 —
	// the point is only that no real handler runs.
	for _, p := range []string{views.RouteSettingsInstance, views.RoutePlans, api.Link(views.RoutePlanEdit, "1"), api.Link(views.RoutePlanDelete, "1"), views.RouteNewOrg} {
		resp, _ := c.PostForm(ts.URL+p, url.Values{views.FieldName: {"x"}})
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("single-tenant POST %s → %d want 405", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
	resp, _ := http.Get(ts.URL + views.RouteRegister)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("single-tenant /register → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// userCanCreateOrg: owner yes, plain user no (single-tenant), nil no
	admin, _ := db.GetUserByName("admin")
	norm, _ := db.CreateUser("norm", "", "h", store.RoleUser)
	if !s.userCanCreateOrg(admin) || s.userCanCreateOrg(norm) || s.userCanCreateOrg(nil) {
		t.Errorf("userCanCreateOrg single-tenant: owner=%v user=%v nil=%v",
			s.userCanCreateOrg(admin), s.userCanCreateOrg(norm), s.userCanCreateOrg(nil))
	}
}

func TestPlanCRUD(t *testing.T) {
	_, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	db.CreateUser("norm", "", passHash(t, "normpass1234"), store.RoleUser)
	no := loginAs(t, ts, "norm", "normpass1234")
	resp, _ := no.PostForm(ts.URL+views.RoutePlans, url.Values{views.FieldName: {"sneaky"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner create plan → %d want 403", resp.StatusCode)
	}
	resp.Body.Close()

	c := adminClient(t, ts)
	_, b := postFlash(t, c, ts.URL+views.RoutePlans, nil)
	if !contains(b, "Plan name is required") {
		t.Errorf("nameless plan: %.120q", b)
	}
	// full form: negative limits clamp to 0, storage/retention units parse
	path, b := postFlash(t, c, ts.URL+views.RoutePlans, url.Values{
		views.FieldName: {"pro"}, views.FieldMaxCaches: {"5"}, views.FieldMaxMembers: {"-3"},
		views.FieldPlanStorage + views.SuffixValue: {"2"}, views.FieldPlanStorage + views.SuffixUnit: {"MiB"},
		views.FieldPlanRetention + views.SuffixValue: {"1"}, views.FieldPlanRetention + views.SuffixUnit: {"d"},
		views.FieldOrgsAllowed: {"on"}, views.FieldPublic: {"on"},
	})
	if path != views.RouteSettings || !contains(b, "created") {
		t.Fatalf("create plan → %s %.120q", path, b)
	}
	plans, _ := db.ListPlans()
	if len(plans) != 1 {
		t.Fatalf("plans: %+v", plans)
	}
	p := plans[0]
	if p.Name != "pro" || p.MaxCaches != 5 || p.MaxMembers != 0 ||
		p.MaxStorage != 2<<20 || p.MaxRetention != 86400 || !p.OrgsAllowed || !p.Public {
		t.Fatalf("created plan: %+v", p)
	}

	// edit: blank name keeps the old, checkboxes off turn features off
	_, b = postFlash(t, c, ts.URL+"/admin/plans/"+itoa(p.ID)+"/edit", url.Values{
		views.FieldName: {""}, views.FieldMaxCaches: {"7"},
	})
	if !contains(b, "updated") {
		t.Errorf("edit plan: %.120q", b)
	}
	got, _ := db.GetPlan(p.ID)
	if got.Name != "pro" || got.MaxCaches != 7 || got.OrgsAllowed || got.Public {
		t.Fatalf("edited plan: %+v", got)
	}
	resp, _ = c.PostForm(ts.URL+api.Link(views.RoutePlanEdit, "99999"), url.Values{views.FieldName: {"x"}})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("edit missing plan → %d want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// delete refused while an account uses the plan
	norm := mustAccount(t, db, "norm")
	db.SetAccountPlan(norm.ID, p.ID)
	_, b = postFlash(t, c, ts.URL+"/admin/plans/"+itoa(p.ID)+"/delete", nil)
	if !contains(b, "in use") {
		t.Errorf("delete plan in use: %.120q", b)
	}
	if _, err := db.GetPlan(p.ID); err != nil {
		t.Error("plan in use was deleted")
	}
	db.SetAccountPlan(norm.ID, 0)
	_, b = postFlash(t, c, ts.URL+"/admin/plans/"+itoa(p.ID)+"/delete", nil)
	if !contains(b, "Plan deleted") {
		t.Errorf("delete plan: %.120q", b)
	}
	if _, err := db.GetPlan(p.ID); err == nil {
		t.Error("plan survived delete")
	}
}

func TestUserCreateOrg(t *testing.T) {
	s, db, ts := mtServer(t)
	bootstrapAdmin(t, db)
	noOrgs, _ := db.CreatePlan(&store.Plan{Name: "solo", OrgsAllowed: false})
	orgsOK, _ := db.CreatePlan(&store.Plan{Name: "team", OrgsAllowed: true})

	mkUser := func(name string, planID int64) *userClient {
		t.Helper()
		if _, err := db.CreateUser(name, "", passHash(t, name+"password"), store.RoleUser); err != nil {
			t.Fatal(err)
		}
		if planID != 0 {
			db.SetAccountPlan(mustAccount(t, db, name).ID, planID)
		}
		return loginAs(t, ts, name, name+"password")
	}

	// plan without orgs → 403
	pat := mkUser("pat", noOrgs.ID)
	resp, _ := pat.PostForm(ts.URL+views.RouteNewOrg, url.Values{views.FieldName: {"patorg"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("orgless plan create org → %d want 403", resp.StatusCode)
	}
	resp.Body.Close()

	// plan with orgs: bad and taken names flash back to the account page
	quinn := mkUser("quinn", orgsOK.ID)
	_, b := postFlash(t, quinn.Client, ts.URL+views.RouteNewOrg, url.Values{views.FieldName: {"Bad Name"}})
	if !contains(b, "Invalid organization name") {
		t.Errorf("bad org name: %.120q", b)
	}
	_, b = postFlash(t, quinn.Client, ts.URL+views.RouteNewOrg, url.Values{views.FieldName: {"quinn"}})
	if !contains(b, "taken") {
		t.Errorf("taken org name: %.120q", b)
	}
	// happy path: org inherits the plan, creator becomes owner
	path, b := postFlash(t, quinn.Client, ts.URL+views.RouteNewOrg, url.Values{views.FieldName: {"qorg"}})
	if path != views.RouteOrgs || !contains(b, "created") {
		t.Fatalf("create org → %s %.120q", path, b)
	}
	qorg := mustAccount(t, db, "qorg")
	quinnU, _ := db.GetUserByName("quinn")
	if qorg.Kind != store.KindOrg || qorg.PlanID != orgsOK.ID || db.MemberRole(qorg.ID, quinnU.ID) != store.RoleOwner {
		t.Fatalf("qorg: %+v role=%q", qorg, db.MemberRole(qorg.ID, quinnU.ID))
	}

	// no plan = unlimited → allowed, org keeps no plan
	ray := mkUser("ray", 0)
	postFlash(t, ray.Client, ts.URL+views.RouteNewOrg, url.Values{views.FieldName: {"rayorg"}})
	rorg := mustAccount(t, db, "rayorg")
	if rorg.PlanID != 0 {
		t.Errorf("planless org inherited plan %d", rorg.PlanID)
	}

	// instance owner always allowed, regardless of plans
	admin, _ := db.GetUserByName("admin")
	if !s.userCanCreateOrg(admin) {
		t.Error("owner should always create orgs")
	}
	ac := adminClient(t, ts)
	postFlash(t, ac, ts.URL+views.RouteNewOrg, url.Values{views.FieldName: {"adminorg"}})
	if a := mustAccount(t, db, "adminorg"); a.Kind != store.KindOrg {
		t.Errorf("adminorg: %+v", a)
	}
}

func TestAPINamespaces(t *testing.T) {
	_, db, ts := newTestServer(t, false)
	adminTok, _, err := db.CreateToken(0, "boss", nil, []string{store.PermAdmin}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureAccount("default", store.KindOrg); err != nil {
		t.Fatal(err)
	}
	pushTok, _, _ := db.CreateToken(0, "pleb", []string{"default/c"}, []string{store.PermPush}, 0)

	// non-admin tokens are refused on every verb
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, api.RouteNamespaces},
		{http.MethodPost, api.RouteNamespaces},
		{http.MethodDelete, api.Link(api.RouteAccount, "default")},
	} {
		resp, _ := apiReq(t, ts, tc.method, tc.path, pushTok, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("push token %s %s → %d want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// list includes the account created above
	resp, b := apiReq(t, ts, http.MethodGet, api.RouteNamespaces, adminTok, nil)
	var nss []api.AccountResp
	jsonUnmarshal(t, b, &nss)
	if resp.StatusCode != http.StatusOK || len(nss) == 0 || nss[0].Name != "default" {
		t.Fatalf("list namespaces: %d %s", resp.StatusCode, b)
	}

	// create: invalid names 400, valid 201, duplicate is idempotent
	for _, bad := range []string{"", "has space", "has/slash"} {
		resp, _ := apiReq(t, ts, http.MethodPost, api.RouteNamespaces, adminTok, api.CreateAccountReq{Name: bad})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("create namespace %q → %d want 400", bad, resp.StatusCode)
		}
	}
	resp, b = apiReq(t, ts, http.MethodPost, api.RouteNamespaces, adminTok, api.CreateAccountReq{Name: "team"})
	var ns api.AccountResp
	jsonUnmarshal(t, b, &ns)
	if resp.StatusCode != http.StatusCreated || ns.Name != "team" {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, b)
	}
	resp, _ = apiReq(t, ts, http.MethodPost, api.RouteNamespaces, adminTok, api.CreateAccountReq{Name: "team"})
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("duplicate namespace → %d want 201 (idempotent)", resp.StatusCode)
	}

	// tokens scoped to a namespace: unknown account 400, known 201
	resp, _ = apiReq(t, ts, http.MethodPost, api.RouteTokens, adminTok,
		api.CreateTokenReq{Name: "t", Account: "ghost", Perms: []string{store.PermPull}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("token for unknown namespace → %d want 400", resp.StatusCode)
	}
	// A pull token must name exactly one cache (bare name within its account).
	resp, _ = apiReq(t, ts, http.MethodPost, api.RouteTokens, adminTok,
		api.CreateTokenReq{Name: "t", Account: "team", Caches: []string{"team-cache"}, Perms: []string{store.PermPull}})
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("token for namespace → %d want 201", resp.StatusCode)
	}
	// ...and one without a cache scope is rejected.
	resp, _ = apiReq(t, ts, http.MethodPost, api.RouteTokens, adminTok,
		api.CreateTokenReq{Name: "t2", Account: "team", Perms: []string{store.PermPull}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("pull token without cache scope → %d want 400", resp.StatusCode)
	}
	resp, _ = apiReq(t, ts, http.MethodPost, api.Link(api.RouteTokenRevoke, "abc"), adminTok, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("revoke non-numeric id → %d want 400", resp.StatusCode)
	}

	// delete: org 204, personal 409, missing 404
	resp, _ = apiReq(t, ts, http.MethodDelete, api.Link(api.RouteAccount, "team"), adminTok, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete namespace → %d want 204", resp.StatusCode)
	}
	if _, err := db.GetAccount("team"); err == nil {
		t.Error("team survived delete")
	}
	if _, err := db.CreateUser("pers", "", "h", store.RoleUser); err != nil {
		t.Fatal(err)
	}
	resp, _ = apiReq(t, ts, http.MethodDelete, api.Link(api.RouteAccount, "pers"), adminTok, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("delete personal account → %d want 409", resp.StatusCode)
	}
	resp, _ = apiReq(t, ts, http.MethodDelete, api.Link(api.RouteAccount, "ghost"), adminTok, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("delete missing namespace → %d want 404", resp.StatusCode)
	}
}

func jsonUnmarshal(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("unmarshal %q: %v", b, err)
	}
}

func TestRunListenErrorAndGracefulShutdown(t *testing.T) {
	// Run() surfaces a listen failure (port already taken).
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s, _, _ := newTestServerCfg(t, func(cfg *config.Config) { cfg.Listen = busy.Addr().String() })
	if err := s.Run(); err == nil {
		t.Fatal("Run on an occupied port should fail")
	}

	// Graceful shutdown: serve on a free port, hit /healthz, cancel the context.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	probe.Close() // ponytail: freed-port race is fine in a test
	s2, _, _ := newTestServerCfg(t, func(cfg *config.Config) { cfg.Listen = addr })
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- s2.RunContext(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + api.RouteHealth)
		if err == nil && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			break
		}
		if err == nil {
			resp.Body.Close()
		}
		if time.Now().After(deadline) {
			t.Fatal("server never became healthy")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("graceful shutdown returned %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("RunContext never returned after cancel")
	}
}

package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/store"
)

// TestAuditMiddleware checks which requests get recorded as activities: only
// successful mutating admin/API calls — not reads, auth handshakes, cache
// traffic, or failed attempts.
func TestAuditMiddleware(t *testing.T) {
	s, db, _ := newTestServerCfg(t, nil)

	ok := s.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	forbidden := s.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	hit := func(h http.Handler, method, path string) {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))
	}

	secret, _, err := db.CreateToken(0, "robot", nil, []string{store.PermAdmin}, 0)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, api.RouteCaches, nil)
	req.Header.Set(api.HeaderAuthorization, api.BearerPrefix+secret)
	ok.ServeHTTP(httptest.NewRecorder(), req) // recorded, actor = token name

	bootstrapAdmin(t, db)
	session, err := s.sess.create(adminID(t, db))
	if err != nil {
		t.Fatal(err)
	}
	signedIn := httptest.NewRequest(http.MethodPost, views.RouteCaches, nil)
	signedIn.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
	signedIn.Header.Set("User-Agent", strings.Repeat("a", 4*maxAuditText))
	ok.ServeHTTP(httptest.NewRecorder(), signedIn) // recorded, actor = user

	hit(ok, http.MethodPost, views.RouteCaches)                         // skip: nobody signed in
	hit(ok, http.MethodPost, views.RouteLogout)                         // skip: nobody signed in
	hit(ok, http.MethodDelete, api.Link(api.RouteCache, "acme", "web")) // recorded
	hit(ok, http.MethodGet, views.RouteCaches)                          // skip: read
	hit(ok, http.MethodPost, views.RoutePasswordCheck)                  // skip: /check handshake
	hit(ok, http.MethodPost, views.RoutePasskeyLoginBegin)              // skip: /begin handshake
	hit(ok, http.MethodPut, api.Link(api.RoutePath, "default", "web"))  // skip: cache traffic
	hit(forbidden, http.MethodPost, views.RouteOrgs)                    // skip: failed (403)

	es, _, err := db.SearchAudit("", "", "", 20, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 3 {
		t.Fatalf("want 3 recorded actions, got %d: %+v", len(es), es)
	}
	if tok := es[2]; tok.Actor != "robot" || tok.UserID != 0 {
		t.Fatalf("token call should be attributed to the token: %+v", tok)
	}
	if es[0].Method != http.MethodDelete || es[0].Path != api.Link(api.RouteCache, "acme", "web") {
		t.Fatalf("newest entry wrong: %+v", es[0])
	}
	if es[1].Method != http.MethodPost || es[1].Path != views.RouteCaches || es[1].Status != 200 ||
		es[1].Actor != "admin" || len(es[1].UserAgent) != maxAuditText {
		t.Fatalf("oldest entry wrong: %+v", es[1])
	}
}

// TestAuditPageFilters: the activities page accepts method/status chips
// composed with search, sort and paging, and ignores values it never offers.
func TestAuditPageFilters(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	bootstrapAdmin(t, db)
	c := adminClient(t, ts)
	if err := db.Audit(store.AuditEntry{Actor: "admin", Method: "POST", Path: views.RouteCaches, Status: 303, DurationMs: 3}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"", "?method=POST&status=3xx&q=cach&sort=status&dir=asc", "?method=BREW&status=9xx", "?method=DELETE&page[number]=7"} {
		resp, err := c.Get(ts.URL + views.RouteAudit + q)
		if err != nil {
			t.Fatal(err)
		}
		if b := body(t, resp); resp.StatusCode != http.StatusOK || !contains(b, "Actions") {
			t.Errorf("GET /admin/audit%s → %d", q, resp.StatusCode)
		}
	}
	resp, _ := c.Get(ts.URL + views.RouteAudit + "?method=POST")
	if b := body(t, resp); !contains(b, views.RouteCaches) {
		t.Error("POST filter dropped the matching entry")
	}
	resp, _ = c.Get(ts.URL + views.RouteAudit + "?method=DELETE")
	if b := body(t, resp); contains(b, ">/admin/caches<") {
		t.Error("DELETE filter kept a POST entry")
	}
}

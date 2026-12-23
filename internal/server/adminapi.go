package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/store"
)

// registerAdminAPI wires the JSON management API (/api/v1/…). Every endpoint
// requires a token carrying the "admin" perm — the remote twin of the local
// `xilo cache`/`xilo token` commands and the dashboard.
func (s *Server) registerAdminAPI(mux router) {
	mux.HandleFunc(onGet+api.RouteCaches, s.apiAdmin(s.apiListCaches))
	mux.HandleFunc(onPost+api.RouteCaches, s.apiLive(store.PermCreate, s.apiCreateCache))
	mux.HandleFunc(onGet+api.RouteCache, s.apiNS(store.PermConfigure, s.apiGetCache))
	mux.HandleFunc(onPatch+api.RouteCache, s.apiNS(store.PermConfigure, s.apiConfigureCache))
	mux.HandleFunc(onPost+api.RouteCacheRotate, s.apiNS(store.PermConfigure, s.apiRotateKey))
	mux.HandleFunc(onDelete+api.RouteCache, s.apiNS(store.PermDestroy, s.apiDeleteCache))
	mux.HandleFunc(onGet+api.RouteAccounts, s.apiAdmin(s.apiListAccounts))
	mux.HandleFunc(onPost+api.RouteAccounts, s.apiAdmin(s.apiCreateAccount))
	mux.HandleFunc(onDelete+api.RouteAccount, s.apiAdmin(s.apiDeleteAccount))
	// "namespace" was this layer's old name; the routes stay so existing
	// clients and the k6 conformance suite keep working.
	mux.HandleFunc(onGet+api.RouteNamespaces, s.apiAdmin(s.apiListAccounts))
	mux.HandleFunc(onPost+api.RouteNamespaces, s.apiAdmin(s.apiCreateAccount))
	mux.HandleFunc(onGet+api.RouteWhoami, s.apiWhoami)
	mux.HandleFunc(onGet+api.RouteTokens, s.apiAdmin(s.apiListTokens))
	mux.HandleFunc(onPost+api.RouteTokens, s.apiAdmin(s.apiCreateToken))
	mux.HandleFunc(onPost+api.RouteTokenRevoke, s.apiAdmin(s.apiRevokeToken))
	mux.HandleFunc(onPost+api.RouteGC, s.apiAdmin(s.apiGC))
}

// maxManageBody bounds a management request, whose body is a few settings.
const maxManageBody = 64 << 10

// apiGate runs h for a caller that passes allowed, both before the body is read
// and after it has arrived.
func (s *Server) apiGate(allowed func(*http.Request) bool, needed string, h http.HandlerFunc) http.HandlerFunc {
	check := func(w http.ResponseWriter, r *http.Request) bool {
		if allowed(r) {
			return true
		}
		s.metrics.authFailures.Add(1)
		apiError(w, http.StatusUnauthorized, needed+" token required")
		return false
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !check(w, r) {
			return
		}
		if err := bufferBody(w, r, maxManageBody); err != nil {
			apiError(w, bodyErrorStatus(err), err.Error())
			return
		}
		if check(w, r) {
			h(w, r)
		}
	}
}

// apiAdmin gates a handler behind an instance-admin token.
func (s *Server) apiAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.apiGate(func(r *http.Request) bool {
		return s.db.AuthorizeAdmin(extractToken(r), time.Now().Unix())
	}, store.PermAdmin, h)
}

// apiNS gates a per-cache handler behind the given management perm scoped to
// the {account}/{name} path (admin tokens always pass).
func (s *Server) apiNS(perm string, h http.HandlerFunc) http.HandlerFunc {
	return s.apiGate(func(r *http.Request) bool {
		return s.db.AuthorizeNS(extractToken(r), r.PathValue(api.ParamAccount), r.PathValue(api.ParamName), perm, time.Now().Unix())
	}, perm, h)
}

// apiLive gates a handler that reads its scope from the body behind any live
// token; the handler checks the rest.
func (s *Server) apiLive(needed string, h http.HandlerFunc) http.HandlerFunc {
	return s.apiGate(func(r *http.Request) bool {
		_, ok := s.db.TokenBySecret(extractToken(r), time.Now().Unix())
		return ok
	}, needed, h)
}

// apiError writes a JSON error body so CLI clients can show a clean message.
func apiError(w http.ResponseWriter, code int, msg string) {
	jsonStatus(w, code, map[string]string{"error": msg})
}

// jsonStatus is jsonOut with an explicit status code (headers must precede it).
func jsonStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set(api.HeaderContentType, api.MediaJSON)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func apiCache(c *store.Cache) api.Cache {
	return api.Cache{
		Account: c.Account, Name: c.Name, Storage: c.Storage, Public: c.Public, Priority: c.Priority,
		Retention: c.Retention, MaxBytes: c.MaxBytes,
		PubKey: c.PubKey, Created: c.Created,
	}
}

func apiToken(t store.Token) api.Token {
	return api.Token{
		ID: t.ID, Account: t.Account, Name: t.Name, Caches: t.Caches, Perms: t.Perms,
		Revoked: t.Revoked, Expires: t.Expires, Created: t.Created,
	}
}

// apiCacheByName resolves {account}/{name}, writing a JSON 404 when unknown.
func (s *Server) apiCacheByName(w http.ResponseWriter, r *http.Request) (*store.Cache, bool) {
	c, err := s.db.GetCache(r.Context(), r.PathValue(api.ParamAccount), r.PathValue(api.ParamName))
	if errors.Is(err, store.ErrNotFound) {
		apiError(w, http.StatusNotFound, "no such cache")
		return nil, false
	}
	if err != nil {
		apiInternal(w, r, err)
		return nil, false
	}
	return c, true
}

func (s *Server) apiListCaches(w http.ResponseWriter, r *http.Request) {
	caches, err := s.db.ListCaches()
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	out := make([]api.Cache, 0, len(caches))
	for i := range caches {
		out = append(out, apiCache(&caches[i]))
	}
	jsonOut(w, out)
}

func (s *Server) apiCreateCache(w http.ResponseWriter, r *http.Request) {
	var req api.CreateCacheReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Account = strings.TrimSpace(req.Account)
	if req.Account == "" {
		// No account named: use the calling token's own. Defaulting to the
		// literal name "default" used to conjure an organization nobody asked
		// for, which then sat in the dashboard beside real accounts.
		t, ok := s.db.TokenBySecret(extractToken(r), time.Now().Unix())
		if !ok || t.Account == "" {
			apiError(w, http.StatusBadRequest, "no account given — send \"account\", or use a token scoped to one")
			return
		}
		req.Account = t.Account
	}
	if strings.Contains(req.Account, "/") {
		apiError(w, http.StatusBadRequest, "account names cannot contain '/'")
		return
	}
	// create tokens work within their scope; admin tokens anywhere.
	if !s.db.AuthorizeNS(extractToken(r), req.Account, req.Name, store.PermCreate, time.Now().Unix()) {
		s.metrics.authFailures.Add(1)
		apiError(w, http.StatusUnauthorized, "create token required")
		return
	}
	// Scoped create tokens are bound by the account's plan quota, same as the
	// admin-UI path; only instance-admin tokens create without limit.
	limits := store.NoLimits
	if !s.db.AuthorizeAdmin(extractToken(r), time.Now().Unix()) {
		limits = store.PlanLimits
		if _, err := s.db.GetAccount(req.Account); err != nil {
			apiError(w, http.StatusBadRequest, "unknown account")
			return
		}
	}
	if req.Priority == 0 {
		req.Priority = 40
	}
	stName, err := s.resolveStorage(req.Storage)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := s.db.AddCache(store.CacheSpec{
		Account: req.Account, Name: req.Name, Storage: stName, Public: req.Public, Priority: req.Priority, Limits: limits,
	})
	if err != nil {
		apiFail(w, r, http.StatusBadRequest, err)
		return
	}
	jsonStatus(w, http.StatusCreated, apiCache(c))
}

func (s *Server) apiListAccounts(w http.ResponseWriter, r *http.Request) {
	nss, err := s.db.ListAccounts()
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	out := make([]api.AccountResp, 0, len(nss))
	for _, ns := range nss {
		out = append(out, api.AccountResp{Name: ns.Slug, Kind: ns.Kind, Created: ns.Created})
	}
	jsonOut(w, out)
}

// apiWhoami describes the calling token to itself. Deliberately not behind
// apiAdmin: a token that cannot say what it is turns every 401 into guesswork,
// and it reveals nothing the holder of the secret does not already have.
func (s *Server) apiWhoami(w http.ResponseWriter, r *http.Request) {
	t, ok := s.db.TokenBySecret(extractToken(r), time.Now().Unix())
	if !ok {
		s.metrics.authFailures.Add(1)
		apiError(w, http.StatusUnauthorized, "no live token on this request")
		return
	}
	resp := api.WhoamiResp{
		Token: t.Name, Account: t.Account, Caches: t.Caches, Perms: t.Perms,
		Expires: t.Expires, Admin: slices.Contains(t.Perms, store.PermAdmin),
	}
	// Resolve the stored scope to the "account/cache" shape every other
	// surface uses; admin-only tokens ("*") carry no cache and stay empty.
	if len(t.Caches) == 1 && t.Caches[0] != "*" {
		resp.Cache = t.Caches[0]
		if t.Account != "" {
			resp.Cache = t.Account + "/" + t.Caches[0]
		}
	}
	jsonOut(w, resp)
}

func (s *Server) apiCreateAccount(w http.ResponseWriter, r *http.Request) {
	var req api.CreateAccountReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || strings.ContainsAny(req.Name, "/ ") {
		apiError(w, http.StatusBadRequest, "invalid account name")
		return
	}
	ns, err := s.db.EnsureAccount(req.Name, store.KindOrg)
	if errors.Is(err, store.ErrSlugReserved) {
		apiError(w, http.StatusConflict, "account name is reserved")
		return
	}
	if err != nil {
		apiFail(w, r, http.StatusBadRequest, err)
		return
	}
	jsonStatus(w, http.StatusCreated, api.AccountResp{Name: ns.Slug, Created: ns.Created})
}

func (s *Server) apiDeleteAccount(w http.ResponseWriter, r *http.Request) {
	ns, err := s.db.GetAccount(r.PathValue(api.ParamAccount))
	if errors.Is(err, store.ErrNotFound) {
		apiError(w, http.StatusNotFound, "no such account")
		return
	}
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	if err := s.db.DeleteOrg(ns.ID); err != nil {
		apiFail(w, r, http.StatusConflict, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiGetCache(w http.ResponseWriter, r *http.Request) {
	c, ok := s.apiCacheByName(w, r)
	if !ok {
		return
	}
	st, err := s.db.CacheStats(c.ID)
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	jsonOut(w, api.CacheDetail{
		Cache: apiCache(c),
		Paths: st.Paths, Chunks: st.Chunks,
		LogicalBytes: st.LogicalBytes, PhysicalBytes: st.PhysicalBytes,
	})
}

func (s *Server) apiConfigureCache(w http.ResponseWriter, r *http.Request) {
	c, ok := s.apiCacheByName(w, r)
	if !ok {
		return
	}
	var req api.ConfigureCacheReq
	if !decodeJSON(w, r, &req) {
		return
	}
	public, priority, retention, maxBytes := c.Public, c.Priority, c.Retention, c.MaxBytes
	if req.Public != nil {
		public = *req.Public
	}
	if req.Priority != nil {
		priority = *req.Priority
	}
	if req.Retention != nil {
		retention = *req.Retention
	}
	if req.MaxBytes != nil {
		maxBytes = *req.MaxBytes
	}
	if err := s.db.UpdateCache(c.ID, public, priority, retention, maxBytes); err != nil {
		apiFail(w, r, http.StatusBadRequest, err)
		return
	}
	c, err := s.db.GetCacheByID(r.Context(), c.ID)
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	jsonOut(w, apiCache(c))
}

func (s *Server) apiRotateKey(w http.ResponseWriter, r *http.Request) {
	c, ok := s.apiCacheByName(w, r)
	if !ok {
		return
	}
	nc, err := s.db.RotateKey(r.Context(), c.ID)
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	jsonOut(w, apiCache(nc))
}

func (s *Server) apiDeleteCache(w http.ResponseWriter, r *http.Request) {
	c, ok := s.apiCacheByName(w, r)
	if !ok {
		return
	}
	if err := s.db.DeleteCache(c.ID); err != nil {
		apiInternal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiListTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := s.db.ListTokens()
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	out := make([]api.Token, 0, len(toks))
	for _, t := range toks {
		out = append(out, apiToken(t))
	}
	jsonOut(w, out)
}

func (s *Server) apiCreateToken(w http.ResponseWriter, r *http.Request) {
	var req api.CreateTokenReq
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if len(req.Perms) == 0 {
		apiError(w, http.StatusBadRequest, "perms required")
		return
	}
	var nsID int64
	if req.Account != "" {
		ns, err := s.db.GetAccount(req.Account)
		if errors.Is(err, store.ErrNotFound) {
			apiError(w, http.StatusBadRequest, "no such account")
			return
		}
		if err != nil {
			apiInternal(w, r, err)
			return
		}
		nsID = ns.ID
	}
	secret, t, err := s.db.CreateToken(nsID, req.Name, req.Caches, req.Perms, s.capTokenExpiry(req.Expires))
	if err != nil {
		apiFail(w, r, http.StatusBadRequest, err)
		return
	}
	jsonStatus(w, http.StatusCreated, api.CreateTokenResp{Secret: secret, Token: apiToken(*t)})
}

func (s *Server) apiRevokeToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue(api.ParamID), 10, 64)
	if err != nil {
		apiError(w, http.StatusBadRequest, "id must be a number")
		return
	}
	if err := s.db.RevokeToken(id); err != nil {
		apiInternal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiGC(w http.ResponseWriter, r *http.Request) {
	var req api.GCReq
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	if req.EvictOlderThan < 0 || req.EvictOlderThan > store.MaxRetention {
		apiError(w, http.StatusBadRequest, "evict_older_than is out of range")
		return
	}
	res, err := s.runGC(r.Context(), time.Duration(req.EvictOlderThan)*time.Second)
	if err != nil {
		apiInternal(w, r, err)
		return
	}
	jsonOut(w, api.GCResp{Evicted: int64(res.Evicted), Deleted: res.Deleted, FreedBytes: res.Freed})
}

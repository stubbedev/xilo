package server

import (
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/store"
)

// extractToken pulls a secret from the request. Accepts:
//   - Authorization: Bearer <token>   (xilo push client)
//   - Authorization: Basic <user:tok> (Nix netrc pull → token is the password)
func extractToken(r *http.Request) string {
	h := r.Header.Get(api.HeaderAuthorization)
	if h == "" {
		return ""
	}
	if tok, ok := strings.CutPrefix(h, api.BearerPrefix); ok {
		return strings.TrimSpace(tok)
	}
	if enc, ok := strings.CutPrefix(h, "Basic "); ok {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc))
		if err != nil {
			return ""
		}
		if _, pass, ok := strings.Cut(string(raw), ":"); ok {
			return pass
		}
	}
	return ""
}

// liveToken is the request's token, if it still grants something at now.
// The row is remembered like the rest of the pull path; whether it is live, and
// what it allows, is decided on every request.
func (s *Server) liveToken(r *http.Request, now int64) (*store.Token, bool) {
	secret := extractToken(r)
	if secret == "" {
		return nil, false
	}
	hash := s.db.HashToken(secret)
	t, err := s.tokenRows.through(s.db, hash, unitWeight, func() (*store.Token, error) { return s.db.TokenByHash(hash) })
	return t, err == nil && t.Live(now)
}

// requirePush enforces a push-scoped token for the cache. With
// security.allow_open_bootstrap, push is open until the first token exists.
func (s *Server) requirePush(w http.ResponseWriter, r *http.Request, c *store.Cache) bool {
	if c.Status == store.StatusReadOnly || c.Status == store.StatusSuspended {
		http.Error(w, "cache is read-only", http.StatusForbidden)
		return false
	}
	if s.openMode() {
		return true
	}
	if t, ok := s.liveToken(r, timeNow()); ok && t.Allows(store.PermPush, c.Account, c.Name) {
		return true
	}
	s.metrics.authFailures.Add(1)
	unauthorized(w)
	return false
}

// requirePull allows public caches freely; private caches need a pull-scoped
// token.
func (s *Server) requirePull(w http.ResponseWriter, r *http.Request, c *store.Cache) bool {
	if c.Public {
		return true
	}
	if t, ok := s.liveToken(r, timeNow()); ok && t.Allows(store.PermPull, c.Account, c.Name) {
		return true
	}
	s.metrics.authFailures.Add(1)
	unauthorized(w)
	return false
}

// openMode is true only when open bootstrap is explicitly enabled AND no tokens
// exist yet. Default deployments require a token for every push.
func (s *Server) openMode() bool {
	if !s.cfg.Security.AllowOpenBootstrap {
		return false
	}
	has, err := s.db.HasTokens()
	return err == nil && !has
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set(api.HeaderWWWAuthenticate, `Basic realm="xilo"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

package server

import (
	"context"
	"errors"
	"log"
	"net/http"

	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/store"
)

// storeMsg is the store's user-facing refusals and the catalog key each one
// reads as. The sentinel carries English for the CLI, the API and the log; the
// page gets the translation.
var storeMsg = []struct {
	err error
	key string
}{
	{store.ErrOwnWorkspace, "flash.ownworkspace"},
	{store.ErrBadStatus, "flash.badstatus"},
	{store.ErrBadRole, "flash.badrole"},
	{store.ErrOwnerRole, "flash.ownerrole"},
	{store.ErrHasOwner, "flash.hasowner"},
	{store.ErrOwnerLocked, "flash.ownerlocked"},
	{store.ErrPlanInUse, "flash.planinuse"},
	{store.ErrNameTaken, "flash.nametaken"},
	{store.ErrBadCacheName, "flash.badname"},
	{store.ErrBadCacheSettings, "flash.badsettings"},
	{store.ErrBadSlug, "flash.badorgname"},
	{store.ErrBadTokenName, "flash.badtokenname"},
	{store.ErrBadTokenScope, "flash.badscope"},
	{store.ErrPasswordShort, "flash.pwshort"},
	{store.ErrPasswordLong, "flash.pwlong"},
	{store.ErrPasswordChanged, "flash.pwwrong"},
	{store.ErrTOTPEnabled, "flash.totpalready"},
	{store.ErrSlugReserved, "flash.slugreserved"},
	{store.ErrNotFound, "flash.nouser"},
}

// refusal is the sentence for a store error the user can act on, and false for
// an internal failure.
func refusal(ctx context.Context, err error) (string, bool) {
	if quota, ok := errors.AsType[*store.QuotaError](err); ok {
		return quotaMsg(ctx, quota.Usage), true
	}
	for _, m := range storeMsg {
		if errors.Is(err, m.err) {
			return views.T(ctx, m.key), true
		}
	}
	return "", false
}

func quotaMsg(ctx context.Context, u store.Usage) string {
	switch u.Resource {
	case store.ResourceCaches:
		return views.Tf(ctx, "quota.caches", u.Plan, u.Max)
	case store.ResourceMembers:
		return views.Tf(ctx, "quota.members", u.Plan, u.Max)
	case store.ResourceStorage:
	}
	return views.Tf(ctx, "quota.storage", humanBytes(u.Used), humanBytes(u.Max), u.Plan)
}

// flashStore lands a failed write back on path. A refusal the user can act on
// gets its own sentence; anything else is an internal failure, so it gets the
// generic one and the detail goes to the log.
func (s *Server) flashStore(w http.ResponseWriter, r *http.Request, path string, err error) {
	if msg, ok := refusal(r.Context(), err); ok {
		s.flashRedirect(w, r, path, msg)
		return
	}
	s.flashErr(w, r, path, views.T(r.Context(), "flash.savefailed"), err)
}

const internalErrorMsg = "internal error"

// apiFail ends a management request the store refused, with code for a refusal
// the caller can act on. Anything else is logged and named no further: driver
// text and file paths are for the operator.
func apiFail(w http.ResponseWriter, r *http.Request, code int, err error) {
	if quota, ok := errors.AsType[*store.QuotaError](err); ok {
		apiError(w, http.StatusForbidden, quotaMsg(r.Context(), quota.Usage))
		return
	}
	if _, ok := refusal(r.Context(), err); ok {
		apiError(w, code, err.Error())
		return
	}
	apiInternal(w, r, err)
}

func apiInternal(w http.ResponseWriter, r *http.Request, err error) {
	logFailure(r, err)
	apiError(w, http.StatusInternalServerError, internalErrorMsg)
}

// cacheInternal is apiInternal for the plain-text binary-cache protocol.
func cacheInternal(w http.ResponseWriter, r *http.Request, err error) {
	logFailure(r, err)
	http.Error(w, internalErrorMsg, http.StatusInternalServerError)
}

func logFailure(r *http.Request, err error) {
	log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
}

package server

import (
	"context"
	"errors"
	"log"
	"net/http"

	"github.com/stubbedev/xilo/internal/api"

	netmail "net/mail"
	"strconv"
	"strings"

	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/store"
	"golang.org/x/crypto/bcrypt"
)

// Self-service surface: self-registration with plan selection, instance
// policy toggles, plan CRUD, org creation, and pending-user approval. All of
// it exists only when self_service is on; without it the admin creates every
// user and organization. Accounts and caches work the same either way — this
// flag governs signup, not tenancy.

func (s *Server) registerTenancy(mux router) {
	mux.HandleFunc(onGet+views.RouteRegister, s.handleRegisterForm)
	mux.HandleFunc(onPost+views.RouteRegister, s.handleRegister)
	mux.HandleFunc(onPost+views.RouteSettingsInstance, s.handleInstanceSettings)
	mux.HandleFunc(onPost+views.RoutePlans, s.handleCreatePlan)
	mux.HandleFunc(onPost+views.RoutePlanEdit, s.handleEditPlan)
	mux.HandleFunc(onPost+views.RoutePlanDelete, s.handleDeletePlan)
	mux.HandleFunc(onPost+views.RouteUserApprove, s.handleApproveUser)
	mux.HandleFunc(onPost+views.RouteNewOrg, s.handleUserCreateOrg)
}

// registrationOpen reports whether self-registration is currently possible.
func (s *Server) registrationOpen() bool {
	return s.cfg.SelfService && s.db.SettingBool(store.SettingRegistrations, false)
}

// validEmail is a light structural check (net/mail) — good enough to reject
// typos and empties; real proof is a verification link (future work).
func validEmail(email string) bool {
	if email == "" {
		return false
	}
	addr, err := netmail.ParseAddress(email)
	return err == nil && addr.Address == email && strings.Contains(email, "@")
}

// requireApproval reports whether new registrations start pending.
func (s *Server) requireApproval() bool {
	return s.db.SettingBool(store.SettingRequireApproval, true)
}

func (s *Server) handleRegisterForm(w http.ResponseWriter, r *http.Request) {
	if !s.registrationOpen() {
		s.notFoundNegotiated(w, r)
		return
	}
	plans, err := s.db.PublicPlans()
	if err != nil {
		uiError(w, r, err)
		return
	}
	views.Register(plans, views.Flash{}).Render(r.Context(), w)
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.registrationOpen() {
		s.notFoundNegotiated(w, r)
		return
	}
	// Registrations share the login limiter bucket: same bcrypt cost, same
	// abuse profile.
	if !s.allowLogin(r) {
		uiFail(w, r, http.StatusTooManyRequests, views.T(r.Context(), "err.throttled"), nil)
		return
	}
	plans, err := s.db.PublicPlans()
	if err != nil {
		uiError(w, r, err)
		return
	}
	fail := func(msg string) {
		views.Register(plans, views.Flash{Msg: msg}).Render(r.Context(), w)
	}

	username := strings.TrimSpace(r.FormValue(views.FieldUsername))
	email := strings.TrimSpace(r.FormValue(views.FieldEmail))
	password := r.FormValue(views.FieldPassword)
	if !store.ValidSlug(username) {
		fail(views.T(r.Context(), "reg.err.username"))
		return
	}
	// Multi-tenant registration always requires a valid, verifiable email —
	// it is the account-recovery and notification channel.
	if !validEmail(email) {
		fail(views.T(r.Context(), "flash.emailreq"))
		return
	}
	if err := store.ValidPassword(password); err != nil {
		msg, _ := refusal(r.Context(), err)
		fail(msg)
		return
	}

	var plan *store.Plan
	pid, _ := strconv.ParseInt(r.FormValue(views.FieldPlan), 10, 64)
	if pid == 0 {
		pid = s.defaultPlan() // the instance's rule for "no plan named"
	}
	if pid != 0 {
		p, err := s.db.GetPlan(pid)
		if err != nil || !p.Public {
			fail(views.T(r.Context(), "reg.err.plan"))
			return
		}
		plan = p
	} else if len(plans) > 0 {
		fail(views.T(r.Context(), "reg.err.plan"))
		return
	}

	orgName := strings.TrimSpace(r.FormValue(views.FieldOrg))
	if orgName != "" {
		if plan == nil || !plan.OrgsAllowed {
			fail(views.T(r.Context(), "reg.err.noorgs"))
			return
		}
		if !store.ValidSlug(orgName) {
			fail(views.T(r.Context(), "reg.err.orgname"))
			return
		}
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		uiError(w, r, err)
		return
	}
	signup := store.Signup{Name: username, Email: email, PassHash: string(hash), Status: store.StatusActive, Org: orgName}
	if s.requireApproval() {
		signup.Status = store.StatusPending
	}
	if plan != nil {
		signup.PlanID = plan.ID
	}
	u, err := s.db.SignUp(signup)
	if errors.Is(err, store.ErrNameTaken) || errors.Is(err, store.ErrSlugReserved) {
		fail(views.T(r.Context(), "flash.nametaken"))
		return
	}
	if err != nil {
		// Generic message for anything else (notably an email collision): the
		// raw driver error would confirm the email is registered (account
		// enumeration) and leak schema/engine strings to an anonymous client.
		log.Printf("register %q: %v", username, err)
		fail(views.T(r.Context(), "reg.err.failed"))
		return
	}
	if u.Status == store.StatusPending {
		s.mailUser(u, views.T(r.Context(), "mail.pendingsub"),
			views.Tf(r.Context(), "mail.pendingbody", u.Name, s.cfg.BaseURL))
		s.mailAdmins(func(ctx context.Context) (string, string) {
			return views.T(ctx, "mail.adminsub"),
				views.Tf(ctx, "mail.adminbody", u.Name, s.cfg.BaseURL)
		})
		s.renderLogin(w, r, false, views.Flash{Msg: views.T(r.Context(), "flash.regpending"), OK: true})
		return
	}
	s.mailUser(u, views.Tf(r.Context(), "mail.welcomesub", s.cfg.BaseURL),
		views.Tf(r.Context(), "mail.welcomebody", u.Name, s.cfg.BaseURL))
	s.grantSession(w, r, u.ID)
}

// handleInstanceSettings updates the DB-backed policy toggles (super admin).
func (s *Server) handleInstanceSettings(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	for _, key := range []string{"allow_registrations", "require_approval"} {
		v := "0"
		if r.FormValue(key) != "" {
			v = "1"
		}
		if err := s.db.SetSetting(key, v); err != nil {
			uiError(w, r, err)
			return
		}
	}
	s.instanceFlash(w, r, views.T(r.Context(), "flash.settingssaved"))
}

// planFromForm reads the shared plan form fields.
func planFromForm(r *http.Request) store.Plan {
	geti := func(name string) int64 {
		n, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue(name)), 10, 64)
		if n < 0 {
			n = 0
		}
		return n
	}
	storageBytes, _ := formBytes(r, views.FieldPlanStorage)
	retention, _ := formSeconds(r, views.FieldPlanRetention)
	return store.Plan{
		Name:         strings.TrimSpace(r.FormValue(views.FieldName)),
		MaxCaches:    geti("max_caches"),
		MaxMembers:   geti("max_members"),
		MaxStorage:   storageBytes,
		MaxRetention: retention,
		OrgsAllowed:  r.FormValue(views.FieldOrgsAllowed) != "",
		Public:       r.FormValue(views.FieldPublic) != "",
	}
}

func (s *Server) handleCreatePlan(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	p := planFromForm(r)
	if p.Name == "" {
		s.instanceFlash(w, r, views.T(r.Context(), "flash.plannamereq"))
		return
	}
	if _, err := s.db.CreatePlan(&p); err != nil {
		s.flashStore(w, r, views.RouteSettings, err)
		return
	}
	s.instanceFlash(w, r, views.Tf(r.Context(), "flash.plancreated", p.Name))
}

func (s *Server) handleEditPlan(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue(api.ParamID), 10, 64)
	cur, err := s.db.GetPlan(id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		uiError(w, r, err)
		return
	}
	p := planFromForm(r)
	p.ID = cur.ID
	if p.Name == "" {
		p.Name = cur.Name
	}
	if err := s.db.UpdatePlan(&p); err != nil {
		uiError(w, r, err)
		return
	}
	s.instanceFlash(w, r, views.Tf(r.Context(), "flash.planupdated", p.Name))
}

func (s *Server) handleDeletePlan(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue(api.ParamID), 10, 64)
	if err := s.db.DeletePlan(id); err != nil {
		s.flashStore(w, r, views.RouteSettings, err)
		return
	}
	s.instanceFlash(w, r, views.T(r.Context(), "flash.plandeleted"))
}

func (s *Server) handleApproveUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	u, ok := s.userByPath(w, r)
	if !ok {
		return
	}
	if err := s.db.SetUserStatus(u.ID, store.StatusActive); err != nil {
		uiError(w, r, err)
		return
	}
	mctx := mailCtx(u)
	s.mailUser(u, views.T(mctx, "mail.approvedsub"),
		views.Tf(mctx, "mail.approvedbody", u.Name, s.cfg.BaseURL, s.cfg.BaseURL))
	s.instanceFlash(w, r, views.Tf(r.Context(), "flash.userapproved", u.Name))
}

// userCanCreateOrg: instance admins always; otherwise the personal account's
// plan must include organizations (multi-tenant mode only).
func (s *Server) userCanCreateOrg(u *store.User) bool {
	if u == nil {
		return false
	}
	if u.Superadmin() {
		return true
	}
	if !s.cfg.SelfService {
		return false
	}
	personal, err := s.db.GetAccount(u.Name)
	if err != nil {
		return false
	}
	plan, err := s.db.AccountPlan(personal)
	if err != nil || plan == nil {
		// No plan = unlimited, which includes orgs.
		return err == nil
	}
	return plan.OrgsAllowed
}

// handleUserCreateOrg lets a plan-entitled user mint an organization they
// administer. The org inherits the creator's plan.
const noPlan = 0

func (s *Server) handleUserCreateOrg(w http.ResponseWriter, r *http.Request) {
	u := s.requireUser(w, r)
	if u == nil {
		return
	}
	if !s.userCanCreateOrg(u) {
		uiFail(w, r, http.StatusForbidden, views.T(r.Context(), "err.noorgs"), nil)
		return
	}
	name := strings.TrimSpace(r.FormValue(views.FieldName))
	var planID int64 = noPlan
	if !u.Superadmin() {
		personal, err := s.db.GetAccount(u.Name)
		if err != nil {
			uiError(w, r, err)
			return
		}
		planID = personal.PlanID
	}
	if _, err := s.db.CreateOrg(name, u.ID, planID); err != nil {
		s.flashStore(w, r, views.RouteOrgs, err)
		return
	}
	s.orgsFlash(w, r, views.Tf(r.Context(), "flash.orgcreated", name))
}

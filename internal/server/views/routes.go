package views

import (
	"strconv"
	"strings"

	"github.com/stubbedev/xilo/internal/api"
)

// Wildcards of the admin routes that the API's routes do not already name.
const (
	ParamSlug = "slug"
	ParamUser = "uid"
)

// The admin UI's routes. A link to one that has wildcards is made by api.Link,
// IDLink or CacheLink.
const (
	RouteRegister = "/register"

	RouteAdmin              = "/admin"
	RouteLogin              = RouteAdmin + "/login"
	RouteLoginCode          = RouteLogin + "/code"
	RoutePasskeyLoginBegin  = RouteLogin + "/passkey/begin"
	RoutePasskeyLoginFinish = RouteLogin + "/passkey/finish"
	RouteLogout             = RouteAdmin + "/logout"
	RouteSignIn             = RouteAdmin + "/signin"
	RouteSessionSwitch      = RouteAdmin + "/session/switch"
	RouteContext            = RouteAdmin + "/context"

	RouteCaches         = RouteAdmin + "/caches"
	RouteCache          = RouteAdmin + "/cache/{" + api.ParamAccount + "}/{" + api.ParamName + "}"
	RouteCachePath      = RouteCache + "/path/{" + api.ParamHash + "}"
	RouteCacheConfigure = RouteCache + "/configure"
	RouteCacheRotate    = RouteCache + "/rotate"
	RouteCacheDelete    = RouteCache + "/delete"
	RouteCacheTokens    = RouteCache + "/tokens"

	RouteTokens      = RouteAdmin + "/tokens"
	RouteTokenEdit   = RouteTokens + "/{" + api.ParamID + "}/edit"
	RouteTokenRevoke = RouteTokens + "/{" + api.ParamID + "}/revoke"

	RouteOrgs            = RouteAdmin + "/orgs"
	RouteNewOrg          = RouteAdmin + "/neworg"
	RouteOrg             = RouteAdmin + "/org/{" + ParamSlug + "}"
	RouteOrgDelete       = RouteOrg + "/delete"
	RouteOrgStatus       = RouteOrg + "/status"
	RouteOrgMembers      = RouteOrg + "/members"
	RouteOrgMemberRemove = RouteOrgMembers + "/{" + ParamUser + "}/remove"

	RouteAccount           = RouteAdmin + "/account"
	RouteAccountEmail      = RouteAccount + "/email"
	RouteAccountAppearance = RouteAccount + "/appearance"
	RoutePassword          = RouteAccount + "/password"
	RoutePasswordCheck     = RoutePassword + "/check"
	RouteTOTPEnroll        = RouteAccount + "/totp/enroll"
	RouteTOTPEnable        = RouteAccount + "/totp/enable"
	RouteTOTPDisable       = RouteAccount + "/totp/disable"

	RoutePasskeyRegisterBegin  = RouteAdmin + "/passkeys/register/begin"
	RoutePasskeyRegisterFinish = RouteAdmin + "/passkeys/register/finish"
	RoutePasskeyDelete         = RouteAdmin + "/passkeys/{" + api.ParamID + "}/delete"

	RouteConsole          = RouteAdmin + "/console"
	RouteSettings         = RouteAdmin + "/settings"
	RouteSettingsInstance = RouteSettings + "/instance"
	RouteSettingsRules    = RouteSettings + "/rules"
	RouteStatus           = RouteAdmin + "/status"
	RouteStatusData       = RouteStatus + "/data"
	RouteAudit            = RouteAdmin + "/audit"
	RouteGC               = RouteAdmin + "/gc"

	RoutePlans      = RouteAdmin + "/plans"
	RoutePlanEdit   = RoutePlans + "/{" + api.ParamID + "}/edit"
	RoutePlanDelete = RoutePlans + "/{" + api.ParamID + "}/delete"

	RouteUsers       = RouteAdmin + "/users"
	RouteUserReset   = RouteUsers + "/{" + api.ParamID + "}/reset"
	RouteUserDelete  = RouteUsers + "/{" + api.ParamID + "}/delete"
	RouteUserApprove = RouteUsers + "/{" + api.ParamID + "}/approve"
)

func IDLink(route string, id int64) string {
	return api.Link(route, strconv.FormatInt(id, 10))
}

// CacheLink links to a page of the cache ref, "<account>/<cache>".
func CacheLink(route, ref string) string {
	account, name, _ := strings.Cut(ref, "/")
	return api.Link(route, account, name)
}

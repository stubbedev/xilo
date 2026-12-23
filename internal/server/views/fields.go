package views

// Form fields and query parameters, named by the form that renders them and
// read back by its handler. A field that sets an instance setting is named by the
// store.Setting constant instead.
const (
	FieldCache         = "cache"
	FieldCode          = "code"
	FieldConfirm       = "confirm"
	FieldContext       = "ctx"
	FieldCurrent       = "current"
	FieldEmail         = "email"
	FieldFormat        = "format"
	FieldFrom          = "from"
	FieldLocale        = "locale"
	FieldMaxSize       = "max"
	FieldMethod        = "method"
	FieldName          = "name"
	FieldNamespace     = "namespace"
	FieldNew           = "new"
	FieldOrg           = "org"
	FieldPassword      = "password"
	FieldPending       = "pending"
	FieldPermanent     = "permanent"
	FieldPlan          = "plan"
	FieldPlanRetention = "plan_retention"
	FieldPlanStorage   = "plan_storage"
	FieldMaxCaches     = "max_caches"
	FieldMaxMembers    = "max_members"
	FieldPriority      = "priority"
	FieldPrivate       = "private"
	FieldPublic        = "public"
	FieldRate          = "rate"
	FieldRetention     = "retention"
	FieldRole          = "role"
	FieldStatus        = "status"
	FieldStorage       = "storage"
	FieldTheme         = "theme"
	FieldTo            = "to"
	FieldTTL           = "ttl"
	FieldUser          = "user"
	FieldUserID        = "user_id"
	FieldUsername      = "username"
	FieldWindow        = "window"
	FieldInstanceCap   = "instance_cap"
	FieldOrgsAllowed   = "orgs_allowed"
	FieldQuery         = "q"
	FieldSort          = "sort"
	FieldDir           = "dir"
	FieldPage          = "page"
)

// Listings that share a page prefix their query parameters: tokens[sort].
const (
	GroupCaches = "caches"
	GroupChunks = "chunks"
	GroupPage   = "page"
	GroupTokens = "tokens"

	SuffixDir    = "[dir]"
	SuffixNumber = "[number]"
	SuffixQuery  = "[q]"
	SuffixSize   = "[size]"
	SuffixSort   = "[sort]"
)

// Regions a listing swaps in place.
const (
	TargetAudit  = "#audit-results"
	TargetCaches = "#cache-list"
	TargetChunks = "#chunk-list"
	TargetPaths  = "#path-results"
	TargetTokens = "#token-list"
)

// Columns only the token table has.
const (
	SortByName    = "name"
	SortByPerms   = "perms"
	SortByScope   = "scope"
	SortByExpires = "expires"
)

// Verdicts on a new password. "" is an empty field; short and mismatch are
// refused.
const (
	PasswordShort    = "short"
	PasswordMismatch = "mismatch"
	PasswordWeak     = "weak"
	PasswordStrong   = "strong"
)

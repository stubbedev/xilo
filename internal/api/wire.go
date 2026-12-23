package api

import (
	"fmt"
	"strings"
)

// Header names net/http has no constants for.
const (
	HeaderAccept          = "Accept"
	HeaderAcceptEncoding  = "Accept-Encoding"
	HeaderAcceptLanguage  = "Accept-Language"
	HeaderAuthorization   = "Authorization"
	HeaderCacheControl    = "Cache-Control"
	HeaderContentEncoding = "Content-Encoding"
	HeaderContentLength   = "Content-Length"
	HeaderContentType     = "Content-Type"
	HeaderCookie          = "Cookie"
	HeaderETag            = "ETag"
	HeaderIfNoneMatch     = "If-None-Match"
	HeaderLocation        = "Location"
	HeaderOrigin          = "Origin"
	HeaderReferer         = "Referer"
	HeaderVary            = "Vary"
	HeaderWWWAuthenticate = "WWW-Authenticate"
	HeaderForwardedFor    = "X-Forwarded-For"
	HeaderRealIP          = "X-Real-IP"
)

const (
	BearerPrefix = "Bearer "

	EncodingGzip     = "gzip"
	EncodingIdentity = "identity"
	EncodingZstd     = "zstd"

	MediaBytes     = "application/octet-stream"
	MediaCacheInfo = "text/x-nix-cache-info"
	MediaEvents    = "text/event-stream"
	MediaForm      = "application/x-www-form-urlencoded"
	MediaHTML      = "text/html"
	MediaJSON      = "application/json"
	MediaNar       = "application/x-nix-nar"
	MediaNarinfo   = "text/x-nix-narinfo"
	MediaText      = "text/plain"
)

// Wildcards of the routes below, as http.Request.PathValue names them.
const (
	ParamAccount = "account"
	ParamCache   = "cache"
	ParamFile    = "file"
	ParamHash    = "hash"
	ParamID      = "id"
	ParamName    = "name"
)

// The binary cache nix pulls from, and the push protocol beside it.
const (
	RouteBinaryCache   = "/c/{" + ParamAccount + "}/{" + ParamCache + "}"
	RouteCacheInfo     = RouteBinaryCache + "/nix-cache-info"
	RouteNar           = RouteBinaryCache + "/nar/{" + ParamID + "}"
	RouteNarinfo       = RouteBinaryCache + "/{" + ParamFile + "}"
	routePush          = RouteBinaryCache + "/api"
	RoutePushConfig    = routePush + "/config"
	RouteMissingPaths  = routePush + "/get-missing-paths"
	RouteMissingChunks = routePush + "/get-missing-chunks"
	RouteChunkFilter   = routePush + "/chunk-filter"
	RouteChunk         = routePush + "/chunk/{" + ParamHash + "}"
	RoutePath          = routePush + "/path"
)

// The management API.
const (
	routeV1           = "/api/v1"
	RouteCaches       = routeV1 + "/caches"
	RouteCache        = RouteCaches + "/{" + ParamAccount + "}/{" + ParamName + "}"
	RouteCacheRotate  = RouteCache + "/rotate"
	RouteAccounts     = routeV1 + "/accounts"
	RouteAccount      = RouteAccounts + "/{" + ParamAccount + "}"
	RouteNamespaces   = routeV1 + "/namespaces"
	RouteWhoami       = routeV1 + "/whoami"
	RouteTokens       = routeV1 + "/tokens"
	RouteTokenRevoke  = RouteTokens + "/{" + ParamID + "}/revoke"
	RouteGC           = routeV1 + "/gc"
	RouteHealth       = "/healthz"
	RouteMetrics      = "/metrics"
	ManagementAPIPath = routeV1 + "/"
	BinaryCachePath   = "/c/"
)

// Link fills in a route's wildcards, in order.
func Link(route string, values ...string) string {
	var b strings.Builder
	rest := route
	for _, v := range values {
		before, after, ok := strings.Cut(rest, "{")
		if !ok {
			panic(fmt.Sprintf("route %s has fewer wildcards than the %d values given", route, len(values)))
		}
		_, after, _ = strings.Cut(after, "}")
		b.WriteString(before + v)
		rest = after
	}
	if strings.Contains(rest, "{") {
		panic(fmt.Sprintf("route %s has more wildcards than the %d values given", route, len(values)))
	}
	return b.String() + rest
}

// CacheURL is the substituter URL of the cache ref, "<account>/<cache>", on the
// server at base.
func CacheURL(base, ref string) string {
	return strings.TrimRight(base, "/") + BinaryCachePath + ref
}

// CacheLink is the URL of a route under RouteBinaryCache for that cache; values
// fill in the wildcards after the cache's own.
func CacheLink(base, ref, route string, values ...string) string {
	return CacheURL(base, ref) + Link(strings.TrimPrefix(route, RouteBinaryCache), values...)
}

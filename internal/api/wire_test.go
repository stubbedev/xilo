package api

import "testing"

func TestCacheLink(t *testing.T) {
	for _, base := range []string{"https://x.test", "https://x.test/"} {
		if got := CacheLink(base, "acme/main", RouteChunk, "ab"); got != "https://x.test/c/acme/main/api/chunk/ab" {
			t.Errorf("%s: %s", base, got)
		}
	}
}

func TestLink(t *testing.T) {
	for _, tt := range []struct {
		route  string
		values []string
		want   string
	}{
		{RouteCaches, nil, "/api/v1/caches"},
		{RouteCacheRotate, []string{"acme", "main"}, "/api/v1/caches/acme/main/rotate"},
		{RouteNar, []string{"acme", "main", "x.nar"}, "/c/acme/main/nar/x.nar"},
		{RouteTokenRevoke, []string{"{7}"}, "/api/v1/tokens/{7}/revoke"},
	} {
		if got := Link(tt.route, tt.values...); got != tt.want {
			t.Errorf("Link(%s, %v) = %s, want %s", tt.route, tt.values, got, tt.want)
		}
	}
	for name, values := range map[string][]string{"too few": {"acme"}, "too many": {"acme", "main", "x"}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s values were accepted", name)
				}
			}()
			Link(RouteCache, values...)
		}()
	}
}

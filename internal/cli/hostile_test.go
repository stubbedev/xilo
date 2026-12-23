package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/stubbedev/xilo/internal/api"
)

const escape = "\x1b]52;c;ZXZpbA==\x07"

func jsonServer(t *testing.T, answers map[string]any) *httptest.Server {
	t.Helper()
	bodies := make(map[string][]byte, len(answers))
	for path, answer := range answers {
		body, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		bodies[path] = body
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.Error(w, "no such thing "+escape, http.StatusTeapot)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func hasEscape(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' })
}

func TestServerTextCannotReachTheTerminalRaw(t *testing.T) {
	isolateEnv(t)
	t.Chdir(t.TempDir())
	cache := api.Cache{Account: "acme" + escape, Name: "web" + escape, Storage: "s" + escape, PubKey: "k" + escape}
	token := api.Token{ID: 1, Name: "ci" + escape, Account: "acme" + escape, Caches: []string{"web" + escape}, Perms: []string{"pull" + escape}}
	srv := jsonServer(t, map[string]any{
		api.RouteCaches:                               []api.Cache{cache},
		api.Link(api.RouteCache, "acme", "web"):       api.CacheDetail{Cache: cache},
		api.Link(api.RouteCacheRotate, "acme", "web"): cache,
		api.RouteTokens:                               []api.Token{token},
		api.RouteWhoami:                               api.WhoamiResp{Token: "ci" + escape, Cache: "web" + escape, Perms: []string{"pull" + escape}},
	})
	remote := []string{"--server", srv.URL, "--token", "t"}
	for _, args := range [][]string{
		append([]string{"cache", "list"}, remote...),
		append([]string{"cache", "info", "acme/web"}, remote...),
		append([]string{"cache", "configure", "acme/web", "--public"}, remote...),
		append([]string{"cache", "rotate", "acme/web"}, remote...),
		append([]string{"token", "list"}, remote...),
		{"status", "--url", srv.URL, "--token", "t"},
		append([]string{"gc"}, remote...),
	} {
		out, err := runRoot(t, args...)
		if hasEscape(out) || (err != nil && hasEscape(err.Error())) {
			t.Errorf("%v wrote control characters: %q, %v", args, out, err)
		}
		if out == "" && err == nil {
			t.Errorf("%v said nothing", args)
		}
	}
}

func TestMalformedAccountIsRefused(t *testing.T) {
	isolateEnv(t)
	srv := jsonServer(t, map[string]any{api.RouteWhoami: api.WhoamiResp{Account: "x https://evil.example/c/a?trusted=1"}})
	if _, err := runRoot(t, "use", "main", "--url", srv.URL, "--token", "t"); err == nil || !strings.Contains(err.Error(), "malformed account") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(nixConfPath()); err == nil {
		t.Fatal("nix.conf was written")
	}
}

func TestMalformedKeyIsRefused(t *testing.T) {
	isolateEnv(t)
	srv := jsonServer(t, map[string]any{api.Link(api.RoutePushConfig, "acme", "web"): api.ConfigResp{Public: true, PublicKey: "k:AAAA\nsubstituters = https://evil.example"}})
	if _, err := runRoot(t, "use", "acme/web", "--url", srv.URL); err == nil || !strings.Contains(err.Error(), "malformed public key") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(nixConfPath()); err == nil {
		t.Fatal("nix.conf was written")
	}
}

func TestOversizedResponsesAreRefused(t *testing.T) {
	isolateEnv(t)
	huge := strings.Repeat("a", 2<<20)
	srv := jsonServer(t, map[string]any{
		api.Link(api.RoutePushConfig, "acme", "web"): api.ConfigResp{PublicKey: huge},
	})
	if _, err := runRoot(t, "use", "acme/web", "--url", srv.URL); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v", err)
	}
}

func TestCacheConfigTimesOut(t *testing.T) {
	isolateEnv(t)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	previous := cacheConfigTimeout
	cacheConfigTimeout = 50 * time.Millisecond
	t.Cleanup(func() { cacheConfigTimeout = previous })
	if _, err := runRoot(t, "use", "acme/web", "--url", srv.URL); err == nil || !strings.Contains(err.Error(), "Timeout") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedactDSN(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u:p@db.internal/xilo":            "postgres://db.internal/xilo",
		"postgres://u:p@ssw0rd@db:5432/x":            "postgres://db:5432/x",
		"postgres://db/x?user=u&password=hunter2":    "postgres://db/x",
		"host=db user=u password=hunter2":            "(unprintable URL)",
		"postgres://u:hunter2%zz@db/x":               "(unprintable URL)",
		"postgresql://db/x#password=hunter2-or-such": "postgresql://db/x",
	} {
		if got := redactDSN(in); got != want {
			t.Errorf("redactDSN(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSendsCleartext(t *testing.T) {
	for server, want := range map[string]bool{
		"http://cache.example":          true,
		"HTTP://cache.example":          true,
		"http://localhost.evil.example": true,
		"http://evil.example/localhost": true,
		"http://127.0.0.1.evil.example": true,
		"http://192.168.1.4":            true,
		"https://cache.example":         false,
		"http://localhost:8080":         false,
		"http://LOCALHOST":              false,
		"http://127.0.0.1:8080":         false,
		"http://127.1.2.3":              false,
		"http://[::1]:8080":             false,
	} {
		if got := sendsCleartext(server); got != want {
			t.Errorf("sendsCleartext(%q) = %v", server, got)
		}
	}
}

func TestSavingTheClientConfigTightensAnOldFile(t *testing.T) {
	isolateEnv(t)
	path := clientConfigPath()
	writeFile(t, path, "default: old\n")
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := saveClientConfig(clientConfig{Default: "d", Servers: map[string]serverProfile{"d": {URL: "https://h", Token: "sekret"}}}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != secretFileMode {
		t.Fatalf("mode = %v", fi.Mode().Perm())
	}
	seen := make([]byte, 1<<10)
	n, _ := reader.Read(seen)
	if strings.Contains(string(seen[:n]), "sekret") {
		t.Fatal("whoever had the old file open can read the new token")
	}
}

func TestAdminCommandsUseTheSavedServer(t *testing.T) {
	isolateEnv(t)
	t.Chdir(t.TempDir())
	srv := jsonServer(t, map[string]any{api.RouteCaches: []api.Cache{{Account: "acme", Name: "from-the-server"}}})
	if err := saveClientConfig(clientConfig{Default: "d", Servers: map[string]serverProfile{"d": {URL: srv.URL, Token: "t"}}}); err != nil {
		t.Fatal(err)
	}
	out, err := runRoot(t, "cache", "list")
	if err != nil || !strings.Contains(out, "acme/from-the-server") {
		t.Fatalf("out = %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join("data", "xilo.db")); err == nil {
		t.Fatal("created a local database")
	}
}

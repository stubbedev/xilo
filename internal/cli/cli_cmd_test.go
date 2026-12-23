package cli

// Command-level tests: run the real cobra tree against a temp-dir config/DB,
// capturing stdout (commands print with fmt.Printf).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// isolateEnv points HOME/XDG at temp dirs and clears xilo env vars so tests
// never touch the real ~ or a real server config.
func isolateEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	for _, v := range []string{"XILO_CONFIG", "XILO_URL", "XILO_TOKEN", "XILO_DATA_DIR", "XILO_LISTEN", "XILO_BASE_URL", "XILO_ADMIN_PASSWORD"} {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}
	return home
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	return string(out), runErr
}

func runRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := Root()
	root.SetArgs(args)
	return captureStdout(t, root.Execute)
}

// writeConfig writes a minimal xilo.yaml with data_dir in a temp dir and
// returns its path.
func writeConfig(t *testing.T, extra string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "xilo.yaml")
	body := "data_dir: " + filepath.Join(dir, "data") + "\n" + extra
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestCacheLifecycle(t *testing.T) {
	isolateEnv(t)
	cfg := writeConfig(t, "")

	// A bare name on an empty instance is refused rather than silently
	// creating an account called "default".
	if _, err := runRoot(t, "--config", cfg, "cache", "create", "foo"); err == nil ||
		!strings.Contains(err.Error(), "<account>/<name>") {
		t.Fatalf("bare name on empty instance: err = %v", err)
	}

	out, err := runRoot(t, "--config", cfg, "cache", "create", "default/foo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "created cache default/foo") || !strings.Contains(out, "trusted-public-keys = localhost/default/foo-1:") {
		t.Fatalf("create output: %q", out)
	}

	// With exactly one account, a bare name is unambiguous and resolves.
	if _, err := runRoot(t, "--config", cfg, "cache", "create", "bare"); err != nil {
		t.Fatalf("bare name with one account: %v", err)
	}
	pubkey := ""
	for line := range strings.SplitSeq(out, "\n") {
		if _, after, ok := strings.Cut(line, "trusted-public-keys = "); ok {
			pubkey = strings.TrimSpace(after)
		}
	}

	out, err = runRoot(t, "--config", cfg, "cache", "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "foo") || !strings.Contains(out, "public") || !strings.Contains(out, "40") {
		t.Fatalf("list output: %q", out)
	}

	out, err = runRoot(t, "--config", cfg, "cache", "info", "foo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"name:        default/foo", "visibility:  public", "retention:   global default", "max size:    unlimited", "paths:       0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("info output missing %q: %q", want, out)
		}
	}

	out, err = runRoot(t, "--config", cfg, "cache", "configure", "foo",
		"--private", "--priority", "10", "--retention", "24h", "--max-size", "1KB")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "private") || !strings.Contains(out, "priority=10") || !strings.Contains(out, "retention=24h") || !strings.Contains(out, "1024 bytes") {
		t.Fatalf("configure output: %q", out)
	}

	out, err = runRoot(t, "--config", cfg, "cache", "rotate", "foo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "rotated key for default/foo") {
		t.Fatalf("rotate output: %q", out)
	}
	if pubkey != "" && strings.Contains(out, pubkey) {
		t.Fatal("rotate did not change the public key")
	}

	// destroy refuses without --yes
	if _, err := runRoot(t, "--config", cfg, "cache", "destroy", "foo"); err == nil ||
		!strings.Contains(err.Error(), "--yes") {
		t.Fatalf("destroy without --yes: err = %v", err)
	}
	if _, err := runRoot(t, "--config", cfg, "cache", "destroy", "foo", "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "--config", cfg, "cache", "info", "foo"); err == nil {
		t.Fatal("info on destroyed cache should error")
	}
}

func TestTokenLifecycle(t *testing.T) {
	isolateEnv(t)
	cfg := writeConfig(t, "")

	if _, err := runRoot(t, "--config", cfg, "cache", "create", "default/foo"); err != nil {
		t.Fatal(err)
	}

	// no perms -> error
	if _, err := runRoot(t, "--config", cfg, "token", "create", "t0"); err == nil ||
		!strings.Contains(err.Error(), "--push / --pull / --manage") {
		t.Fatalf("no-perm create: err = %v", err)
	}

	out, err := runRoot(t, "--config", cfg, "token", "create", "t1", "--push", "--pull", "--cache", "default/foo", "--ttl", "720h")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "created token t1 (id=1) perms=push,pull scope=default/foo") || !strings.Contains(out, "Store it now") {
		t.Fatalf("create output: %q", out)
	}

	out, err = runRoot(t, "--config", cfg, "token", "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "t1") || !strings.Contains(out, "active") || !strings.Contains(out, "default/foo") {
		t.Fatalf("list output: %q", out)
	}

	if _, err := runRoot(t, "--config", cfg, "token", "revoke", "notanumber"); err == nil {
		t.Fatal("revoke with bad id should error")
	}
	out, err = runRoot(t, "--config", cfg, "token", "revoke", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "revoked token 1") {
		t.Fatalf("revoke output: %q", out)
	}
	out, _ = runRoot(t, "--config", cfg, "token", "list")
	if !strings.Contains(out, "revoked") {
		t.Fatalf("list after revoke: %q", out)
	}
}

func TestGCCommand(t *testing.T) {
	isolateEnv(t)
	cfg := writeConfig(t, "")

	out, err := runRoot(t, "--config", cfg, "gc", "--older-than", "1h")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "evicted 0 paths\n") || !strings.Contains(out, "removed 0 chunks, freed 0 bytes") {
		t.Fatalf("gc output: %q", out)
	}
}

func TestLocalGCEnforcesTheCacheCapAndCacheInfoShowsIt(t *testing.T) {
	isolateEnv(t)
	cfg := writeConfig(t, "")
	if _, err := runRoot(t, "--config", cfg, "cache", "create", "acct/c"); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "--config", cfg, "cache", "configure", "acct/c", "--max-size", "250B"); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(filepath.Dir(cfg), "data", "xilo.db"))
	if err != nil {
		t.Fatal(err)
	}
	ca, err := db.GetCache(context.Background(), "acct", "c")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for i := range 4 {
		h := fmt.Sprintf("chunk%d", i)
		sh := fmt.Sprintf("%032d", i)
		if err := db.PutChunk("default", h, 100, 100, storage.ChunkKey(h), 1); err != nil {
			t.Fatal(err)
		}
		p := &store.Path{StorePath: "/nix/store/" + sh + "-p", NarHash: "sha256:h", NarSize: 100, Chunks: []string{h}}
		if err := db.PutPath(ca.ID, sh, p); err != nil {
			t.Fatal(err)
		}
		db.TouchPaths(ca.ID, []string{sh}, now+int64(i), 0)
	}
	db.Close()

	out, err := runRoot(t, "--config", cfg, "gc")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "evicted 2 paths\n") || !strings.Contains(out, "removed 2 chunks, freed 200 bytes") {
		t.Fatalf("gc output: %q", out)
	}
	out, err = runRoot(t, "--config", cfg, "cache", "info", "acct/c")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "paths:       2\n") || !strings.Contains(out, "physical:    200 bytes") {
		t.Fatalf("cache info after gc: %q", out)
	}
}

func TestGCBadGraceRefusesToRun(t *testing.T) {
	isolateEnv(t)
	cfg := writeConfig(t, "gc:\n  grace: banana\n")

	_, err := runRoot(t, "--config", cfg, "gc")
	if err == nil || !strings.Contains(err.Error(), `gc.grace: bad duration "banana"`) {
		t.Fatalf("err = %v, want the bad gc.grace named", err)
	}
}

func TestLoginSavesClientConfig(t *testing.T) {
	isolateEnv(t)

	out, err := runRoot(t, "login", "http://srv:8080/", "--token", "tok123")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "http://srv:8080") {
		t.Fatalf("login output: %q", out)
	}
	cc := loadClientConfig()
	p := cc.Servers[cc.Default]
	if p.URL != "http://srv:8080" || p.Token != "tok123" {
		t.Fatalf("saved config = %+v", cc)
	}
	fi, err := os.Stat(clientConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %v, want 0600", fi.Mode().Perm())
	}

	// resolveServer picks the saved values up
	url, token := resolveServer("", "")
	if url != "http://srv:8080" || token != "tok123" {
		t.Fatalf("resolveServer from saved config: %q %q", url, token)
	}
}

func TestLoginTokenFromEnv(t *testing.T) {
	isolateEnv(t)
	t.Setenv("XILO_TOKEN", "envtok")
	if _, err := runRoot(t, "login", "http://srv"); err != nil {
		t.Fatal(err)
	}
	if cc := loadClientConfig(); cc.Servers[cc.Default].Token != "envtok" {
		t.Fatalf("token = %q, want envtok", cc.Servers[cc.Default].Token)
	}
}

func cacheConfigServer(t *testing.T, public bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) != 5 || parts[0] != "c" || parts[3] != "api" || parts[4] != "config" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(api.ConfigResp{
			PublicKey: parts[2] + ":KEYDATA",
			Public:    public,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUseAddAndRemove(t *testing.T) {
	home := isolateEnv(t)
	srv := cacheConfigServer(t, true)
	nixConf := filepath.Join(home, ".config", "nix", "nix.conf")

	out, err := runRoot(t, "use", "default/c1", "--url", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "added "+srv.URL+"/c/default/c1 to nix.conf") {
		t.Fatalf("use output: %q", out)
	}
	body, err := os.ReadFile(nixConf)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "extra-substituters = "+srv.URL+"/c/default/c1") ||
		!strings.Contains(string(body), "extra-trusted-public-keys = c1:KEYDATA") {
		t.Fatalf("nix.conf: %q", body)
	}

	// second cache accumulates
	if _, err := runRoot(t, "use", "default/c2", "--url", srv.URL); err != nil {
		t.Fatal(err)
	}
	body, _ = os.ReadFile(nixConf)
	if !strings.Contains(string(body), srv.URL+"/c/default/c1 "+srv.URL+"/c/default/c2") ||
		!strings.Contains(string(body), "c1:KEYDATA c2:KEYDATA") {
		t.Fatalf("nix.conf after second use: %q", body)
	}

	// remove one of two
	out, err = runRoot(t, "use", "default/c1", "--remove", "--url", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "removed "+srv.URL+"/c/default/c1 from nix.conf") {
		t.Fatalf("remove output: %q", out)
	}
	body, _ = os.ReadFile(nixConf)
	s := string(body)
	if strings.Contains(s, srv.URL+"/c/default/c1") || strings.Contains(s, "c1:KEYDATA") {
		t.Fatalf("c1 not removed: %q", s)
	}
	if !strings.Contains(s, srv.URL+"/c/default/c2") || !strings.Contains(s, "c2:KEYDATA") {
		t.Fatalf("c2 lost during remove: %q", s)
	}
}

func TestUsePrivateCacheWritesNetrc(t *testing.T) {
	home := isolateEnv(t)
	srv := cacheConfigServer(t, false)

	out, err := runRoot(t, "use", "default/priv", "--url", srv.URL, "--token", "pulltok")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "added pull token to ~/.netrc") {
		t.Fatalf("use output: %q", out)
	}
	body, err := os.ReadFile(filepath.Join(home, ".netrc"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "machine "+hostOf(srv.URL)+" login xilo password pulltok") {
		t.Fatalf("netrc: %q", body)
	}
}

func TestUsePrivateCacheNoTokenNote(t *testing.T) {
	home := isolateEnv(t)
	srv := cacheConfigServer(t, false)

	out, err := runRoot(t, "use", "default/priv", "--url", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "note: private cache") {
		t.Fatalf("expected login note, got %q", out)
	}
	if _, err := os.Stat(filepath.Join(home, ".netrc")); !os.IsNotExist(err) {
		t.Fatal("netrc written without a token")
	}
}

func TestUseFetchConfigError(t *testing.T) {
	isolateEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such cache", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	_, err := runRoot(t, "use", "default/ghost", "--url", srv.URL)
	if err == nil || !strings.Contains(err.Error(), "fetch cache config") {
		t.Fatalf("err = %v, want fetch cache config", err)
	}
}

func TestUseRemoveNoNixConf(t *testing.T) {
	isolateEnv(t)
	// no nix.conf exists -> remove is a silent no-op
	out, err := runRoot(t, "use", "default/c1", "--remove", "--url", "http://x")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "removed") {
		t.Fatalf("out = %q", out)
	}
}

func TestUseRemoveDropsEveryKeyGenerationOfThatCacheOnly(t *testing.T) {
	isolateEnv(t)
	sub := "http://x:8080/c/default/c1"
	for _, s := range []struct{ sub, key string }{
		{sub, "x/default/c1-1:AAAA"},
		{sub, "x/default/c1-2:BBBB"},
		{sub, "c1:CCCC"},
		{"http://x:8080/c/default/c10", "x/default/c10-1:DDDD"},
		{"http://x:8080/c/other/c1", "x/other/c1-1:EEEE"},
		{"https://cache.nixos.org", "cache.nixos.org-1:FFFF"},
	} {
		if err := updateNixConf(s.sub, s.key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runRoot(t, "use", "default/c1", "--remove", "--url", "http://x:8080"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(configDir(), "nix", "nix.conf"))
	if err != nil {
		t.Fatal(err)
	}
	subs, keys := parseManagedBlock(string(body))
	if slices.Contains(subs, sub) {
		t.Errorf("substituter %s survived remove: %v", sub, subs)
	}
	want := []string{"x/default/c10-1:DDDD", "x/other/c1-1:EEEE", "cache.nixos.org-1:FFFF"}
	if !slices.Equal(keys, want) {
		t.Errorf("keys after remove = %v, want %v", keys, want)
	}
}

func TestPushCmdEmptyStdin(t *testing.T) {
	isolateEnv(t)
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = orig }()

	// "-" with empty stdin resolves to zero paths -> nil without any network
	if _, err := runRoot(t, "push", "--url", "http://127.0.0.1:1", "default/somecache", "-"); err != nil {
		t.Fatal(err)
	}
}

func TestServeBadConfig(t *testing.T) {
	isolateEnv(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "xilo.yaml")
	if err := os.WriteFile(cfg, []byte("listen: ["), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "--config", cfg, "serve"); err == nil {
		t.Fatal("serve with malformed yaml should error")
	}
}

func TestOpenDBBadConfig(t *testing.T) {
	isolateEnv(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "xilo.yaml")
	if err := os.WriteFile(cfg, []byte("storage:\n  backend: bogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "--config", cfg, "cache", "list"); err == nil ||
		!strings.Contains(err.Error(), "storage.backend") {
		t.Fatalf("err = %v, want storage.backend validation error", err)
	}
}

// Regression (issue #14): on a client machine — no config file, no saved login
// — admin commands must fail with an explanatory error instead of creating a
// data dir with a sqlite DB in the working directory.
func TestAdminCommandsDoNotCreateDataDirOnClient(t *testing.T) {
	isolateEnv(t)
	cwd := t.TempDir()
	t.Chdir(cwd)

	for _, args := range [][]string{
		{"cache", "list"},
		{"cache", "create", "foo"},
		{"token", "list"},
		{"gc"},
		{"fsck"},
	} {
		_, err := runRoot(t, args...)
		if err == nil || !strings.Contains(err.Error(), "no xilo server on this machine") {
			t.Errorf("%v: err = %v, want no-local-server error", args, err)
		}
	}

	ents, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("client commands created %v in the working directory", names)
	}
}

// Client commands with no --url, no XILO_URL and no saved login must say so,
// not dial localhost and surface a connection error.
func TestClientCommandsWithoutServer(t *testing.T) {
	isolateEnv(t)
	t.Chdir(t.TempDir())

	for _, args := range [][]string{
		{"push", "mycache", "/nix/store/whatever"},
		{"use", "mycache"},
	} {
		_, err := runRoot(t, args...)
		if err == nil || !strings.Contains(err.Error(), "no server configured") {
			t.Errorf("%v: err = %v, want no-server error", args, err)
		}
	}
}

func TestDefaultConfig(t *testing.T) {
	isolateEnv(t)

	// 1. explicit env wins
	t.Setenv("XILO_CONFIG", "/some/where/xilo.yaml")
	if got := defaultConfig(); got != "/some/where/xilo.yaml" {
		t.Fatalf("env: %q", got)
	}
	t.Setenv("XILO_CONFIG", "")
	os.Unsetenv("XILO_CONFIG")

	// 2. xilo.yaml in cwd
	cwd := t.TempDir()
	t.Chdir(cwd)
	if err := os.WriteFile(filepath.Join(cwd, "xilo.yaml"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := defaultConfig(); got != "xilo.yaml" {
		t.Fatalf("cwd: %q", got)
	}

	// 3. XDG user config
	if err := os.Remove(filepath.Join(cwd, "xilo.yaml")); err != nil {
		t.Fatal(err)
	}
	xdgPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "xilo", "xilo.yaml")
	if err := os.MkdirAll(filepath.Dir(xdgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xdgPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := defaultConfig(); got != xdgPath {
		t.Fatalf("xdg: %q, want %q", got, xdgPath)
	}

	// 4. final fallback (only assertable when /etc/xilo/xilo.yaml is absent)
	if err := os.Remove(xdgPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/etc/xilo/xilo.yaml"); os.IsNotExist(err) {
		if got := defaultConfig(); got != "xilo.yaml" {
			t.Fatalf("fallback: %q", got)
		}
	}
}

func TestRootHasSubcommands(t *testing.T) {
	isolateEnv(t)
	root := Root()
	want := []string{"serve", "push", "watch", "login", "use", "cache", "token", "gc"}
	for _, name := range want {
		found := false
		for _, c := range root.Commands() {
			if c.Name() == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing subcommand %q", name)
		}
	}
}

func TestConfigDirFallback(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	os.Unsetenv("XDG_CONFIG_HOME")
	os.Unsetenv("HOME")
	if got := configDir(); got != ".config" {
		t.Fatalf("configDir fallback = %q", got)
	}
	if got := clientConfigPath(); got != filepath.Join(".config", "xilo", "config.yaml") {
		t.Fatalf("clientConfigPath fallback = %q", got)
	}
}

func TestPushCmdServerError(t *testing.T) {
	isolateEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	_, err := runRoot(t, "push", "default/c", "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-x", "--url", srv.URL, "--quiet")
	if err == nil || !strings.Contains(err.Error(), "fetch server config") {
		t.Fatalf("err = %v, want fetch server config", err)
	}
}

func TestUseFetchConfigBadJSON(t *testing.T) {
	isolateEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{oops"))
	}))
	t.Cleanup(srv.Close)

	if _, err := runRoot(t, "use", "c", "--url", srv.URL); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestServeDBOpenError(t *testing.T) {
	isolateEnv(t)
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	// xilo.db as a *directory* makes store.Open fail after config loads fine
	if err := os.MkdirAll(filepath.Join(dataDir, "xilo.db"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "xilo.yaml")
	if err := os.WriteFile(cfg, []byte("data_dir: "+dataDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "--config", cfg, "serve"); err == nil {
		t.Fatal("serve with unopenable db should error")
	}
}

func TestOpenDBMkdirError(t *testing.T) {
	isolateEnv(t)
	dir := t.TempDir()
	// data_dir is an existing *file* -> MkdirAll fails
	dataDir := filepath.Join(dir, "data")
	if err := os.WriteFile(dataDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "xilo.yaml")
	if err := os.WriteFile(cfg, []byte("data_dir: "+dataDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "--config", cfg, "cache", "list"); err == nil {
		t.Fatal("openDB with file as data_dir should error")
	}
}

func TestGCStorageError(t *testing.T) {
	isolateEnv(t)
	dir := t.TempDir()
	// storage root is an existing *file* -> storage.New fails after openDB works
	rootFile := filepath.Join(dir, "storageroot")
	if err := os.WriteFile(rootFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "xilo.yaml")
	body := "data_dir: " + filepath.Join(dir, "data") + "\nstorage:\n  local:\n    root: " + rootFile + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "--config", cfg, "gc"); err == nil {
		t.Fatal("gc with bad storage root should error")
	}
}

func TestCacheCommandsOnMissingCache(t *testing.T) {
	isolateEnv(t)
	cfg := writeConfig(t, "")
	for _, args := range [][]string{
		{"cache", "info", "ghost"},
		{"cache", "configure", "ghost", "--public"},
		{"cache", "rotate", "ghost"},
		{"cache", "destroy", "ghost", "--yes"},
	} {
		if _, err := runRoot(t, append([]string{"--config", cfg}, args...)...); err == nil {
			t.Errorf("%v on missing cache should error", args)
		}
	}
}

func TestLoginSaveError(t *testing.T) {
	home := isolateEnv(t)
	// XDG_CONFIG_HOME pointing at a *file* makes MkdirAll fail in save
	blocker := filepath.Join(home, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", blocker)
	if _, err := runRoot(t, "login", "http://srv", "--token", "t"); err == nil {
		t.Fatal("login with unwritable config dir should error")
	}
}

// A bare cache name is resolved against the account the token belongs to,
// which only the server knows — the client no longer guesses "default".
func TestResolveRefUsesWhoami(t *testing.T) {
	isolateEnv(t)
	var account string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/whoami" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(api.WhoamiResp{Token: "ci", Account: account, Cache: account + "/web"})
	}))
	t.Cleanup(srv.Close)

	account = "acme"
	got, err := resolveRef(srv.URL, "tok", "web")
	if err != nil || got != "acme/web" {
		t.Fatalf("bare name = %q, %v", got, err)
	}
	// An explicit account is never second-guessed (no round trip needed).
	if got, err := resolveRef("http://unreachable", "", "beta/web"); err != nil || got != "beta/web" {
		t.Fatalf("qualified name = %q, %v", got, err)
	}
	// An instance-wide token names no account, so it cannot resolve one.
	account = ""
	if _, err := resolveRef(srv.URL, "tok", "web"); err == nil ||
		!strings.Contains(err.Error(), "<account>/web") {
		t.Fatalf("instance token: err = %v", err)
	}
	// No token at all: say so, rather than inventing an account.
	if _, err := resolveRef(srv.URL, "", "web"); err == nil ||
		!strings.Contains(err.Error(), "<account>/web") {
		t.Fatalf("no token: err = %v", err)
	}
}

func TestConfigDirFollowsXDGOnEveryPlatform(t *testing.T) {
	home := isolateEnv(t)
	os.Unsetenv("XDG_CONFIG_HOME")
	if got, want := configDir(), filepath.Join(home, ".config"); got != want {
		t.Fatalf("XDG_CONFIG_HOME unset: configDir = %q, want %q (where nix reads nix.conf)", got, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative/dir")
	if got, want := configDir(), filepath.Join(home, ".config"); got != want {
		t.Fatalf("relative XDG_CONFIG_HOME must be ignored: configDir = %q, want %q", got, want)
	}
	custom := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", custom)
	if got := configDir(); got != custom {
		t.Fatalf("configDir = %q, want %q", got, custom)
	}
}

package cli

import (
	"crypto/ed25519"
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/narinfo"
)

// testKey is a well-formed public key for name, the same one every time.
func testKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return narinfo.PublicKeyString(name, ed25519.PublicKey(sum[:]))
}

func mustAddr(t *testing.T, server, ref string) cacheAddr {
	t.Helper()
	a, err := newCacheAddr(server, ref)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func readNixConf(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(nixConfPath())
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func trustedKeys(t *testing.T) []string {
	t.Helper()
	b := parseManagedBlock(readNixConf(t))
	return b.keys()
}

func TestNewCacheAddrNeedsAHost(t *testing.T) {
	if _, err := newCacheAddr("cache.example.com", "a/c"); err == nil {
		t.Fatal("a URL without a scheme and host was accepted")
	}
}

func TestManagedBlockRoundTrips(t *testing.T) {
	isolateEnv(t)
	a, b := mustAddr(t, "https://h/", "acme/web"), mustAddr(t, "https://h", "acme/api")
	var block managedBlock
	block.set(a, "k1")
	block.set(b, "k2")
	user := "# my comment\nsandbox = true"
	content := replaceManagedBlock(user, block)
	if !strings.HasPrefix(content, user+"\n"+blockStart) || !strings.HasSuffix(content, blockEnd+"\n") {
		t.Fatalf("content = %q", content)
	}
	if again := replaceManagedBlock(content, parseManagedBlock(content)); again != content {
		t.Fatalf("not idempotent:\n%q\n%q", content, again)
	}
	for _, want := range []string{
		settingSubstituters + " = https://h/c/acme/web https://h/c/acme/api\n",
		settingTrustedKeys + " = k1 k2\n",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("missing %q in %q", want, content)
		}
	}
}

func TestParseManagedBlockEdges(t *testing.T) {
	for name, tc := range map[string]struct {
		content    string
		subs, keys []string
	}{
		"empty":                  {"", nil, nil},
		"no substituters":        {blockStart + "\n" + settingTrustedKeys + " = k1\n" + blockEnd, nil, []string{"k1"}},
		"outside the block":      {settingTrustedKeys + " = mine\n", nil, nil},
		"record of a gone key":   {blockStart + "\n" + keyRecord + "s1 k1\n" + settingSubstituters + " = s1\n" + blockEnd, []string{"s1"}, nil},
		"record of a gone cache": {blockStart + "\n" + keyRecord + "s1 k1\n" + settingTrustedKeys + " = k1\n" + blockEnd, nil, []string{"k1"}},
	} {
		b := parseManagedBlock(tc.content)
		if !slices.Equal(b.substituters(), tc.subs) || !slices.Equal(b.keys(), tc.keys) {
			t.Errorf("%s: %v, %v", name, b.substituters(), b.keys())
		}
	}
}

func TestKeyGoesWithItsCacheWhateverItsName(t *testing.T) {
	isolateEnv(t)
	cache, other := mustAddr(t, "https://alias.example", "acme/web"), mustAddr(t, "https://alias.example", "acme/api")
	for _, add := range []struct {
		addr cacheAddr
		key  string
	}{{cache, "totally-unrelated-1:AAAA"}, {other, "real.example/acme/api-1:BBBB"}} {
		if err := addToNixConf(add.addr, add.key); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeFromNixConf(cache); err != nil {
		t.Fatal(err)
	}
	if got := trustedKeys(t); !slices.Equal(got, []string{"real.example/acme/api-1:BBBB"}) {
		t.Fatalf("still trusted: %v", got)
	}
}

func TestKeySharedByTwoAddressesStaysUntilBothAreGone(t *testing.T) {
	isolateEnv(t)
	public, alias := mustAddr(t, "https://cache.example", "acme/web"), mustAddr(t, "http://10.0.0.1:8080", "acme/web")
	for _, a := range []cacheAddr{public, alias} {
		if err := addToNixConf(a, "cache.example/acme/web-1:AAAA"); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeFromNixConf(public); err != nil {
		t.Fatal(err)
	}
	if got := trustedKeys(t); len(got) != 1 {
		t.Fatalf("trusted = %v, want the key the other address still needs", got)
	}
	if err := removeFromNixConf(alias); err != nil {
		t.Fatal(err)
	}
	if got := trustedKeys(t); len(got) != 0 {
		t.Fatalf("still trusted: %v", got)
	}
}

func TestRotatedKeyReplacesTheOldOne(t *testing.T) {
	isolateEnv(t)
	web := mustAddr(t, "https://alias.example", "acme/web")
	for _, key := range []string{"real.example/acme/web-1:AAAA", "real.example/acme/web-2:BBBB"} {
		if err := addToNixConf(web, key); err != nil {
			t.Fatal(err)
		}
	}
	if got := trustedKeys(t); !slices.Equal(got, []string{"real.example/acme/web-2:BBBB"}) {
		t.Fatalf("trusted = %v, want only the current generation", got)
	}
}

// Blocks written before keys were recorded are claimed by the key's name.
func TestUnrecordedKeysAreClaimedByName(t *testing.T) {
	old := func(t *testing.T) {
		t.Helper()
		isolateEnv(t)
		if err := os.MkdirAll(filepath.Dir(nixConfPath()), 0o755); err != nil {
			t.Fatal(err)
		}
		content := blockStart + "\n" +
			settingSubstituters + " = http://x:8080/c/default/c1 http://x:8080/c/default/c10 https://cache.nixos.org\n" +
			settingTrustedKeys + " = x/default/c1-1:A x/default/c1-2:B c1:C x/default/c10-1:D x/other/c1-1:E cache.nixos.org-1:F\n" +
			blockEnd + "\n"
		if err := os.WriteFile(nixConfPath(), []byte(content), nixConfMode); err != nil {
			t.Fatal(err)
		}
	}
	others := []string{"x/default/c10-1:D", "x/other/c1-1:E", "cache.nixos.org-1:F"}

	t.Run("remove", func(t *testing.T) {
		old(t)
		if _, err := runRoot(t, "use", "default/c1", "--remove", "--url", "http://x:8080"); err != nil {
			t.Fatal(err)
		}
		if got := trustedKeys(t); !slices.Equal(got, others) {
			t.Fatalf("trusted = %v, want %v", got, others)
		}
		if strings.Contains(readNixConf(t), api.Link(api.RouteBinaryCache, "default", "c1")+" ") {
			t.Fatal("the substituter survived")
		}
	})
	t.Run("add", func(t *testing.T) {
		old(t)
		if err := addToNixConf(mustAddr(t, "http://x:8080", "default/c1"), "x/default/c1-3:G"); err != nil {
			t.Fatal(err)
		}
		if got, want := trustedKeys(t), append(slices.Clone(others), "x/default/c1-3:G"); !slices.Equal(got, want) {
			t.Fatalf("trusted = %v, want %v", got, want)
		}
	})
}

func TestNixConfKeepsItsSymlink(t *testing.T) {
	home := isolateEnv(t)
	target := filepath.Join(home, "dotfiles-nix.conf")
	if err := os.WriteFile(target, []byte("sandbox = true\n"), nixConfMode); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(nixConfPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, nixConfPath()); err != nil {
		t.Fatal(err)
	}
	if err := addToNixConf(mustAddr(t, "https://h", "acme/web"), "k:1"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(nixConfPath())
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("nix.conf is no longer a symlink: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || !strings.HasPrefix(string(got), "sandbox = true\n") || !strings.Contains(string(got), blockStart) {
		t.Fatalf("target = %q, %v", got, err)
	}
}

func TestUnreadableNixConfIsNotOverwritten(t *testing.T) {
	isolateEnv(t)
	if err := os.MkdirAll(nixConfPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := addToNixConf(mustAddr(t, "https://h", "acme/web"), "k:1"); err == nil {
		t.Fatal("rewrote a nix.conf it could not read")
	}
}

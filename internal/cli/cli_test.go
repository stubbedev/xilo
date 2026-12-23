package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestFields(t *testing.T) {
	if got := fields("extra-substituters = a b c"); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("fields = %v, want [a b c]", got)
	}
	if got := fields("x ="); len(got) != 0 {
		t.Fatalf("fields(x =) = %v, want empty", got)
	}
	if got := fields("no equals here"); got != nil {
		t.Fatalf("fields(no =) = %v, want nil", got)
	}
}

func TestResolvePaths(t *testing.T) {
	// normal args passthrough
	got, err := resolvePaths([]string{"/a", "/b"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"/a", "/b"}) {
		t.Fatalf("passthrough = %v", got)
	}

	// len != 1 with "-" -> literal (not stdin)
	got, err = resolvePaths([]string{"-", "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"-", "x"}) {
		t.Fatalf("literal = %v, want [- x]", got)
	}

	// stdin case: swap os.Stdin with a temp file, restore with defer
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("/nix/store/a\n\n  /nix/store/b  \n"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	orig := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = orig }()

	got, err = resolvePaths([]string{"-"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"/nix/store/a", "/nix/store/b"}) {
		t.Fatalf("stdin = %v, want trimmed pair", got)
	}
}

func TestResolveServer(t *testing.T) {
	// point HOME + XDG at a temp dir so no real saved config leaks in
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	// no URL when nothing is set, so callers can report errNoServer instead of
	// quietly dialing localhost
	t.Setenv("XILO_URL", "")
	t.Setenv("XILO_TOKEN", "")
	url, token := resolveServer("", "")
	if url != "" || token != "" {
		t.Fatalf("unconfigured: url=%q token=%q", url, token)
	}

	// env beats default
	t.Setenv("XILO_URL", "http://env")
	t.Setenv("XILO_TOKEN", "envtok")
	url, token = resolveServer("", "")
	if url != "http://env" || token != "envtok" {
		t.Fatalf("env: url=%q token=%q", url, token)
	}

	// flag beats env
	url, token = resolveServer("http://flag", "flagtok")
	if url != "http://flag" || token != "flagtok" {
		t.Fatalf("flag: url=%q token=%q", url, token)
	}
}

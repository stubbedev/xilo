package push

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/xilo/internal/api"
)

func TestOnlyAsked(t *testing.T) {
	asked := []string{"a", "b", "c"}
	for name, tc := range map[string]struct {
		answered, want []string
		refused        bool
	}{
		"subset":     {[]string{"b"}, []string{"b"}, false},
		"none":       {nil, []string{}, false},
		"duplicates": {[]string{"a", "a", "c", "a"}, []string{"a", "c"}, false},
		"unasked":    {[]string{"a", "z"}, nil, true},
	} {
		got, err := onlyAsked("get-missing-paths", asked, tc.answered)
		if (err != nil) != tc.refused || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}

func respondingClient(t *testing.T, body io.Reader) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.Copy(w, body) }))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "c", "", 0)
}

func TestServerResponsesAreBounded(t *testing.T) {
	endless := func(prefix string) io.Reader {
		return io.MultiReader(strings.NewReader(prefix), io.LimitReader(repeating('a'), 8*MaxJSONResp))
	}
	if _, err := respondingClient(t, endless(`{"publicKey":"`)).loadConfig(t.Context()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("config: %v", err)
	}
	if _, err := respondingClient(t, endless(`{"missing":["`)).missing(t.Context(), api.RouteMissingChunks, []string{"a"}); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("missing: %v", err)
	}
}

type repeating byte

func (b repeating) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestServerTuningIsClamped(t *testing.T) {
	cfg := baseCfg()
	cfg.Parallelism, cfg.NarThreshold = 1<<30, 1<<40
	c := newTestClient(newFakeServer(t, cfg), "", 0)
	if _, err := c.loadConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.jobs != maxServerJobs || c.narThreshold != maxNarThreshold {
		t.Fatalf("jobs = %d, narThreshold = %d", c.jobs, c.narThreshold)
	}
}

func TestDuplicateAnswerDoesNotCrashThePush(t *testing.T) {
	nar := []byte("small nar contents")
	fakeNix(t, pathInfoJSON(t, []pathInfo{{Path: pathSmall, NarHash: narHashOf(nar), NarSize: uint64(len(nar))}}),
		map[string][]byte{filepath.Base(pathSmall): nar})
	f := newFakeServer(t, baseCfg())
	f.srv.Config.Handler = repeatMissing(http.HandlerFunc(f.handle))
	if err := newTestClient(f, "", 0).Push(t.Context(), []string{pathSmall}); err != nil {
		t.Fatal(err)
	}
	if len(f.paths) != 1 {
		t.Fatalf("registered %d paths, want 1", len(f.paths))
	}
}

func repeatMissing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/get-missing-paths") {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		var out api.MissingResp
		if err := DecodeJSON(rec.Body, MaxJSONResp, &out); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		hash := out.Missing[0]
		_, _ = io.WriteString(w, `{"missing":["`+hash+`","`+hash+`"]}`)
	})
}

func TestPathsAreNeverOptionsToNix(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$XILO_TEST_ARGV\"\necho '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XILO_TEST_ARGV", log)
	hostile := []string{"--expr", "builtins.exec"}
	if _, err := queryClosure(t.Context(), hostile); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Fields(string(got))
	if end := slices.Index(argv, "--"); end < 0 || !slices.Equal(argv[end+1:], hostile) {
		t.Fatalf("argv = %q, want the paths after --", argv)
	}
}

func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"plain text":                 "plain text",
		"émoji 日本":                   "émoji 日本",
		"ci\x1b]52;c;ZXZpbA==\x07":   "ci]52;c;ZXZpbA==",
		"a\r\nb\tc":                  "a  b c",
		"\u202eabc\u009b31m\x00\x7f": "abc31m",
	} {
		if got := Printable(in); got != want {
			t.Errorf("Printable(%q) = %q, want %q", in, got, want)
		}
	}
	resp := &http.Response{Status: "500 \x1b[2J", Body: io.NopCloser(strings.NewReader("\x1b]0;owned\x07"))}
	if err := httpErr("put path", resp); strings.ContainsFunc(err.Error(), func(r rune) bool { return r < ' ' }) {
		t.Errorf("httpErr = %q", err)
	}
}

func TestWriteFileAtomicFollowsSymlinksAndSetsTheMode(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(link, []byte("new"), stateFileMode); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink was replaced: %v", err)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "new" || fi.Mode().Perm() != stateFileMode {
		t.Fatalf("target = %q, mode %v, %v", got, fi.Mode().Perm(), err)
	}
}

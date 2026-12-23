package cli

import (
	"os"
	"testing"
)

func TestUpdateNetrc(t *testing.T) {
	const (
		server = "https://cache.example:8443/"
		ours   = "machine cache.example login xilo password tok\n"
	)
	for name, tc := range map[string]struct{ before, after string }{
		"no file":             {"", ours},
		"no trailing newline": {"machine other login me password hunter2", ours + "machine other login me password hunter2"},
		"rotated token":       {"machine cache.example login xilo password old\nmachine other login me password p\n", ours + "machine other login me password p\n"},
		"entry with its port": {"machine cache.example:8443 login xilo password old\n", ours},
		"over several lines":  {"machine cache.example\n  login xilo\n  password old\nmachine other\n  login me\n", ours + "machine other\n  login me\n"},
		"two on one line":     {"machine a login b password c machine cache.example login d password e machine f login g\n", ours + "machine a login b password c  machine f login g\n"},
		"default":             {"default login anonymous password me@\n", ours + "default login anonymous password me@\n"},
		"other host's prefix": {"machine cache.example.org login a password b\n", ours + "machine cache.example.org login a password b\n"},
		"comment":             {"# machine cache.example login x password y\nmachine cache.example login x password y\n# keep\n", ours + "# machine cache.example login x password y\n# keep\n"},
		"macro":               {"macdef init\nmachine cache.example login x password y\n\nmachine z login q\n", ours + "macdef init\nmachine cache.example login x password y\n\nmachine z login q\n"},
		"keyword as a value":  {"machine other login machine password cache.example\n", ours + "machine other login machine password cache.example\n"},
		"quoted value":        {"machine other login a password \"x machine cache.example \\\" y\"\n", ours + "machine other login a password \"x machine cache.example \\\" y\"\n"},
		"dangling keyword":    {"machine", ours + "machine"},
	} {
		t.Run(name, func(t *testing.T) {
			isolateEnv(t)
			if tc.before != "" {
				if err := os.WriteFile(netrcPath(), []byte(tc.before), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := updateNetrc(server, "tok"); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(netrcPath())
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tc.after {
					t.Fatalf("netrc =\n%q, want\n%q", got, tc.after)
				}
			}
			fi, err := os.Stat(netrcPath())
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != secretFileMode {
				t.Fatalf("mode = %v", fi.Mode().Perm())
			}
			if !hasNetrcMachine(tc.after, "cache.example") || hasNetrcMachine(tc.after, "nobody") {
				t.Fatal("hasNetrcMachine disagrees with what was written")
			}
		})
	}
}

func TestUpdateNetrcRefusesWhatItCannotExpress(t *testing.T) {
	isolateEnv(t)
	for _, tc := range [][2]string{{"https://h", "tok\nmachine evil"}, {"no-scheme", "tok"}} {
		if err := updateNetrc(tc[0], tc[1]); err == nil {
			t.Errorf("updateNetrc(%q, %q) succeeded", tc[0], tc[1])
		}
	}
	if _, err := os.Stat(netrcPath()); err == nil {
		t.Error("a refused update wrote the file")
	}
}

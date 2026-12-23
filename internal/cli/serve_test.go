//go:build !noserver

package cli

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/xilo/internal/store"
)

func TestBootstrapAdmin(t *testing.T) {
	isolateEnv(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "xilo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// empty password -> no-op
	if err := bootstrapAdmin(db, "", false); err != nil {
		t.Fatal(err)
	}
	if db.UsersExist() {
		t.Fatal("admin created from empty password")
	}

	for _, refused := range []string{"short", strings.Repeat("a", 73), publishedPassword} {
		if err := bootstrapAdmin(db, refused, false); err == nil || db.UsersExist() {
			t.Fatalf("password %q accepted (err = %v)", refused, err)
		}
	}

	if err := bootstrapAdmin(db, "hunter2hunter2", false); err != nil {
		t.Fatal(err)
	}
	if !db.UsersExist() {
		t.Fatal("admin not created")
	}
	u1, err := db.GetUserByName("admin")
	if err != nil {
		t.Fatal(err)
	}
	hash1 := u1.PassHash

	// second bootstrap with a different password must not overwrite
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	if err := bootstrapAdmin(db, "another-one", false); err != nil {
		t.Fatal(err)
	}
	if got := logged.String(); !strings.Contains(got, "ignoring the configured admin password") || strings.Contains(got, "another-one") {
		t.Fatalf("logged %q", got)
	}
	u2, _ := db.GetUserByName("admin")
	hash2 := u2.PassHash
	if hash1 != hash2 {
		t.Fatal("existing admin credential overwritten")
	}
}

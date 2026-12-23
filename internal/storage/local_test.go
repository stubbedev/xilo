package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalKeysStayInsideTheRoot(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "thesis.txt")
	if err := os.WriteFile(victim, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := NewLocal(filepath.Join(dir, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, key := range []string{"../thesis.txt", "chunk/../../thesis.txt", victim, ""} {
		for op, run := range map[string]func() error{
			"put":         func() error { return l.Put(ctx, key, strings.NewReader("theirs")) },
			"get":         func() error { _, err := l.Get(ctx, key); return err },
			"open":        func() error { _, err := l.Open(key); return err },
			"has":         func() error { _, err := l.Has(ctx, key); return err },
			"delete":      func() error { return l.Delete(ctx, key) },
			"delete many": func() error { return l.DeleteMany(ctx, []string{key}) },
		} {
			if err := run(); err == nil || !strings.Contains(err.Error(), "leaves the storage root") {
				t.Errorf("%s %q: err = %v", op, key, err)
			}
		}
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "mine" {
		t.Fatalf("file outside the root: %q, %v", got, err)
	}
}

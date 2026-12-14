//go:build linux || darwin

package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/push"
	"github.com/stubbedev/xilo/internal/testenv"
)

func addToStore(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "queued")
	if err := os.WriteFile(src, fmt.Appendf(nil, "%s %d", t.Name(), time.Now().UnixNano()), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("nix-store", "--add", src).Output()
	if err != nil {
		t.Fatalf("nix-store --add %s: %v", src, err)
	}
	return strings.TrimSpace(string(out))
}

func rootsOf(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("nix-store", "--query", "--roots", path).Output()
	if err != nil {
		t.Fatalf("nix-store --query --roots %s: %v", path, err)
	}
	return string(out)
}

func TestWatchKeepsAQueuedPathAliveThroughAGarbageCollection(t *testing.T) {
	if _, err := exec.LookPath("nix-store"); err != nil {
		testenv.Need(t, "nix-store on PATH", err.Error())
	}
	t.Setenv("XILO_CACHE_DIR", t.TempDir())
	queued := addToStore(t)
	failed := filepath.Join(filepath.Dir(queued), strings.Repeat("0", 32)+"-a-build-that-failed")

	roots, err := push.NewGCRoots()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := roots.Close(); err != nil {
			t.Error(err)
		}
	}()

	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newFakeWatcher()
	started, release := make(chan []string, 1), make(chan struct{})
	var pushed []string
	pushFn := func(_ context.Context, batch []string) error {
		started <- batch
		<-release
		for _, path := range batch {
			if _, err := os.Lstat(path); err != nil {
				return fmt.Errorf("push %s: %w", path, err)
			}
		}
		pushed = append(pushed, batch...)
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- testWatch(w.watch, roots, pushFn).run(stop, context.Background()) }()

	add := (<-w.ready).valid
	add(failed)
	add(queued)
	if batch := <-started; !slices.Equal(batch, []string{queued}) {
		t.Fatalf("pushing %v, want only the valid queued path %s", batch, queued)
	}
	if roots := rootsOf(t, queued); !strings.Contains(roots, os.Getenv("XILO_CACHE_DIR")) {
		t.Fatalf("%s not rooted by the watcher while it was queued:\n%s", queued, roots)
	}
	if out, err := exec.Command("nix-store", "--delete", queued).CombinedOutput(); err == nil {
		t.Fatalf("garbage collecting %s while it was queued deleted it:\n%s", queued, out)
	}
	if out, err := exec.Command("nix-store", "--check-validity", queued).CombinedOutput(); err != nil {
		t.Fatalf("%s gone after a garbage collection while it was queued: %v: %s", queued, err, out)
	}
	cancel()
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("watch: %v", err)
	}
	if !slices.Equal(pushed, []string{queued}) {
		t.Fatalf("pushed %v, want %s", pushed, queued)
	}
	if roots := rootsOf(t, queued); strings.Contains(roots, os.Getenv("XILO_CACHE_DIR")) {
		t.Fatalf("%s still rooted by the watcher after it was pushed:\n%s", queued, roots)
	}
}

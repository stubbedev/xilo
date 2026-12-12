package push

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func staleWatchDir(t *testing.T, parent, name string, withLock bool) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nix/store/"+testStoreHash+"-left-behind", filepath.Join(dir, "1")); err != nil {
		t.Fatal(err)
	}
	if withLock {
		if err := os.WriteFile(filepath.Join(dir, watchLockName), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func TestNewGCRootsReclaimsDeadWatchersAndSparesLiveOnes(t *testing.T) {
	parent := filepath.Join(isolateState(t), "gcroots")

	live, err := NewGCRoots()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := live.Close(); err != nil {
			t.Error(err)
		}
	}()
	killed := staleWatchDir(t, parent, watchDirPrefix+"killed", true)
	unlocked := staleWatchDir(t, parent, watchDirPrefix+"unlocked", false)
	unrelated := staleWatchDir(t, parent, "not-a-watcher", false)

	fresh, err := NewGCRoots()
	if err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{killed, unlocked} {
		if exists(t, dir) {
			t.Errorf("gc roots of the dead watcher in %s survived a new watcher's startup", dir)
		}
	}
	for _, dir := range []string{live.dir, unrelated, fresh.dir} {
		if !exists(t, dir) {
			t.Errorf("%s was removed by a new watcher's startup", dir)
		}
	}

	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	if exists(t, fresh.dir) {
		t.Fatalf("%s survived Close", fresh.dir)
	}
	again, err := NewGCRoots()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := again.Close(); err != nil {
			t.Error(err)
		}
	}()
	if !exists(t, live.dir) {
		t.Fatalf("live watcher's %s removed after another watcher closed", live.dir)
	}
}

func TestGCRootsCloseReleasesTheWatcherLock(t *testing.T) {
	isolateState(t)
	roots, err := NewGCRoots()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(roots.dir, watchLockName)
	probe, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("locking %s of an open GCRoots: %v, want it held", path, err)
	}
	if err := roots.Close(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("locking %s after Close: %v, want it released", path, err)
	}
}

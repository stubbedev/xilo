package push

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const (
	watchDirPrefix = "watch-"
	watchLockName  = "lock"
	parentLockName = ".lock"
)

type GCRoots struct {
	dir   string
	lock  *os.File
	mu    sync.Mutex
	next  int
	links map[string]string
}

func NewGCRoots() (roots *GCRoots, err error) {
	state := stateDir()
	if state == "" {
		return nil, errors.New("no user cache directory for the store watcher's gc roots")
	}
	parent := filepath.Join(state, "gcroots")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, fmt.Errorf("create gc root directory %s: %w", parent, err)
	}
	guard, err := lockFile(filepath.Join(parent, parentLockName), syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer func() {
		cerr := guard.Close()
		if cerr == nil {
			return
		}
		err = errors.Join(err, fmt.Errorf("release the gc root directory lock in %s: %w", parent, cerr))
		if roots != nil {
			err = errors.Join(err, roots.Close())
			roots = nil
		}
	}()
	if err := reclaimStale(parent); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, watchDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("create gc root directory under %s: %w", parent, err)
	}
	lock, err := lockFile(filepath.Join(dir, watchLockName), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return &GCRoots{dir: dir, lock: lock, links: map[string]string{}}, nil
}

func lockFile(path string, how int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		return nil, errors.Join(fmt.Errorf("lock %s: %w", path, err), f.Close())
	}
	return f, nil
}

func reclaimStale(parent string) error {
	dirs, err := filepath.Glob(filepath.Join(parent, watchDirPrefix+"*"))
	if err != nil {
		return fmt.Errorf("list store watcher gc root directories in %s: %w", parent, err)
	}
	for _, dir := range dirs {
		live, err := watcherAlive(dir)
		if err != nil {
			return err
		}
		if live {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove the gc roots of a dead store watcher in %s: %w", dir, err)
		}
	}
	return nil
}

func watcherAlive(dir string) (live bool, err error) {
	path := filepath.Join(dir, watchLockName)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open store watcher lock %s: %w", path, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close store watcher lock %s: %w", path, cerr))
		}
	}()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("probe store watcher lock %s: %w", path, err)
	}
	return false, nil
}

func (r *GCRoots) Hold(ctx context.Context, paths []string) (held []string, invalid int, err error) {
	r.mu.Lock()
	fresh := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, ok := r.links[p]; !ok {
			fresh = append(fresh, p)
		}
	}
	r.next++
	base := filepath.Join(r.dir, strconv.Itoa(r.next))
	r.mu.Unlock()

	valid, err := validPaths(ctx, fresh)
	if err != nil {
		return nil, 0, err
	}
	invalid = len(fresh) - len(valid)
	if len(valid) == 0 {
		return nil, invalid, nil
	}
	args := append([]string{"--realise", "--indirect", "--add-root", base}, valid...)
	out, err := exec.CommandContext(ctx, "nix-store", args...).Output()
	if err != nil {
		return nil, invalid, fmt.Errorf("hold gc roots for %d store paths under %s: nix-store --realise: %w", len(valid), r.dir, cmdErr(err))
	}
	links := strings.Fields(string(out))
	if len(links) != len(valid) {
		return nil, invalid, fmt.Errorf("hold gc roots for %d store paths under %s: nix-store printed %d roots: %q", len(valid), r.dir, len(links), out)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, p := range valid {
		r.links[p] = links[i]
	}
	return valid, invalid, nil
}

func (r *GCRoots) Release(paths []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for _, p := range paths {
		link, ok := r.links[p]
		if !ok {
			continue
		}
		delete(r.links, p)
		if err := os.Remove(link); err != nil {
			errs = append(errs, fmt.Errorf("release the gc root of %s: %w", p, err))
		}
	}
	return errors.Join(errs...)
}

func (r *GCRoots) Close() error {
	var errs []error
	if err := os.RemoveAll(r.dir); err != nil {
		errs = append(errs, fmt.Errorf("remove the store watcher's gc roots in %s: %w", r.dir, err))
	}
	if err := r.lock.Close(); err != nil {
		errs = append(errs, fmt.Errorf("release the store watcher's lock in %s: %w", r.dir, err))
	}
	return errors.Join(errs...)
}

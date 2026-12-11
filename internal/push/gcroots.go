package push

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

type GCRoots struct {
	dir   string
	mu    sync.Mutex
	next  int
	links map[string]string
}

func NewGCRoots() (*GCRoots, error) {
	state := stateDir()
	if state == "" {
		return nil, errors.New("no user cache directory for the store watcher's gc roots")
	}
	parent := filepath.Join(state, "gcroots")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, fmt.Errorf("create gc root directory %s: %w", parent, err)
	}
	dir, err := os.MkdirTemp(parent, "watch-")
	if err != nil {
		return nil, fmt.Errorf("create gc root directory under %s: %w", parent, err)
	}
	return &GCRoots{dir: dir, links: map[string]string{}}, nil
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
	if err := os.RemoveAll(r.dir); err != nil {
		return fmt.Errorf("remove the store watcher's gc roots in %s: %w", r.dir, err)
	}
	return nil
}

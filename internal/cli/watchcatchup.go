//go:build linux || darwin

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/stubbedev/xilo/internal/push"
)

const catchUpSlack = 10 * time.Minute

type checkpoint interface {
	load() (before time.Time, ok bool, err error)
	save(before time.Time) error
}

const checkpointDir = "watch"

type checkpointFile string

func openCheckpoint(server, cache, storeDir string) (checkpointFile, error) {
	state := push.StateDir()
	if state == "" {
		return "", errors.New("no user cache directory for the store watcher's catch-up checkpoint")
	}
	dir := filepath.Join(state, checkpointDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create the catch-up checkpoint directory %s: %w", dir, err)
	}
	return checkpointFile(filepath.Join(dir, push.StateKey(server, cache, storeDir))), nil
}

func (f checkpointFile) load() (time.Time, bool, error) {
	data, err := os.ReadFile(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read the catch-up checkpoint %s: %w", f, err)
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse the catch-up checkpoint %s: %w", f, err)
	}
	return t, true, nil
}

func (f checkpointFile) save(before time.Time) error {
	if err := push.WriteFileAtomic(string(f), []byte(before.UTC().Format(time.RFC3339Nano)+"\n")); err != nil {
		return fmt.Errorf("save the catch-up checkpoint: %w", err)
	}
	return nil
}

type storeEntry struct {
	path    string
	changed time.Time
}

type storeListing struct {
	entries []storeEntry
	locked  map[string]struct{}
}

func (l storeListing) changedAfter(since time.Time) []string {
	var paths []string
	for _, e := range l.entries {
		if _, building := l.locked[e.path]; building || !e.changed.After(since) {
			continue
		}
		paths = append(paths, e.path)
	}
	return paths
}

type catchUp struct {
	storeDir   string
	checkpoint checkpoint
	list       func(storeDir string) (storeListing, error)
	now        func() time.Time
	log        io.Writer
}

func (c catchUp) resume(report func(path string)) (time.Time, error) {
	since, ok, err := c.checkpoint.load()
	if err != nil {
		return time.Time{}, err
	}
	before := c.now()
	if !ok {
		fmt.Fprintf(c.log, "xilo watch: first catch-up run for %s: pushing only what is built from now on\n", c.storeDir)
		return before, nil
	}
	listing, err := c.list(c.storeDir)
	if err != nil {
		return time.Time{}, fmt.Errorf("catch up on %s since %s: %w", c.storeDir, since.UTC().Format(time.RFC3339), err)
	}
	paths := listing.changedAfter(since.Add(-catchUpSlack))
	fmt.Fprintf(c.log, "xilo watch: catching up on %d store paths registered since %s\n", len(paths), since.UTC().Format(time.RFC3339))
	for _, path := range paths {
		report(path)
	}
	return before, nil
}

func (c catchUp) save(before time.Time) error { return c.checkpoint.save(before) }

func listStore(storeDir string) (storeListing, error) {
	lister, err := openStoreLister(storeDir)
	if err != nil {
		return storeListing{}, err
	}
	defer lister.close()
	listing := storeListing{locked: map[string]struct{}{}}
	err = lister.each(func(name []byte) error {
		if base, ok := bytes.CutSuffix(name, []byte(lockSuffix)); ok {
			if path, ok := storePath(storeDir, string(base)); ok {
				listing.locked[path] = struct{}{}
			}
			return nil
		}
		base := string(name)
		path, ok := storePath(storeDir, base)
		if !ok {
			return nil
		}
		changed, ok, err := lister.changed(base)
		if err != nil || !ok {
			return err
		}
		listing.entries = append(listing.entries, storeEntry{path: path, changed: changed})
		return nil
	})
	return listing, err
}

func (l *storeLister) changed(name string) (time.Time, bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(l.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("stat %s/%s: %w", l.dir, name, err)
	}
	return time.Unix(st.Ctim.Unix()).UTC(), true, nil
}

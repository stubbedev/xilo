package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWatchStoreRescansWhatAnInotifyOverflowDropped(t *testing.T) {
	raw, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	if err != nil {
		t.Fatal(err)
	}
	queueLimit, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse max_queued_events %q: %v", raw, err)
	}

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	reported := map[string]bool{}
	first := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	onValid := func(p string) {
		once.Do(func() {
			close(first)
			<-release
		})
		mu.Lock()
		reported[filepath.Base(p)] = true
		mu.Unlock()
	}
	done := make(chan error, 1)
	go func() {
		done <- watchStore(ctx, dir, storeEvents{valid: onValid, watching: func() {}, through: func(time.Time) {}})
	}()

	deadline := time.After(5 * time.Second)
	for i := 0; ; i++ {
		realise(t, dir, storeName(fmt.Sprintf("warm-%d", i)))
		select {
		case <-first:
		case <-deadline:
			t.Fatal("no watch event within 5s")
		case <-time.After(20 * time.Millisecond):
			continue
		}
		break
	}

	const eventsPerRename = 2
	here, there := filepath.Join(dir, "here"), filepath.Join(dir, "there")
	if err := os.WriteFile(here, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range queueLimit/eventsPerRename + 64 {
		if err := os.Rename(here, there); err != nil {
			t.Fatal(err)
		}
		here, there = there, here
	}
	names := make([]string, 256)
	for i := range names {
		names[i] = storeName(fmt.Sprintf("burst-%d", i))
		realise(t, dir, names[i])
	}
	close(release)

	missing := func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		count := 0
		example := ""
		for _, name := range names {
			if !reported[name] {
				if example == "" {
					example = name
				}
				count++
			}
		}
		return count, example
	}
	for wait := time.After(30 * time.Second); ; {
		if count, _ := missing(); count == 0 {
			break
		}
		select {
		case <-wait:
			count, example := missing()
			select {
			case err := <-done:
				t.Fatalf("watchStore returned %v; %d of %d paths never reported", err, count, len(names))
			default:
			}
			t.Fatalf("%d of %d paths never reported after the queue overflowed, e.g. %s", count, len(names), example)
		case <-time.After(50 * time.Millisecond):
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watchStore returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watchStore did not return after cancel")
	}
}

package server

import (
	"log"
	"sync"
	"time"
)

const (
	touchInterval = int64(time.Hour / time.Second)
	touchFlush    = time.Second
)

type touchStore interface {
	TouchPaths(cacheID int64, storeHashes []string, now, minAge int64) error
}

// touchKey holds the hash inline rather than as a string, so the maps of a busy
// cache contain no pointers and the garbage collector never walks them.
type touchKey struct {
	cacheID   int64
	storeHash [32]byte
}

// touchLog bumps the LRU stamp of served paths, each at most hourly, and writes
// the bumps of a second in one go: every commit invalidates what the pull path
// remembers, so a write per path would empty it all through a cold pull.
//
// What was bumped is remembered in two generations of an hour each, so the log
// holds the paths of the last two hours and not every path ever served.
type touchLog struct {
	db       touchStore
	mu       sync.Mutex
	started  int64
	current  map[touchKey]int64
	previous map[touchKey]int64
	pending  map[int64][]string
	timer    *time.Timer
	closed   bool
	timers   sync.WaitGroup
	flushing sync.Mutex
}

func newTouchLog(db touchStore) *touchLog {
	return &touchLog{db: db, current: map[touchKey]int64{}, pending: map[int64][]string{}}
}

// touch records that a path was served at now. storeHash is a valid store hash.
// A closed log records nothing: the store it writes to is going away.
func (l *touchLog) touch(cacheID int64, storeHash string, now int64) {
	key := touchKey{cacheID: cacheID}
	copy(key.storeHash[:], storeHash)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	if age := now - l.started; age >= touchInterval {
		l.previous = l.current
		if age >= 2*touchInterval {
			l.previous = nil
		}
		l.current, l.started = map[touchKey]int64{}, now
	}
	last, seen := l.current[key]
	if !seen {
		last, seen = l.previous[key]
	}
	if seen && now-last < touchInterval {
		return
	}
	l.current[key] = now
	l.pending[cacheID] = append(l.pending[cacheID], storeHash)
	if l.timer == nil {
		l.timers.Add(1)
		l.timer = time.AfterFunc(touchFlush, l.flushArmed)
	}
}

func (l *touchLog) flushArmed() {
	defer l.timers.Done()
	l.mu.Lock()
	l.timer = nil
	l.mu.Unlock()
	l.flush()
}

// flush writes the pending bumps and returns once they, and those another flush
// was already writing, are in the database.
func (l *touchLog) flush() {
	l.flushing.Lock()
	defer l.flushing.Unlock()
	l.mu.Lock()
	pending := l.pending
	l.pending = map[int64][]string{}
	l.mu.Unlock()
	now := timeNow()
	for cacheID, hashes := range pending {
		if err := l.db.TouchPaths(cacheID, hashes, now, touchInterval); err != nil {
			log.Printf("record pulls of cache %d: %v", cacheID, err)
		}
	}
}

// close stops the armed flush, waits out one already running and writes what
// is pending. Nothing reaches the store after it returns.
func (l *touchLog) close() {
	l.mu.Lock()
	l.closed = true
	if l.timer != nil && l.timer.Stop() {
		l.timers.Done()
	}
	l.timer = nil
	l.mu.Unlock()
	l.timers.Wait()
	l.flush()
}

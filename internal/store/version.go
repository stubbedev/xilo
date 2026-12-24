package store

import (
	"errors"
	"fmt"

	memory "github.com/stubbedev/memory-go"
)

const (
	walIndexWordSize = 4
	walIndexFormat   = 3007000
)

type Version [12]uint32

func (db *DB) Version() (Version, bool) {
	if db.wal == nil {
		return Version{}, false
	}
	db.closing.RLock()
	defer db.closing.RUnlock()
	if db.closed {
		return Version{}, false
	}
	return db.wal.version(), true
}

type walIndex struct{ file *memory.ConstFile }

func openWALIndex(dbPath string) (*walIndex, error) {
	path := dbPath + shmSuffix
	file, err := memory.OpenConstFilePrefix(path, walIndexWordSize*len(Version{}))
	if err != nil {
		return nil, fmt.Errorf("map wal-index: %w", err)
	}
	if got := file.LoadUint32(0); got != walIndexFormat {
		return nil, errors.Join(fmt.Errorf("wal-index %s has format %d, want %d", path, got, walIndexFormat), file.Close())
	}
	return &walIndex{file: file}, nil
}

func (w *walIndex) version() Version {
	var v Version
	for i := range v {
		v[i] = w.file.LoadUint32(walIndexWordSize * i)
	}
	return v
}

func (w *walIndex) Close() error { return w.file.Close() }

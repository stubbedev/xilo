package store

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenKeepsSQLitesLockOnTheWALIndex(t *testing.T) {
	const deadManSwitch = 128
	path := filepath.Join(t.TempDir(), "xilo.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	shm, err := os.OpenFile(path+shmSuffix, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	locked := func() bool {
		probe := unix.Flock_t{Type: unix.F_WRLCK, Start: deadManSwitch, Len: 1}
		if err := unix.FcntlFlock(shm.Fd(), unix.F_OFD_GETLK, &probe); err != nil {
			t.Fatal(err)
		}
		return probe.Type != unix.F_UNLCK
	}
	if !locked() {
		t.Error("the process holds no lock on the WAL index, so another one opening the database resets it")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if locked() {
		t.Error("the lock outlived Close")
	}
	if err := shm.Close(); err != nil {
		t.Fatal(err)
	}
}

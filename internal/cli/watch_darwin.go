package cli

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"
)

const (
	eventsOpenFlags = syscall.O_EVTONLY

	direntIno    = unsafe.Offsetof(syscall.Dirent{}.Ino)
	direntNamlen = unsafe.Offsetof(syscall.Dirent{}.Namlen)
	direntMax    = int(unsafe.Sizeof(syscall.Dirent{}))
)

func direntNameLen(rec []byte) int {
	return int(binary.NativeEndian.Uint16(rec[direntNamlen:]))
}

func (l *storeLister) each(fn func(name []byte) error) error {
	for {
		if err := l.rewind(); err != nil {
			return err
		}
		var base uintptr
		n, err := syscall.Getdirentries(l.fd, l.buf, &base)
		if err != nil {
			return fmt.Errorf("list %s: %w", l.dir, err)
		}
		if len(l.buf)-n >= direntMax {
			return l.entries(l.buf[:n], fn)
		}
		l.buf = make([]byte, 2*len(l.buf))
	}
}

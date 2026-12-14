//go:build linux || freebsd

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"syscall"
)

func direntNameLen(rec []byte) int {
	return bytes.IndexByte(rec[direntName:], 0)
}

func (l *storeLister) each(fn func(name []byte) error) error {
	if err := l.rewind(); err != nil {
		return err
	}
	for {
		n, err := syscall.ReadDirent(l.fd, l.buf)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("list %s: %w", l.dir, err)
		}
		if n == 0 {
			return nil
		}
		if err := l.entries(l.buf[:n], fn); err != nil {
			return err
		}
	}
}

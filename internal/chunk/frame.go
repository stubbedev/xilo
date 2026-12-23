package chunk

import (
	"crypto/sha256"
	"errors"

	"github.com/klauspost/compress/zstd"
)

var errNotOneFrame = errors.New("not exactly one zstd frame")

const (
	blockHeaderSize = 3
	checksumSize    = 4
	blockTypeRLE    = 1
)

// ValidHash reports whether s is a chunk's name: its sha256 in lowercase hex.
func ValidHash(s string) bool {
	if len(s) != 2*sha256.Size {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CheckFrame reports whether b is one ordinary zstd frame, nothing before or
// after it, no larger than compressing rawSize bytes can make it. Decoding alone
// accepts skippable frames and empty blocks, which would let a small chunk carry
// any amount of stored data.
func CheckFrame(b []byte, rawSize int) error {
	if len(b) > maxFrameSize(rawSize) {
		return errors.New("zstd frame larger than its content can need")
	}
	var h zstd.Header
	if err := h.Decode(b); err != nil {
		return err
	}
	if h.Skippable {
		return errNotOneFrame
	}
	rest := b[h.HeaderSize:]
	for last := false; !last; {
		if len(rest) < blockHeaderSize {
			return errNotOneFrame
		}
		block := uint32(rest[0]) | uint32(rest[1])<<8 | uint32(rest[2])<<16
		last = block&1 != 0
		size := int(block >> 3)
		if block>>1&3 == blockTypeRLE {
			size = 1
		}
		if len(rest)-blockHeaderSize < size {
			return errNotOneFrame
		}
		rest = rest[blockHeaderSize+size:]
	}
	if h.HasCheckSum {
		if len(rest) < checksumSize {
			return errNotOneFrame
		}
		rest = rest[checksumSize:]
	}
	if len(rest) != 0 {
		return errNotOneFrame
	}
	return nil
}

// maxFrameSize is a little above zstd's own worst case, so any encoder's output
// for incompressible data passes.
func maxFrameSize(rawSize int) int { return rawSize + rawSize>>7 + 1024 }

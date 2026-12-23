package chunk

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func skippable(payload int) []byte {
	b := binary.LittleEndian.AppendUint32([]byte{0x50, 0x2a, 0x4d, 0x18}, uint32(payload))
	return append(b, make([]byte, payload)...)
}

func TestCheckFrameAcceptsEveryEncoder(t *testing.T) {
	random := make([]byte, 300_000)
	for i := range random {
		random[i] = byte(rand.Uint32())
	}
	contents := map[string][]byte{
		"empty": {}, "one byte": {1}, "zeros": make([]byte, 1<<20), "random": random,
		"text": []byte(strings.Repeat("the quick brown fox ", 5000)),
	}
	for _, level := range []zstd.EncoderLevel{zstd.SpeedFastest, zstd.SpeedDefault, zstd.SpeedBetterCompression, zstd.SpeedBestCompression} {
		for _, crc := range []bool{true, false} {
			enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(level), zstd.WithEncoderCRC(crc), zstd.WithZeroFrames(true))
			if err != nil {
				t.Fatal(err)
			}
			for name, raw := range contents {
				if err := CheckFrame(enc.EncodeAll(raw, nil), len(raw)); err != nil {
					t.Errorf("%s at %s, crc %t: %v", name, level, crc, err)
				}
			}
		}
	}
}

func TestCheckFrameRefusesPadding(t *testing.T) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := bytes.Repeat([]byte("a"), 100_000)
	frame := enc.EncodeAll(raw, nil)
	var h zstd.Header
	if err := h.Decode(frame); err != nil {
		t.Fatal(err)
	}
	emptyBlocks := slices.Concat(frame[:h.HeaderSize], make([]byte, 3*len(raw)), frame[h.HeaderSize:])
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := dec.DecodeAll(emptyBlocks, nil); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("the padded frame must decode to the content: %v", err)
	}
	blockInSkippable := skippable(3)
	blockInSkippable[len(blockInSkippable)-3] = 1
	for name, b := range map[string][]byte{
		"nothing":               nil,
		"skippable frame first": append(skippable(64), frame...),
		"skippable frame last":  append(append([]byte{}, frame...), skippable(64)...),
		"only a skippable":      skippable(64),
		"two frames":            append(append([]byte{}, frame...), frame...),
		"trailing byte":         append(append([]byte{}, frame...), 0),
		"cut in the checksum":   frame[:len(frame)-1],
		"cut in the block":      frame[:len(frame)-5],
		"empty blocks":          emptyBlocks,
		"block in a skippable":  blockInSkippable,
	} {
		if CheckFrame(b, len(raw)) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func FuzzCheckFrame(f *testing.F) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		f.Fatal(err)
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(1<<20))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(enc.EncodeAll([]byte("hello"), nil))
	f.Add(skippable(3))
	f.Fuzz(func(t *testing.T, b []byte) {
		raw, err := dec.DecodeAll(b, nil)
		if err != nil {
			raw = nil
		}
		if CheckFrame(b, len(raw)) == nil && err == nil && len(b) > maxFrameSize(len(raw)) {
			t.Fatalf("%d byte frame accepted for %d bytes", len(b), len(raw))
		}
	})
}

func TestValidHash(t *testing.T) {
	for s, want := range map[string]bool{
		strings.Repeat("0a", 32): true, strings.Repeat("0A", 32): false, strings.Repeat("0g", 32): false,
		strings.Repeat("0a", 31): false, strings.Repeat("0a", 33): false, "": false,
	} {
		if ValidHash(s) != want {
			t.Errorf("ValidHash(%q) = %t", s, !want)
		}
	}
}

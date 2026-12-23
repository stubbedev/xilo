package store

import "testing"

// A re-upload of an existing chunk replaces the bytes at the key, so the row
// must carry the new frame's sizes: the zstd transfer path sums csize into its
// Content-Length, and a stale number truncates or overruns every NAR download.
func TestPutChunkReuploadTakesTheNewSizes(t *testing.T) {
	db := openTest(t)
	if err := db.PutChunk(DefaultStorage, "h", 100, 40, "chunk/h", 100); err != nil {
		t.Fatal(err)
	}
	if err := db.PutChunk(DefaultStorage, "h", 100, 55, "chunk/h", 200); err != nil {
		t.Fatal(err)
	}
	all, err := db.AllChunks("default")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("got %d chunk rows, want 1", len(all))
	}
	if c := all[0]; c.Size != 100 || c.CSize != 55 || c.Created != 200 {
		t.Fatalf("re-upload left %+v, want size=100 csize=55 created=200", c)
	}
}

// chunkRowsBack is what keeps the sweep from deleting the blob of a chunk a
// pusher re-uploaded after the sweep's row delete. Only rows in the same
// backend count.
func TestChunkRowsBack(t *testing.T) {
	db := openTest(t)
	if err := db.PutChunk(DefaultStorage, "a", 1, 1, "chunk/a", 1); err != nil {
		t.Fatal(err)
	}
	if err := db.PutChunk("other", "b", 1, 1, "chunk/b", 1); err != nil {
		t.Fatal(err)
	}
	back, err := db.chunkRowsBack("default", []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if !back["a"] {
		t.Error("chunk re-uploaded into the swept backend not reported back")
	}
	if back["b"] {
		t.Error("a row in another backend counted as present")
	}
	if back["c"] {
		t.Error("absent chunk reported back")
	}
}

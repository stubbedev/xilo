package server

import (
	"net/http"
	"testing"
)

// TestNarFailsClosedOnMissingChunkRow pins the guarantee attic lacks
// (attic#349): a NAR whose chunk metadata is gone must never come back as a
// successful response. A missing row resolves before the first byte, so the
// client gets a clean 404 and rebuilds the path. The other half — a row whose
// bytes are gone — is TestNarIsAMissWhenChunkDataIsGone.
func TestNarFailsClosedOnMissingChunkRow(t *testing.T) {
	_, db, ts := newTestServer(t, true)
	data := []byte("some nar bytes that will go missing")
	chunkHash, _, _ := fakeNar(data)
	if _, err := db.CreateCache("default", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	pushFake(t, ts, "c", h32, data, "")
	if err := db.DeleteChunkRows("default", []string{chunkHash}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(ts.URL + "/c/default/c/nar/" + h32 + ".nar")
	if err != nil {
		t.Fatalf("row-missing GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing chunk row served %d, want 404", resp.StatusCode)
	}
}

package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// loseBlob deletes a chunk's bytes while leaving its row behind, which is the
// state a sweep that raced the row, a damaged disk or an operator leaves.
func loseBlob(t *testing.T, s *Server, chunkHash string) {
	t.Helper()
	blob := filepath.Join(s.cfg.Storage.Local.Root, filepath.FromSlash(storage.ChunkKey(chunkHash)))
	if err := os.Remove(blob); err != nil {
		t.Fatalf("remove blob: %v", err)
	}
}

func blobExists(s *Server, chunkHash string) bool {
	_, err := os.Stat(filepath.Join(s.cfg.Storage.Local.Root, filepath.FromSlash(storage.ChunkKey(chunkHash))))
	return err == nil
}

// pathReq builds the put-path body a pusher sends for one single-chunk NAR.
func pathReq(storeHash string, data []byte) api.PathReq {
	chunkHash, narHash, narSize := fakeNar(data)
	return api.PathReq{
		StorePath: "/nix/store/" + storeHash + "-pkg",
		NarHash:   narHash,
		NarSize:   narSize,
		Chunks:    []string{chunkHash},
	}
}

// A NAR whose chunk data is gone must be answered as a miss before the first
// byte, never as a 200 carrying the full Content-Length that stops mid-stream:
// a truncated immutable response is cached by every proxy in front of the cache
// and reported by nix as a hard error instead of a substitutable miss.
func TestNarIsAMissWhenChunkDataIsGone(t *testing.T) {
	s, db, ts := newTestServer(t, true)
	data := bytes.Repeat([]byte("nar-bytes "), 512)
	chunkHash, _, _ := fakeNar(data)
	if _, err := db.CreateCache("default", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	pushFake(t, ts, "c", h32, data, "")
	loseBlob(t, s, chunkHash)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req, _ := http.NewRequest(method, ts.URL+"/c/default/c/nar/"+h32+".nar", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s served %d for a path whose bytes are gone, want 404", method, resp.StatusCode)
		}
		if cc := resp.Header.Get(api.HeaderCacheControl); cc != "" {
			t.Fatalf("%s answered a miss with Cache-Control %q", method, cc)
		}
		if len(body) >= len(data) {
			t.Fatalf("%s: 404 carried %d bytes, the NAR is %d", method, len(body), len(data))
		}
	}

	// The path row went with it, so the narinfo is a miss too and clients stop
	// trying. A pusher repairs it by re-uploading the chunk and re-registering
	// the path.
	if resp, err := http.Get(ts.URL + "/c/default/c/" + h32 + ".narinfo"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("an unservable path still advertises a narinfo: %d", resp.StatusCode)
		}
	}
	if r := put(t, ts, "/c/default/c/api/chunk/"+chunkHash, data, ""); r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("re-upload chunk: %d %s", r.StatusCode, b)
	}
	if !blobExists(s, chunkHash) {
		t.Fatal("re-uploaded chunk left no blob")
	}
	body, _ := json.Marshal(pathReq(h32, data))
	if r := put(t, ts, api.Link(api.RoutePath, "default", "c"), body, ""); r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("re-register path: %d %s", r.StatusCode, b)
	}
	if got := getNar(t, ts, "/c/default/c/nar/"+h32+".nar", ""); !bytes.Equal(got, data) {
		t.Fatalf("repaired NAR mismatch: %d vs %d bytes", len(got), len(data))
	}
}

// put-chunk's dedup shortcut answers "have it" from the row alone, so a chunk
// whose blob went missing was never stored again and the row lived forever.
func TestPutChunkRewritesALostBlob(t *testing.T) {
	s, db, ts := newTestServer(t, true)
	data := []byte("chunk bytes that went missing")
	chunkHash, _, _ := fakeNar(data)
	if _, err := db.CreateCache("default", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	pushFake(t, ts, "c", h32, data, "")
	loseBlob(t, s, chunkHash)

	if r := put(t, ts, "/c/default/c/api/chunk/"+chunkHash, data, ""); r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("put chunk: %d %s", r.StatusCode, b)
	}
	if !blobExists(s, chunkHash) {
		t.Fatal("a chunk whose blob was gone was deduped away instead of stored")
	}
	if got := getNar(t, ts, "/c/default/c/nar/"+h32+".nar", ""); !bytes.Equal(got, data) {
		t.Fatalf("NAR mismatch after repair: %d vs %d bytes", len(got), len(data))
	}
}

// A push that finds a referenced chunk without bytes used to answer 400 and
// change nothing, which left the pusher told by get-missing-chunks that the
// chunk was present and the path registered forever. It now drops the rows it
// cannot serve, the broken path row with them, and answers 409 + the hashes so
// the client's existing retry re-uploads them.
func TestPutPathDropsChunksTheStoreLost(t *testing.T) {
	s, db, ts := newTestServer(t, true)
	data := []byte("nar whose chunk data was lost")
	chunkHash, _, _ := fakeNar(data)
	if _, err := db.CreateCache("default", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	pushFake(t, ts, "c", h32, data, "")
	loseBlob(t, s, chunkHash)

	body, _ := json.Marshal(pathReq(h32, data))
	r := put(t, ts, api.Link(api.RoutePath, "default", "c"), body, "")
	if r.StatusCode != http.StatusConflict {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("put path with lost chunks: %d %s, want 409", r.StatusCode, b)
	}
	var resp api.MissingResp
	if err := json.NewDecoder(r.Body).Decode(&resp); err != nil {
		t.Fatalf("decode 409 body: %v", err)
	}
	r.Body.Close()
	if len(resp.Missing) != 1 || resp.Missing[0] != chunkHash {
		t.Fatalf("409 named %v, want [%s]", resp.Missing, chunkHash)
	}
	if db.HasChunk(store.DefaultStorage, chunkHash) {
		t.Fatal("chunk row kept for bytes the store cannot serve")
	}
	if resp, err := http.Get(ts.URL + "/c/default/c/" + h32 + ".narinfo"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("broken path still advertises a narinfo: %d", resp.StatusCode)
		}
	}

	// What the pusher's retry does: upload what the 409 named, then register.
	if r := put(t, ts, "/c/default/c/api/chunk/"+chunkHash, data, ""); r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("re-upload chunk: %d %s", r.StatusCode, b)
	}
	if r := put(t, ts, api.Link(api.RoutePath, "default", "c"), body, ""); r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("re-register path: %d %s", r.StatusCode, b)
	}
	if got := getNar(t, ts, "/c/default/c/nar/"+h32+".nar", ""); !bytes.Equal(got, data) {
		t.Fatalf("healed NAR mismatch: %d vs %d bytes", len(got), len(data))
	}
}

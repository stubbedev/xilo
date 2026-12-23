package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/narinfo"
	"github.com/stubbedev/xilo/internal/store"
)

func TestPrivateCachesAreNotSharedCacheable(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	for name, public := range map[string]bool{"open": true, "closed": false} {
		if _, err := db.CreateCache("default", name, public, 40); err != nil {
			t.Fatal(err)
		}
		tok, _, err := db.CreateToken(0, name, []string{"default/" + name}, []string{store.PermPull, store.PermPush}, 0)
		if err != nil {
			t.Fatal(err)
		}
		pushFake(t, ts, name, h32, []byte("contents of "+name), tok)
		want := "private"
		if public {
			want = "public"
		}
		for _, path := range []string{"/" + h32 + ".narinfo", "/nar/" + h32 + ".nar", "/" + h32b + ".narinfo"} {
			for range 2 {
				resp := rawGet(t, ts, "/c/default/"+name+path, "", tok)
				resp.Body.Close()
				if got, _, _ := strings.Cut(resp.Header.Get(api.HeaderCacheControl), ","); got != want {
					t.Errorf("%s%s: Cache-Control %q, want %s", name, path, resp.Header.Get(api.HeaderCacheControl), want)
				}
			}
		}
	}
}

func TestPutPathRefusesAForgedSize(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	if _, err := db.CreateCache("default", "c", true, 40); err != nil {
		t.Fatal(err)
	}
	chunks, narHash, size := putChunks(t, ts, "c", [][]byte{[]byte("first "), []byte("second")})
	if status := putPathReq(t, ts, "c", h32, chunks, narHash, size); status != http.StatusOK {
		t.Fatalf("honest size → %d", status)
	}
	for _, forged := range []uint64{0, 1, size - 1, size + 1} {
		if status := putPathReq(t, ts, "c", h32, chunks, narHash, forged); status != http.StatusBadRequest {
			t.Errorf("size %d for a %d byte NAR → %d, want 400", forged, size, status)
		}
	}
}

func TestAdoptedPathDropsTheUnsignedDeriver(t *testing.T) {
	_, db, ts := newTestServerCfg(t, nil)
	src, err := db.CreateCache("default", "src", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := db.CreateCache("default", "dst", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("same bytes")
	pushFake(t, ts, "src", h32, data, "")
	p, err := db.GetPath(context.Background(), src.ID, h32)
	if err != nil {
		t.Fatal(err)
	}
	p.Deriver = h32b + "-planted.drv"
	if err := db.PutPath(src.ID, h32, p); err != nil {
		t.Fatal(err)
	}
	if got := missingPaths(t, ts, "dst", "", []api.PathRef{fakeRef(h32, data)}); len(got) != 0 {
		t.Fatalf("not adopted: %v", got)
	}
	if p, err = db.GetPath(context.Background(), dst.ID, h32); err != nil || p.Deriver != "" {
		t.Fatalf("adopted path: %+v, %v", p, err)
	}
}

func TestPublicKeyOfAnyCacheIsSafeForNixConf(t *testing.T) {
	_, db, _ := newTestServerCfg(t, nil)
	c, err := db.CreateCache("default", "A.b_c-9", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	if !narinfo.ValidPublicKey(c.PubKey) {
		t.Fatalf("server announces %q, which its own client refuses", c.PubKey)
	}
}

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/store"
)

// TestStorageQuotaReadOnly pins over-quota behavior: pushes 403, pulls keep
// working, data is never deleted.
func TestStorageQuotaReadOnly(t *testing.T) {
	_, db, ts := newTestServer(t, true)
	db.CreateCache("default", "q", true, 40)

	// A plan with room for the first path and nothing else.
	data := []byte("some data that fills the plan")
	plan, err := db.CreatePlan(&store.Plan{Name: "tiny", MaxStorage: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := db.GetAccount("default")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetAccountPlan(acc.ID, plan.ID); err != nil {
		t.Fatal(err)
	}

	pushFake(t, ts, "q", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", data, "")

	// The plan is full: neither a chunk nor a path that reuses a stored one gets
	// in.
	more := []byte("more")
	unstored, _, _ := fakeNar(more)
	if r := put(t, ts, "/c/default/q/api/chunk/"+unstored, more, ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("over-quota chunk → %d want 403", r.StatusCode)
	}
	ch, narHash, narSize := fakeNar(data)
	body, _ := json.Marshal(api.PathReq{
		StorePath: "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-more",
		NarHash:   narHash, NarSize: narSize, Chunks: []string{ch},
	})
	if r := put(t, ts, api.Link(api.RoutePath, "default", "q"), body, ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("over-quota put-path → %d want 403", r.StatusCode)
	}

	// Pull still works.
	resp, _ := http.Get(ts.URL + api.Link(api.RouteNar, "default", "q", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.nar"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("over-quota pull → %d want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestRetentionCeiling pins the plan clamp: a cache with no retention gets
// the plan ceiling applied by the sweep.
func TestRetentionCeiling(t *testing.T) {
	s, db, ts := newTestServer(t, true)
	db.CreateCache("default", "r", true, 40)
	data := []byte("old path data")
	pushFake(t, ts, "r", "cccccccccccccccccccccccccccccccc", data, "")

	// Backdate the path's accessed time far past any ceiling.
	c, _ := db.GetCache(context.Background(), "default", "r")
	// minAge is hugely negative so the guard (now-accessed < minAge) never
	// short-circuits a backwards stamp.
	db.TouchPaths(c.ID, []string{"cccccccccccccccccccccccccccccccc"}, time.Now().Add(-48*time.Hour).Unix(), -1<<62)

	// Plan ceiling: 1h retention.
	plan, err := db.CreatePlan(&store.Plan{Name: "short", MaxRetention: 3600})
	if err != nil {
		t.Fatal(err)
	}
	acc, _ := db.GetAccount("default")
	if err := db.SetAccountPlan(acc.ID, plan.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.runGC(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetPath(context.Background(), c.ID, "cccccccccccccccccccccccccccccccc"); err == nil {
		t.Fatal("path older than the plan ceiling survived the sweep")
	}
}

// TestEgressRollup pins metering: serving a NAR lands in the monthly rollup
// after a flush.
func TestEgressRollup(t *testing.T) {
	s, db, ts := newTestServer(t, true)
	db.CreateCache("default", "e", true, 40)
	data := []byte("bytes that leave the building")
	pushFake(t, ts, "e", "dddddddddddddddddddddddddddddddd", data, "")

	resp, _ := http.Get(ts.URL + api.Link(api.RouteNar, "default", "e", "dddddddddddddddddddddddddddddddd.nar"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pull → %d", resp.StatusCode)
	}
	resp.Body.Close()

	s.flushEgress()
	acc, _ := db.GetAccount("default")
	month := time.Now().UTC().Format("2006-01")
	if got := db.AccountEgress(acc.ID, month); got != int64(len(data)) {
		t.Fatalf("egress = %d want %d", got, len(data))
	}
}

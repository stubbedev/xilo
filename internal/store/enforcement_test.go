package store

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/storage"
)

const (
	hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func planned(t *testing.T, db *DB, slug string, p Plan) *Account {
	t.Helper()
	p.Name = slug + "-plan"
	plan, err := db.CreatePlan(&p)
	if err != nil {
		t.Fatal(err)
	}
	a, err := db.EnsureAccount(slug, KindOrg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetAccountPlan(a.ID, plan.ID); err != nil {
		t.Fatal(err)
	}
	a.PlanID = plan.ID
	return a
}

func sized(hash string, size uint64) *Path {
	return &Path{StorePath: "/nix/store/" + hash + "-n", NarHash: "sha256:h", NarSize: size}
}

func wantQuota(t *testing.T, err error, r Resource) {
	t.Helper()
	var q *QuotaError
	if !errors.As(err, &q) || q.Resource != r {
		t.Errorf("got %v, want a %s quota refusal", err, r)
	}
}

func TestPutPathHoldsTheStoragePlan(t *testing.T) {
	db := openTest(t)
	planned(t, db, "acme", Plan{MaxStorage: 100})
	c, err := db.CreateCache("acme", "c", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	wantQuota(t, db.PutPath(c.ID, hashA, sized(hashA, 101)), ResourceStorage)
	for _, size := range []uint64{60, 100, 40} {
		if err := db.PutPath(c.ID, hashA, sized(hashA, size)); err != nil {
			t.Fatalf("replacing the only path with %d bytes: %v", size, err)
		}
	}
	wantQuota(t, db.PutPath(c.ID, hashB, sized(hashB, 61)), ResourceStorage)
	if err := db.PutPath(c.ID, hashB, sized(hashB, 60)); err != nil {
		t.Fatal(err)
	}
	if err := db.PutPath(c.ID+1, hashA, sized(hashA, 1)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("path in an unknown cache: %v", err)
	}
}

func TestPlanLimitsHoldUnderConcurrency(t *testing.T) {
	db := openTest(t)
	a := planned(t, db, "acme", Plan{MaxCaches: 2, MaxMembers: 3})
	var users []*User
	for _, n := range []string{"u1", "u2", "u3", "u4", "u5", "u6", "u7", "u8"} {
		u, err := db.CreateUser(n, "", "h", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u)
	}
	var caches, members atomic.Int64
	var wg sync.WaitGroup
	for _, u := range users {
		wg.Go(func() {
			if _, err := db.AddCache(CacheSpec{Account: "acme", Name: "c-" + u.Name, Storage: DefaultStorage, Limits: PlanLimits}); err == nil {
				caches.Add(1)
			} else {
				wantQuota(t, err, ResourceCaches)
			}
			if err := db.SetMember(a.ID, u.ID, RoleUser); err == nil {
				members.Add(1)
			} else {
				wantQuota(t, err, ResourceMembers)
			}
		})
	}
	wg.Wait()
	if caches.Load() != 2 || members.Load() != 3 {
		t.Fatalf("%d caches and %d members got in, want 2 and 3", caches.Load(), members.Load())
	}
	if _, err := db.CreateCache("acme", "by-the-operator", true, 40); err != nil {
		t.Fatalf("the operator is not held to the plan: %v", err)
	}
	ms, err := db.ListMembers(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMember(a.ID, ms[0].UserID, RoleAdmin); err != nil {
		t.Fatalf("changing a role in a full organization: %v", err)
	}
}

func TestNothingAttachesToADeletedAccount(t *testing.T) {
	db := openTest(t)
	u, err := db.CreateUser("mallory", "", "h", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	a, err := db.EnsureAccount("acme", KindOrg)
	if err != nil {
		t.Fatal(err)
	}
	c, err := db.CreateCache("acme", "c", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteOrg(a.ID); err != nil {
		t.Fatal(err)
	}
	_, _, tokenErr := db.CreateToken(a.ID, "t", []string{"c"}, []string{PermPush}, 0)
	for what, err := range map[string]error{
		"member": db.SetMember(a.ID, u.ID, RoleAdmin),
		"token":  tokenErr,
		"path":   db.PutPath(c.ID, hashA, sized(hashA, 1)),
		"delete": db.DeleteOrg(a.ID),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", what, err)
		}
	}
}

func TestARevivedNameStartsEmpty(t *testing.T) {
	db := openTest(t)
	if _, err := db.CreateUser("mallory", "", "h", RoleUser); err != nil {
		t.Fatal(err)
	}
	a, err := db.EnsureAccount("acme", KindOrg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteOrg(a.ID); err != nil {
		t.Fatal(err)
	}
	// What an earlier version could leave behind under a deleted account.
	for _, q := range []string{
		`INSERT INTO account_members (account_id, user_id, role) SELECT ?, id, 'admin' FROM users WHERE username='mallory'`,
		`INSERT INTO account_egress (account_id, month, bytes) VALUES (?,'2026-01',5)`,
		`INSERT INTO tokens (account_id,name,hash,caches,perms,revoked,expires,created) VALUES (?,'t','h','c','push',0,0,1)`,
	} {
		if err := db.write(func(tx *sql.Tx) error { _, err := tx.Exec(q, a.ID); return err }); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	owner, err := db.CreateUser("owner", "", "h", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateOrg("acme", owner.ID, 0); err != nil {
		t.Fatal(err)
	}
	members, err := db.ListMembers(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := db.ListAccountTokens(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0].UserID != owner.ID || members[0].Role != RoleOwner || len(tokens) != 0 {
		t.Fatalf("members %+v, tokens %+v", members, tokens)
	}
}

func TestTokensDieWithTheirCache(t *testing.T) {
	db := openTest(t)
	now := time.Now().Unix()
	remove := map[string]func(c *Cache) error{
		"cache":        func(c *Cache) error { return db.DeleteCache(c.ID) },
		"organization": func(c *Cache) error { return db.DeleteOrg(c.AccountID) },
	}
	for name, del := range remove {
		t.Run(name, func(t *testing.T) {
			slug := "a_" + name
			c, err := db.CreateCache(slug, "main", false, 40)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.CreateCache("axb"+name, "main", false, 40); err != nil {
				t.Fatal(err)
			}
			dead := map[string]string{}
			for scope, id := range map[string]int64{"main": c.AccountID, slug + "/main": 0} {
				secret, _, err := db.CreateToken(id, "t", []string{scope}, []string{PermPull}, 0)
				if err != nil {
					t.Fatal(err)
				}
				if !db.Authorize(secret, slug, "main", PermPull, now) {
					t.Fatalf("%s does not work to begin with", scope)
				}
				dead[scope] = secret
			}
			alive, _, err := db.CreateToken(0, "t", []string{"axb" + name + "/main"}, []string{PermPull}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := del(c); err != nil {
				t.Fatal(err)
			}
			if _, err := db.CreateCache(slug, "main", false, 40); err != nil {
				t.Fatal(err)
			}
			for scope, secret := range dead {
				if db.Authorize(secret, slug, "main", PermPull, now) {
					t.Errorf("token for %s opens the new cache of that name", scope)
				}
			}
			if !db.Authorize(alive, "axb"+name, "main", PermPull, now) {
				t.Error("a token for another account was revoked")
			}
		})
	}
}

func TestCreateOrgDoesNotJoin(t *testing.T) {
	db := openTest(t)
	first, err := db.CreateUser("first", "", "h", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.CreateUser("second", "", "h", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := db.CreatePlan(&Plan{Name: "p"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := db.CreateOrg("acme", first.ID, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.GetAccount("acme")
	if err != nil || got.PlanID != plan.ID || db.MemberRole(a.ID, first.ID) != RoleOwner {
		t.Fatalf("account %+v, %v", got, err)
	}
	for slug, want := range map[string]error{"acme": ErrNameTaken, "first": ErrNameTaken, "Bad Name": ErrBadSlug, "a,b": ErrBadSlug, "": ErrBadSlug} {
		if _, err := db.CreateOrg(slug, second.ID, 0); !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", slug, err, want)
		}
	}
	if role := db.MemberRole(a.ID, second.ID); role != "" {
		t.Fatalf("second user became %q", role)
	}
}

func TestSignUpIsWholeOrNothing(t *testing.T) {
	db := openTest(t)
	plan, err := db.CreatePlan(&Plan{Name: "p", MaxCaches: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureAccount("taken", KindOrg); err != nil {
		t.Fatal(err)
	}
	in := Signup{Name: "alice", Email: "a@x.test", PassHash: "h", Status: StatusPending, PlanID: plan.ID, Org: "taken"}
	if _, err := db.SignUp(in); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("taken organization: %v", err)
	}
	if _, err := db.GetUserByName("alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused sign-up left the user behind: %v", err)
	}
	in.Org = "alices"
	u, err := db.SignUp(in)
	if err != nil || u.Status != StatusPending {
		t.Fatalf("%+v, %v", u, err)
	}
	for _, slug := range []string{"alice", "alices"} {
		a, err := db.GetAccount(slug)
		if err != nil || a.PlanID != plan.ID || db.MemberRole(a.ID, u.ID) != RoleOwner {
			t.Errorf("%s: %+v, %v", slug, a, err)
		}
	}
}

func TestReplaceUserPassword(t *testing.T) {
	db := openTest(t)
	u, err := db.CreateUser("alice", "", "one", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceUserPassword(u.ID, "one", "two"); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceUserPassword(u.ID, "one", "three"); !errors.Is(err, ErrPasswordChanged) {
		t.Fatalf("a change authorized by the old password: %v", err)
	}
	if u, err = db.GetUser(u.ID); err != nil || u.PassHash != "two" {
		t.Fatalf("%+v, %v", u, err)
	}
}

func TestValidPassword(t *testing.T) {
	for n, want := range map[int]error{0: ErrPasswordShort, 7: ErrPasswordShort, 8: nil, 72: nil, 73: ErrPasswordLong} {
		if err := ValidPassword(strings.Repeat("a", n)); !errors.Is(err, want) {
			t.Errorf("%d bytes: %v, want %v", n, err, want)
		}
	}
}

func TestTokenNamesArePrintable(t *testing.T) {
	db := openTest(t)
	c, err := db.CreateCache("acme", "c", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := db.CreateToken(c.AccountID, "ci – büro 1", []string{"c"}, []string{PermPull}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a\nb", "\x1b[2J", "a\x00", "a\u202eb", "\xff", strings.Repeat("a", 129)} {
		if _, _, err := db.CreateToken(c.AccountID, name, []string{"c"}, []string{PermPull}, 0); !errors.Is(err, ErrBadTokenName) {
			t.Errorf("create %q: %v", name, err)
		}
		if err := db.UpdateToken(tok.ID, name, []string{"c"}, []string{PermPull}, 0); !errors.Is(err, ErrBadTokenName) {
			t.Errorf("rename to %q: %v", name, err)
		}
	}
}

func TestCacheSettingsAreBounded(t *testing.T) {
	db := openTest(t)
	c, err := db.CreateCache("acme", "c", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		priority            int
		retention, maxBytes int64
		ok                  bool
	}{
		{0, 0, 0, true}, {40, MaxRetention, 1 << 62, true},
		{-1, 0, 0, false}, {1 << 31, 0, 0, false}, {40, -1, 0, false}, {40, MaxRetention + 1, 0, false}, {40, 0, -1, false},
	} {
		if err := db.UpdateCache(c.ID, true, s.priority, s.retention, s.maxBytes); (err == nil) != s.ok {
			t.Errorf("%+v: %v", s, err)
		}
	}
	if _, err := db.CreateCache("acme", "d", true, -1); !errors.Is(err, ErrBadCacheSettings) {
		t.Errorf("create with priority -1: %v", err)
	}
}

func TestNewCachesTakeTheDefaultRetention(t *testing.T) {
	db := openTest(t)
	for setting, want := range map[string]int64{"3600": 3600, "9223372036854775807": MaxRetention, "0": 0} {
		if err := db.SetSetting(SettingCacheRetention, setting); err != nil {
			t.Fatal(err)
		}
		c, err := db.CreateCache("acme", "c"+setting, true, 40)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := db.GetCacheByID(t.Context(), c.ID)
		if err != nil || c.Retention != want || stored.Retention != want {
			t.Errorf("%s: returned %d, stored %d, want %d (%v)", setting, c.Retention, stored.Retention, want, err)
		}
	}
}

func TestDatabaseFilesAreNotForEveryone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	path := filepath.Join(t.TempDir(), "x.db")
	modes := func() (out []fs.FileMode) {
		for _, f := range []string{path, path + "-wal", path + "-shm"} {
			info, err := os.Stat(f)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, info.Mode().Perm())
		}
		return out
	}
	for _, step := range []struct{ before, want fs.FileMode }{{0, 0o600}, {0o644, 0o640}, {0o666, 0o660}, {0o600, 0o600}} {
		if step.before != 0 {
			if err := os.Chmod(path, step.before); err != nil {
				t.Fatal(err)
			}
		}
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		got := modes()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(got, func(m fs.FileMode) bool { return m != step.want }) {
			t.Errorf("from %v: %v, want %v", step.before, got, step.want)
		}
	}
}

func TestFreeOnStorageCountsWhatTheSweepWillFree(t *testing.T) {
	db := openTest(t)
	c, err := db.CreateCache("acme", "c", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"kept", "orphan"} {
		if err := db.PutChunk(DefaultStorage, h, 100, 100, h, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	p := sized(hashA, 100)
	p.Chunks = []string{"kept"}
	if err := db.PutPath(c.ID, hashA, p); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		need int64
		want int
	}{{100, 0}, {100, 0}, {101, 1}} {
		e, err := db.FreeOnStorage(DefaultStorage, step.need)
		if err != nil || e.Total() != step.want {
			t.Fatalf("need %d with 100 unreferenced: evicted %d, want %d (%v)", step.need, e.Total(), step.want, err)
		}
	}
}

type hookedDelete struct {
	storage.Storage
	deleted func(key string)
}

func (s hookedDelete) Delete(_ context.Context, key string) error {
	s.deleted(key)
	return nil
}

func TestSweepAndUploadTakeTurns(t *testing.T) {
	db := openTest(t)
	if err := db.PutChunk(DefaultStorage, "racy", 1, 1, "racy", 1); err != nil {
		t.Fatal(err)
	}
	uploaded := make(chan struct{})
	st := hookedDelete{deleted: func(string) {
		go func() {
			defer db.UploadingChunk(DefaultStorage, "racy")()
			close(uploaded)
		}()
		select {
		case <-uploaded:
			t.Error("an upload started while its blob was being deleted")
		case <-time.After(50 * time.Millisecond):
		}
	}}
	if n, _, err := db.GC(t.Context(), st, DefaultStorage, 2); n != 1 || err != nil {
		t.Fatalf("swept %d, %v", n, err)
	}
	<-uploaded

	if err := db.PutChunk(DefaultStorage, "busy", 1, 1, "busy", 1); err != nil {
		t.Fatal(err)
	}
	done := db.UploadingChunk(DefaultStorage, "busy")
	st.deleted = func(key string) { t.Errorf("deleted %s while it was being uploaded", key) }
	if n, _, err := db.GC(t.Context(), st, DefaultStorage, 2); n != 0 || err != nil {
		t.Fatalf("swept %d, %v", n, err)
	}
	done()
	if len(db.chunks.uploading)+len(db.chunks.sweeping) != 0 {
		t.Fatalf("the guard still holds %v %v", db.chunks.uploading, db.chunks.sweeping)
	}
}

func TestTouchPathsOnlyMovesStaleOnes(t *testing.T) {
	db := openTest(t)
	c, err := db.CreateCache("acme", "c", true, 40)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{hashA, hashB} {
		if err := db.PutPath(c.ID, h, sized(h, 1)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Unix()
	if err := db.TouchPaths(c.ID, []string{hashA}, now+100, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.TouchPaths(c.ID, []string{hashA, hashB, "unknown"}, now+150, 100); err != nil {
		t.Fatal(err)
	}
	for h, want := range map[string]int64{hashA: now + 100, hashB: now + 150} {
		var got int64
		if err := db.r.QueryRow(`SELECT accessed FROM paths WHERE cache_id=? AND store_hash=?`, c.ID, h).Scan(&got); err != nil || got != want {
			t.Errorf("%s accessed at %+d, want %+d (%v)", h, got-now, want-now, err)
		}
	}
}

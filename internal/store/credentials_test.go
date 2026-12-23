package store

import (
	"errors"
	"strings"
	"testing"
)

func TestTOTPSecretIsNotReplacedWhileActive(t *testing.T) {
	db := openTest(t)
	u, err := db.CreateUser("ana", "", "h", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"first", "second"} {
		if err := db.SetUserTOTPSecret(u.ID, []byte(secret)); err != nil {
			t.Fatalf("enroll %s: %v", secret, err)
		}
	}
	if err := db.SetUserTOTPEnabled(u.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetUserTOTPSecret(u.ID, []byte("third")); !errors.Is(err, ErrTOTPEnabled) {
		t.Fatalf("re-enroll over an active factor: %v", err)
	}
	if secret, on, err := db.UserTOTP(u.ID); err != nil || !on || string(secret) != "second" {
		t.Fatalf("active factor after the refusal: %q on=%v err=%v", secret, on, err)
	}
	if err := db.SetUserTOTPEnabled(u.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := db.SetUserTOTPSecret(u.ID, []byte("fourth")); err != nil {
		t.Fatalf("enroll after disabling: %v", err)
	}
}

func TestCacheNames(t *testing.T) {
	db := openTest(t)
	for name, ok := range map[string]bool{
		"main": true, "A.b_c-9": true, "_x": true, "9": true, strings.Repeat("a", maxCacheName): true,
		"": false, "-x": false, ".x": false, "..": false, "a b": false, "a,b": false, "a/b": false, "a:b": false,
		"a\nb": false, "a\n": false, "a\x00": false, "a#": false, "é": false, strings.Repeat("a", maxCacheName+1): false,
	} {
		_, err := db.CreateCache("acct", name, true, 40)
		if ok && err != nil {
			t.Errorf("CreateCache(%q): %v", name, err)
		}
		if !ok && !errors.Is(err, ErrBadCacheName) {
			t.Errorf("CreateCache(%q) = %v, want ErrBadCacheName", name, err)
		}
	}
}

func TestOwnedAccountsLeavesOutInvitations(t *testing.T) {
	db := openTest(t)
	for _, name := range []string{"ana", "bea"} {
		if _, err := db.CreateUser(name, "", "h", RoleUser); err != nil {
			t.Fatal(err)
		}
	}
	ana, _ := db.GetUserByName("ana")
	bea, _ := db.GetAccount("bea")
	if err := db.SetMember(bea.ID, ana.ID, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	owned, err := db.OwnedAccounts(ana.ID)
	if err != nil || len(owned) != 1 || owned[0].Slug != "ana" {
		t.Fatalf("owned: %+v, %v", owned, err)
	}
	if all, err := db.UserAccounts(ana.ID); err != nil || len(all) != 2 {
		t.Fatalf("accounts: %+v, %v", all, err)
	}
}

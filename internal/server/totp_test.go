package server

import (
	"testing"
	"time"
)

func TestTOTPVerify(t *testing.T) {
	secret, err := newTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0)
	code := totpCode(secret, now)

	step := totpStep(now)
	wrong := wrongCode(secret)
	for _, tc := range []struct {
		name string
		code string
		at   time.Time
		ok   bool
	}{
		{"current", code, now, true},
		{"one step late", code, now.Add(totpPeriod), true},
		{"one step early", code, now.Add(-totpPeriod), true},
		{"two steps late", code, now.Add(2 * totpPeriod), false},
		{"two steps early", code, now.Add(-2 * totpPeriod), false},
		{"wrong", wrong, time.Now(), false},
		{"short", "12", now, false},
		{"empty", "", now, false},
	} {
		got, ok := totpVerify(secret, tc.code, tc.at)
		if ok != tc.ok || (ok && got != step) {
			t.Errorf("%s: step %d, %v; want step %d, %v", tc.name, got, ok, step, tc.ok)
		}
	}
}

func TestTOTPURIAndSecret(t *testing.T) {
	secret := []byte("12345678901234567890")
	uri := totpURI(secret, "xilo", "cache.example.com")
	if uri == "" || secretB32(secret) == "" {
		t.Fatal("empty totp uri/secret")
	}
	if _, err := totpQRDataURI(uri); err != nil {
		t.Fatalf("qr encode: %v", err)
	}
}

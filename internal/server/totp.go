package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/skip2/go-qrcode"
)

// newTOTPSecret returns 20 random bytes (160-bit) for HMAC-SHA1 TOTP.
func newTOTPSecret() ([]byte, error) {
	b := make([]byte, 20)
	_, err := rand.Read(b)
	return b, err
}

// totpCode computes the RFC 6238 6-digit code for a 30s step (stdlib only).
func totpCode(secret []byte, t time.Time) string {
	return totpAtStep(secret, totpStep(t))
}

const totpPeriod = 30 * time.Second

func totpStep(t time.Time) uint64 { return uint64(t.Unix()) / uint64(totpPeriod/time.Second) }

func totpAtStep(secret []byte, counter uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, secret)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1_000_000
	return fmt.Sprintf("%06d", code)
}

// totpVerify accepts a code within ±1 step (clock skew) and returns the step it
// belongs to.
func totpVerify(secret []byte, code string, t time.Time) (step uint64, ok bool) {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return 0, false
	}
	now := totpStep(t)
	for _, step := range []uint64{now - 1, now, now + 1} {
		if hmac.Equal([]byte(totpAtStep(secret, step)), []byte(code)) {
			return step, true
		}
	}
	return 0, false
}

// totpURI is the otpauth:// URI for authenticator enrollment.
func totpURI(secret []byte, issuer, account string) string {
	b32 := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
	return fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s",
		url.PathEscape(issuer), url.PathEscape(account), b32, url.QueryEscape(issuer))
}

// secretB32 formats the secret for manual authenticator entry.
func secretB32(secret []byte) string {
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
}

// totpQRDataURI renders the enrollment URI as a PNG data: URI for an <img>.
func totpQRDataURI(uri string) (templ.SafeURL, error) {
	png, err := qrcode.Encode(uri, qrcode.Medium, 256)
	if err != nil {
		return "", fmt.Errorf("encode totp qr: %w", err)
	}
	return templ.SafeURL("data:image/png;base64," + base64.StdEncoding.EncodeToString(png)), nil
}

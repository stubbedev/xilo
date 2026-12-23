package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	testOrigin = "http://localhost"
	testRPID   = "localhost"
)

// authenticator is a software passkey: enough of a WebAuthn client and token to
// answer the server's real challenges with real signatures.
type authenticator struct {
	key    *ecdsa.PrivateKey
	id     []byte
	signed uint32
}

func newAuthenticator(t *testing.T) *authenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &authenticator{key: key, id: []byte(rand.Text())}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func clientData(t *testing.T, ceremony protocol.CeremonyType, challenge string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"type": ceremony, "challenge": challenge, "origin": testOrigin})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (a *authenticator) authData(flags protocol.AuthenticatorFlags) []byte {
	a.signed++
	rp := sha256.Sum256([]byte(testRPID))
	return binary.BigEndian.AppendUint32(append(rp[:], byte(flags)), a.signed)
}

func (a *authenticator) attest(t *testing.T, challenge string) string {
	t.Helper()
	pub, err := a.key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	point := pub.Bytes()[1:]
	cose, err := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
		PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.EllipticKey), Algorithm: int64(webauthncose.AlgES256)},
		Curve:         int64(webauthncose.P256),
		XCoord:        point[:32],
		YCoord:        point[32:],
	})
	if err != nil {
		t.Fatal(err)
	}
	auth := a.authData(protocol.FlagUserPresent | protocol.FlagUserVerified | protocol.FlagAttestedCredentialData)
	auth = append(auth, make([]byte, 16)...)
	auth = binary.BigEndian.AppendUint16(auth, uint16(len(a.id)))
	auth = append(append(auth, a.id...), cose...)
	object, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": auth})
	if err != nil {
		t.Fatal(err)
	}
	return a.credential(t, map[string]string{
		"clientDataJSON":    b64(clientData(t, protocol.CreateCeremony, challenge)),
		"attestationObject": b64(object),
	})
}

func (a *authenticator) assert(t *testing.T, challenge string) string {
	t.Helper()
	client := clientData(t, protocol.AssertCeremony, challenge)
	auth := a.authData(protocol.FlagUserPresent | protocol.FlagUserVerified)
	clientHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(auth[:len(auth):len(auth)], clientHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return a.credential(t, map[string]string{
		"clientDataJSON": b64(client), "authenticatorData": b64(auth), "signature": b64(sig),
	})
}

func (a *authenticator) credential(t *testing.T, response map[string]string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key", "response": response,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// beginCeremony posts to a begin route and returns the challenge it hands out.
func beginCeremony(t *testing.T, c *http.Client, target string, form url.Values) (challenge string, status int) {
	t.Helper()
	resp, err := c.PostForm(target, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode
	}
	var out struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.PublicKey.Challenge == "" {
		t.Fatalf("begin %s: %v in %.200q", target, err, raw)
	}
	return out.PublicKey.Challenge, resp.StatusCode
}

func finishCeremony(t *testing.T, c *http.Client, target, credential string) (status int, message string) {
	t.Helper()
	resp, err := c.Post(target, "application/json", strings.NewReader(credential))
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body(t, resp)
}

func sessionFor(challenge string) *webauthn.SessionData {
	return &webauthn.SessionData{Challenge: challenge}
}

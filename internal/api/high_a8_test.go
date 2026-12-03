package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// doReqOrigin is doReqIP plus an Origin header (WebAuthn origin
// checks require it; httptest requests default to example.com).
func doReqOrigin(t *testing.T, h http.Handler, method, path string, body interface{}, token, origin string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

// H-A8: register begin returns real creation options.
func TestHighA8RegisterBeginOptions(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.1.1")
	rec := doReqOrigin(t, h, "POST", "/api/auth/webauthn/register/begin", map[string]interface{}{}, token, "https://example.com")
	if rec.Code != 200 {
		t.Fatalf("register begin = %d, %s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	if m["challenge"] == nil || m["rp"] == nil || m["user"] == nil || m["pubKeyCredParams"] == nil {
		t.Fatalf("creation options incomplete: %v", m)
	}
	rp, _ := m["rp"].(map[string]interface{})
	if rp["id"] != "example.com" {
		t.Fatalf("rp.id = %v", rp)
	}
}

// H-A8: authenticate begin with no credentials is a 400, not a 501.
func TestHighA8AuthenticateBeginNoCreds(t *testing.T) {
	_, h := testServer(t)
	rec := doReqOrigin(t, h, "POST", "/api/auth/webauthn/authenticate/begin", map[string]interface{}{}, "", "https://example.com")
	if rec.Code != 400 {
		t.Fatalf("authenticate begin = %d, %s", rec.Code, rec.Body.String())
	}
	if decodeJSON(t, rec)["detail"] != "尚未注册指纹，请先用密码登录后注册" {
		t.Fatalf("detail = %s", rec.Body.String())
	}
}

// H-A8: finish with a malformed credential is a 400.
func TestHighA8FinishBadCredential(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.1.2")
	rec := doReqOrigin(t, h, "POST", "/api/auth/webauthn/register/finish", map[string]interface{}{"credential": map[string]interface{}{"id": "x"}}, token, "https://example.com")
	if rec.Code != 400 {
		t.Fatalf("register finish bad cred = %d, %s", rec.Code, rec.Body.String())
	}
}

// H-A8: challenges are single-use and kind-checked.
func TestHighA8ChallengeSingleUse(t *testing.T) {
	sess := &webauthn.SessionData{Challenge: "dGVzdA"}
	storeWaChallenge("register", sess)
	if _, ok := takeWaChallenge(sess.Challenge, "register"); !ok {
		t.Fatalf("first take must succeed")
	}
	if _, ok := takeWaChallenge(sess.Challenge, "register"); ok {
		t.Fatalf("second take must fail (single-use)")
	}
	storeWaChallenge("register", sess)
	if _, ok := takeWaChallenge(sess.Challenge, "authenticate"); ok {
		t.Fatalf("kind mismatch must fail")
	}
}

// ---- virtual authenticator end-to-end ----
// Builds a real ES256 credential with fmt "none" attestation and a
// real ECDSA assertion, exercising the same code path a browser
// authenticator would take (no fake verification shortcuts).

type virtualAuthenticator struct {
	priv   *ecdsa.PrivateKey
	credID []byte
}

func newVirtualAuthenticator(t *testing.T) *virtualAuthenticator {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credID := make([]byte, 16)
	if _, err := rand.Read(credID); err != nil {
		t.Fatal(err)
	}
	return &virtualAuthenticator{priv: priv, credID: credID}
}

func clientDataJSON(t *testing.T, typ, challenge, origin string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"type": typ, "challenge": challenge, "origin": origin})
	return b64url(b)
}

func cosePublicKey(t *testing.T, pub *ecdsa.PublicKey) []byte {
	t.Helper()
	x := make([]byte, 32)
	y := make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	b, err := cbor.Marshal(map[int]interface{}{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// registrationCredential builds a CredentialCreationResponse JSON map.
func (v *virtualAuthenticator) registrationCredential(t *testing.T, challenge, origin, rpID string) map[string]interface{} {
	t.Helper()
	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x45) // UP + UV + AT
	authData.Write([]byte{0, 0, 0, 0})
	authData.Write(make([]byte, 16)) // AAGUID
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(v.credID)))
	authData.Write(v.credID)
	authData.Write(cosePublicKey(t, &v.priv.PublicKey))
	attObj, err := cbor.Marshal(map[string]interface{}{
		"fmt": "none", "attStmt": map[string]interface{}{}, "authData": authData.Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]interface{}{
		"id": b64url(v.credID), "rawId": b64url(v.credID), "type": "public-key",
		"response": map[string]interface{}{
			"attestationObject": b64url(attObj),
			"clientDataJSON":    clientDataJSON(t, "webauthn.create", challenge, origin),
			"transports":        []string{"internal"},
		},
	}
}

// assertionCredential builds a CredentialAssertionResponse JSON map.
func (v *virtualAuthenticator) assertionCredential(t *testing.T, challenge, origin, rpID string, signCount uint32) map[string]interface{} {
	t.Helper()
	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x05) // UP + UV
	var sc [4]byte
	binary.BigEndian.PutUint32(sc[:], signCount)
	authData.Write(sc[:])
	clientData := clientDataJSON(t, "webauthn.get", challenge, origin)
	cdHash := sha256.Sum256([]byte(mustB64Decode(t, clientData)))
	sigInput := append(append([]byte{}, authData.Bytes()...), cdHash[:]...)
	h := sha256.Sum256(sigInput)
	r, s, err := ecdsa.Sign(rand.Reader, v.priv, h[:])
	if err != nil {
		t.Fatal(err)
	}
	sig, err := asn1.Marshal(struct {
		R, S *big.Int
	}{r, s})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]interface{}{
		"id": b64url(v.credID), "rawId": b64url(v.credID), "type": "public-key",
		"response": map[string]interface{}{
			"authenticatorData": b64url(authData.Bytes()),
			"clientDataJSON":    clientData,
			"signature":         b64url(sig),
			"userHandle":        b64url([]byte("cdt-admin")),
		},
	}
}

func mustB64Decode(t *testing.T, s string) []byte {
	t.Helper()
	if m := len(s) % 4; m != 0 {
		for i := 0; i < 4-m; i++ {
			s += "="
		}
	}
	b, err := base64.URLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// H-A8 end-to-end: register with a virtual authenticator, then log in
// with it. This is the same round-trip a browser would perform.
func TestHighA8VirtualAuthenticatorE2E(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.1.3")
	origin := "https://example.com"

	va := newVirtualAuthenticator(t)

	// 1. register begin
	rec := doReqOrigin(t, h, "POST", "/api/auth/webauthn/register/begin", map[string]interface{}{}, token, origin)
	if rec.Code != 200 {
		t.Fatalf("register begin = %d, %s", rec.Code, rec.Body.String())
	}
	begin := decodeJSON(t, rec)
	challenge, _ := begin["challenge"].(string)
	if challenge == "" {
		t.Fatalf("no challenge in %v", begin)
	}
	// 2. register finish
	cred := va.registrationCredential(t, challenge, origin, "example.com")
	rec = doReqOrigin(t, h, "POST", "/api/auth/webauthn/register/finish", map[string]interface{}{"credential": cred, "label": "测试指纹"}, token, origin)
	if rec.Code != 200 {
		t.Fatalf("register finish = %d, %s", rec.Code, rec.Body.String())
	}
	// 3. credential listed
	rec = doReq(t, h, "GET", "/api/auth/webauthn/list", nil, token)
	if rec.Code != 200 {
		t.Fatalf("list = %d, %s", rec.Code, rec.Body.String())
	}
	var listed []interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("list = %s", rec.Body.String())
	}
	if listed[0].(map[string]interface{})["label"] != "测试指纹" {
		t.Fatalf("listed = %v", listed)
	}
	// 4. auth/status now reports webauthn available
	st := authStatus(t, h)
	if st["webauthn"] != true {
		t.Fatalf("auth/status webauthn = %v", st)
	}
	// 5. authenticate begin
	rec = doReqOrigin(t, h, "POST", "/api/auth/webauthn/authenticate/begin", map[string]interface{}{}, "", origin)
	if rec.Code != 200 {
		t.Fatalf("authenticate begin = %d, %s", rec.Code, rec.Body.String())
	}
	assert := decodeJSON(t, rec)
	achallenge, _ := assert["challenge"].(string)
	if achallenge == "" {
		t.Fatalf("no challenge in %v", assert)
	}
	// 6. authenticate finish -> token
	acred := va.assertionCredential(t, achallenge, origin, "example.com", 1)
	rec = doReqOrigin(t, h, "POST", "/api/auth/webauthn/authenticate/finish", map[string]interface{}{"credential": acred}, "", origin)
	if rec.Code != 200 {
		t.Fatalf("authenticate finish = %d, %s", rec.Code, rec.Body.String())
	}
	if decodeJSON(t, rec)["token"] == nil {
		t.Fatalf("no token in %s", rec.Body.String())
	}
	// 7. the consumed challenge cannot be reused
	rec = doReqOrigin(t, h, "POST", "/api/auth/webauthn/authenticate/finish", map[string]interface{}{"credential": acred}, "", origin)
	if rec.Code != 400 {
		t.Fatalf("reused challenge = %d, %s", rec.Code, rec.Body.String())
	}
	// 8. sign count was updated in the DB
	creds, err := db.ListWebAuthnCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 1 || creds[0].SignCount != 1 {
		t.Fatalf("stored sign_count = %v", creds)
	}
}

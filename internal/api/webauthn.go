package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

// ---- H-A8: WebAuthn (go-webauthn), mirroring Python app/api.py
// webauthn_register_begin/finish + authenticate_begin/finish.
//
// Python behaviour: challenge 5 minutes, single-use, kind-checked
// (register vs authenticate); register stores credential_id /
// public_key (base64url) / sign_count / transports / label; login
// updates sign_count and issues a session token. RP ID is the
// request host without port; expected origin is _origin(request).

// OriginFromRequest mirrors Python _origin: Origin header, then a
// same-origin Referer, then Host + X-Forwarded-Proto (public domains
// default to https behind a reverse proxy, localhost/IP to http).
// Also used by the OAuth adapter (H-C2) so both flows derive the
// same public origin.
func OriginFromRequest(r *http.Request) string {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		return strings.TrimRight(origin, "/")
	}
	if referer := r.Header.Get("Referer"); referer != "" {
		if u, err := url.Parse(referer); err == nil {
			host := r.Header.Get("Host")
			if host == "" {
				host = r.Host
			}
			if (u.Scheme == "http" || u.Scheme == "https") && u.Host == host {
				return u.Scheme + "://" + u.Host
			}
		}
	}
	host := r.Header.Get("Host")
	if host == "" {
		host = r.Host
	}
	if host == "" {
		host = "localhost:1999"
	}
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		if isPublicDomain(host) {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	return scheme + "://" + host
}

func isPublicDomain(host string) bool {
	h := strings.ToLower(strings.Split(host, ":")[0])
	if h == "" || h == "localhost" || !strings.Contains(h, ".") {
		return false
	}
	return net.ParseIP(h) == nil
}

func rpIDFromRequest(r *http.Request) string {
	host := r.Header.Get("Host")
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return "localhost"
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.Split(host, ":")[0]
}

func newWebAuthn(r *http.Request) (*webauthn.WebAuthn, error) {
	return webauthn.New(&webauthn.Config{
		RPID:                  rpIDFromRequest(r),
		RPDisplayName:         "Alicloud ECS CDTPanel",
		RPOrigins:             []string{OriginFromRequest(r)},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			AuthenticatorAttachment: protocol.Platform,
			ResidentKey:             protocol.ResidentKeyRequirementDiscouraged,
			UserVerification:        protocol.VerificationPreferred,
		},
	})
}

// adminWebAuthnUser is the single admin as a webauthn.User. The user
// handle is stable (Python minted a fresh random one per begin, which
// only made stored credentials harder to match); the credential id is
// what identifies a credential on login.
type adminWebAuthnUser struct {
	creds []webauthn.Credential
}

func (u *adminWebAuthnUser) WebAuthnID() []byte   { return []byte("cdt-admin") }
func (u *adminWebAuthnUser) WebAuthnName() string { return firstNonEmpty(adminName(), "admin") }
func (u *adminWebAuthnUser) WebAuthnDisplayName() string {
	return firstNonEmpty(adminName(), "管理员")
}
func (u *adminWebAuthnUser) WebAuthnIcon() string { return "" }
func (u *adminWebAuthnUser) WebAuthnCredentials() []webauthn.Credential {
	return u.creds
}

func loadWebAuthnUser() (*adminWebAuthnUser, error) {
	rows, err := db.ListWebAuthnCredentials()
	if err != nil {
		return nil, err
	}
	u := &adminWebAuthnUser{}
	for _, c := range rows {
		id, err1 := b64urlDecode(c.CredentialID)
		pub, err2 := b64urlDecode(c.PublicKey)
		if err1 != nil || err2 != nil {
			continue
		}
		var transports []protocol.AuthenticatorTransport
		for _, t := range strings.Split(c.Transports, ",") {
			if t = strings.TrimSpace(t); t != "" {
				transports = append(transports, protocol.AuthenticatorTransport(t))
			}
		}
		u.creds = append(u.creds, webauthn.Credential{
			ID:        id,
			PublicKey: pub,
			Transport: transports,
			Authenticator: webauthn.Authenticator{
				SignCount: uint32(c.SignCount),
			},
		})
	}
	return u, nil
}

func b64urlDecode(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64.URLEncoding.DecodeString(s)
}

func b64urlEncode(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// ---- challenge store (Python _webauthn_challenges: 5 min, one use,
// kind-checked) ----

type waChallenge struct {
	kind    string
	session webauthn.SessionData
	created time.Time
}

var (
	waMu         sync.Mutex
	waChallenges = map[string]waChallenge{}
)

func storeWaChallenge(kind string, session *webauthn.SessionData) {
	waMu.Lock()
	defer waMu.Unlock()
	waChallenges[session.Challenge] = waChallenge{kind: kind, session: *session, created: time.Now()}
}

func takeWaChallenge(challenge, kind string) (webauthn.SessionData, bool) {
	waMu.Lock()
	defer waMu.Unlock()
	rec, ok := waChallenges[challenge]
	if ok {
		delete(waChallenges, challenge)
	}
	if !ok || rec.kind != kind || time.Since(rec.created) > 5*time.Minute {
		return webauthn.SessionData{}, false
	}
	return rec.session, true
}

// challengeFromCredential extracts the challenge from a credential
// response's clientDataJSON (Python _challenge_from_credential).
func challengeFromCredential(cred map[string]interface{}) (string, error) {
	resp, _ := cred["response"].(map[string]interface{})
	raw, _ := resp["clientDataJSON"].(string)
	if raw == "" {
		return "", fmt.Errorf("缺少 clientDataJSON")
	}
	rawJSON, err := b64urlDecode(raw)
	if err != nil {
		return "", err
	}
	var payload struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(rawJSON, &payload); err != nil || payload.Challenge == "" {
		return "", fmt.Errorf("clientDataJSON 无 challenge")
	}
	return payload.Challenge, nil
}

// credentialRequest rebuilds a request whose body is the bare
// credential JSON, which is what go-webauthn's Finish* parsers read
// (the frontend wraps it as {"credential": {...}}).
func credentialRequest(r *http.Request, cred map[string]interface{}) (*http.Request, error) {
	b, err := json.Marshal(cred)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Host = r.Host
	return req, nil
}

func decodeCredentialBody(r *http.Request) (map[string]interface{}, map[string]interface{}, error) {
	body, err := decodeMap(r)
	if err != nil {
		return nil, nil, err
	}
	cred, _ := body["credential"].(map[string]interface{})
	if cred == nil {
		return nil, nil, fmt.Errorf("凭证格式错误")
	}
	return body, cred, nil
}

func (s *Server) handleWebAuthnRegisterBegin(w http.ResponseWriter, r *http.Request) {
	user, err := loadWebAuthnUser()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取凭证失败")
		return
	}
	wa, err := newWebAuthn(r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "WebAuthn 初始化失败："+err.Error())
		return
	}
	creation, session, err := wa.BeginRegistration(user)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成注册选项失败："+err.Error())
		return
	}
	storeWaChallenge("register", session)
	// go-webauthn wraps the options in {"publicKey": ...}; the
	// frontend (like py_webauthn's options_to_json) expects the flat
	// options object with challenge/rp/user at the top level.
	writeOK(w, creation.Response)
}

func (s *Server) handleWebAuthnRegisterFinish(w http.ResponseWriter, r *http.Request) {
	body, cred, err := decodeCredentialBody(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "凭证格式错误")
		return
	}
	challenge, err := challengeFromCredential(cred)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "凭证格式错误")
		return
	}
	session, ok := takeWaChallenge(challenge, "register")
	if !ok {
		writeErr(w, http.StatusBadRequest, "验证已过期，请重新开始注册")
		return
	}
	user, err := loadWebAuthnUser()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取凭证失败")
		return
	}
	wa, err := newWebAuthn(r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "WebAuthn 初始化失败："+err.Error())
		return
	}
	credReq, err := credentialRequest(r, cred)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "凭证格式错误")
		return
	}
	verified, err := wa.FinishRegistration(user, session, credReq)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "指纹验证失败："+err.Error())
		return
	}
	var transports []string
	for _, t := range verified.Transport {
		transports = append(transports, string(t))
	}
	label, _ := body["label"].(string)
	label = strings.TrimSpace(label)
	if label == "" {
		label = "指纹"
	}
	if utf8.RuneCountInString(label) > 32 {
		label = string([]rune(label)[:32])
	}
	if err := db.AddWebAuthnCredential(
		b64urlEncode(verified.ID), b64urlEncode(verified.PublicKey),
		int64(verified.Authenticator.SignCount),
		strings.Join(transports, ","), label, time.Now().Unix()); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存凭证失败："+err.Error())
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleWebAuthnAuthenticateBegin(w http.ResponseWriter, r *http.Request) {
	user, err := loadWebAuthnUser()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取凭证失败")
		return
	}
	if len(user.creds) == 0 {
		writeErr(w, http.StatusBadRequest, "尚未注册指纹，请先用密码登录后注册")
		return
	}
	wa, err := newWebAuthn(r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "WebAuthn 初始化失败："+err.Error())
		return
	}
	assertion, session, err := wa.BeginLogin(user)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成登录选项失败："+err.Error())
		return
	}
	storeWaChallenge("authenticate", session)
	// Flat options object, same unwrapping as register begin.
	writeOK(w, assertion.Response)
}

func (s *Server) handleWebAuthnAuthenticateFinish(w http.ResponseWriter, r *http.Request) {
	_, cred, err := decodeCredentialBody(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "凭证格式错误")
		return
	}
	challenge, err := challengeFromCredential(cred)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "凭证格式错误")
		return
	}
	session, ok := takeWaChallenge(challenge, "authenticate")
	if !ok {
		writeErr(w, http.StatusBadRequest, "验证已过期，请重新开始")
		return
	}
	credID, _ := cred["id"].(string)
	if credID == "" {
		writeErr(w, http.StatusBadRequest, "凭证格式错误")
		return
	}
	rows, err := db.ListWebAuthnCredentials()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取凭证失败")
		return
	}
	found := false
	for _, c := range rows {
		if c.CredentialID == credID {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusBadRequest, "未知的指纹凭证")
		return
	}
	user, err := loadWebAuthnUser()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取凭证失败")
		return
	}
	wa, err := newWebAuthn(r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "WebAuthn 初始化失败："+err.Error())
		return
	}
	credReq, err := credentialRequest(r, cred)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "凭证格式错误")
		return
	}
	verified, err := wa.FinishLogin(user, session, credReq)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "指纹验证失败："+err.Error())
		return
	}
	_ = db.UpdateWebAuthnSignCount(credID, int64(verified.Authenticator.SignCount))
	tok := security.NewSession()
	setSessionCookie(w, tok)
	writeOK(w, map[string]interface{}{"token": tok})
}

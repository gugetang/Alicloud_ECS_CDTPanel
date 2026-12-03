// Package oauth mirrors Python app/oauth.py: Google / GitHub OAuth
// login (authorization-code flow).
//
// Flow: login page -> GET /api/auth/oauth/{provider}/login -> 302 to
// the provider -> callback GET /api/auth/oauth/{provider}/callback
// with code & state -> exchange the code for a token, fetch the
// userinfo -> first login binds the identity as admin, later logins
// must match the same identity.
//
// Client ID / secret come from settings (google_oauth_client_id etc.)
// and are passed in by the caller; this package never reads the
// database itself.
package oauth

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Provider is an OAuth provider id.
type Provider string

const (
	// ProviderGoogle is Google (openidconnect userinfo).
	ProviderGoogle Provider = "google"
	// ProviderGitHub is GitHub (api.github.com/user).
	ProviderGitHub Provider = "github"
)

// Providers lists the supported providers.
var Providers = []Provider{ProviderGoogle, ProviderGitHub}

var authorizeURLs = map[Provider]string{
	ProviderGoogle: "https://accounts.google.com/o/oauth2/v2/auth",
	ProviderGitHub: "https://github.com/login/oauth/authorize",
}

var tokenURLs = map[Provider]string{
	ProviderGoogle: "https://oauth2.googleapis.com/token",
	ProviderGitHub: "https://github.com/login/oauth/access_token",
}

var userinfoURLs = map[Provider]string{
	ProviderGoogle: "https://openidconnect.googleapis.com/v1/userinfo",
	ProviderGitHub: "https://api.github.com/user",
}

// Scopes mirrors Python SCOPES.
var Scopes = map[Provider]string{
	ProviderGoogle: "openid email profile",
	ProviderGitHub: "user:email",
}

// stateTTL mirrors Python: states live 10 minutes.
const stateTTL = 10 * time.Minute

type stateRecord struct {
	provider    Provider
	created     time.Time
	redirectURI string
	origin      string
}

// StateRecord is what LoginURL remembered at login time. The
// callback must use the same redirect_uri (GitHub requires the two
// to match) and the same origin for the redirect back.
type StateRecord struct {
	Provider    Provider
	RedirectURI string
	Origin      string
}

// Userinfo is the normalised identity returned by FetchUserinfo.
type Userinfo struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// Service holds the in-memory state store (10 minutes, single-use)
// and the HTTP client for token/userinfo calls.
type Service struct {
	mu         sync.Mutex
	states     map[string]stateRecord
	HTTPClient *http.Client
}

// New creates an OAuth Service.
func New() *Service {
	return &Service{
		states:     map[string]stateRecord{},
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}
}

func checkProvider(provider Provider) error {
	if _, ok := authorizeURLs[provider]; !ok {
		return fmt.Errorf("不支持的 OAuth 渠道：%s", provider)
	}
	return nil
}

// LoginURL builds the provider authorization URL, remembering a
// fresh random state (24 random bytes, url-safe base64) for the
// callback. The returned URL is what the login handler 302s to.
func (s *Service) LoginURL(provider Provider, clientID, redirectURI string) (string, error) {
	if err := checkProvider(provider); err != nil {
		return "", err
	}
	state, err := s.newState(provider, redirectURI)
	if err != nil {
		return "", err
	}
	params := url.Values{}
	params.Set("client_id", clientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", Scopes[provider])
	params.Set("state", state)
	if provider == ProviderGoogle {
		params.Set("access_type", "offline")
		params.Set("prompt", "select_account")
	}
	return authorizeURLs[provider] + "?" + params.Encode(), nil
}

func (s *Service) newState(provider Provider, redirectURI string) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	state := base64.RawURLEncoding.EncodeToString(b)
	origin := ""
	if u, err := url.Parse(redirectURI); err == nil {
		origin = u.Scheme + "://" + u.Host
	}
	s.mu.Lock()
	s.states[state] = stateRecord{
		provider:    provider,
		created:     time.Now(),
		redirectURI: redirectURI,
		origin:      origin,
	}
	s.mu.Unlock()
	return state, nil
}

// ConsumeState consumes a state exactly once. It returns the record
// remembered at login time, or ok=false when the state is unknown,
// belongs to another provider, or is older than 10 minutes.
func (s *Service) ConsumeState(state string, provider Provider) (StateRecord, bool) {
	s.mu.Lock()
	rec, exists := s.states[state]
	if exists {
		delete(s.states, state)
	}
	s.mu.Unlock()
	if !exists {
		return StateRecord{}, false
	}
	if rec.provider != provider {
		return StateRecord{}, false
	}
	if time.Since(rec.created) > stateTTL {
		return StateRecord{}, false
	}
	return StateRecord{Provider: rec.provider, RedirectURI: rec.redirectURI, Origin: rec.origin}, true
}

// ExchangeCode exchanges an authorization code for the provider
// token response (which contains access_token). The redirectURI
// must be the same one used in LoginURL.
func (s *Service) ExchangeCode(provider Provider, code, clientID, clientSecret, redirectURI string) (map[string]interface{}, error) {
	tokenURL, ok := tokenURLs[provider]
	if !ok {
		return nil, fmt.Errorf("不支持的 OAuth 渠道：%s", provider)
	}
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	if provider == ProviderGoogle {
		form.Set("grant_type", "authorization_code")
	}
	req, err := http.NewRequest(http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("换取 access_token 失败：HTTP %d", resp.StatusCode)
	}
	var tok map[string]interface{}
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("换取 access_token 失败：返回不是 JSON")
	}
	access, _ := tok["access_token"].(string)
	if access == "" {
		return nil, fmt.Errorf("换取 access_token 失败")
	}
	return tok, nil
}

// FetchUserinfo fetches the normalised user identity for an access
// token. For GitHub, a hidden public email is supplemented by
// GET /user/emails (primary first, else the first listed).
func (s *Service) FetchUserinfo(provider Provider, accessToken string) (*Userinfo, error) {
	userinfoURL, ok := userinfoURLs[provider]
	if !ok {
		return nil, fmt.Errorf("不支持的 OAuth 渠道：%s", provider)
	}
	info, err := s.getJSON(userinfoURL, accessToken)
	if err != nil {
		return nil, err
	}
	if provider == ProviderGoogle {
		return &Userinfo{
			Sub:   strVal(info["sub"]),
			Email: strVal(info["email"]),
			Name:  firstNonEmpty(strVal(info["name"]), strVal(info["email"])),
		}, nil
	}
	email := strVal(info["email"])
	if email == "" {
		email, _ = s.fetchPrimaryEmail(accessToken)
	}
	return &Userinfo{
		Sub:   strVal(info["id"]),
		Email: email,
		Name:  firstNonEmpty(strVal(info["login"]), strVal(info["name"])),
	}, nil
}

// fetchPrimaryEmail reads https://api.github.com/user/emails and
// returns the primary email (else the first). The response must be
// a JSON list; anything else yields "" without an error.
func (s *Service) fetchPrimaryEmail(accessToken string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, "https://api.github.com/user/emails", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	var list []map[string]interface{}
	if err := json.Unmarshal(body, &list); err != nil {
		return "", nil // not a list: no usable email
	}
	for _, e := range list {
		if primary, _ := e["primary"].(bool); primary {
			if email := strVal(e["email"]); email != "" {
				return email, nil
			}
		}
	}
	if len(list) > 0 {
		return strVal(list[0]["email"]), nil
	}
	return "", nil
}

func (s *Service) getJSON(rawurl, accessToken string) (map[string]interface{}, error) {
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("取用户信息失败：HTTP %d", resp.StatusCode)
	}
	var out map[string]interface{}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("取用户信息失败：返回不是 JSON")
	}
	if out == nil {
		out = map[string]interface{}{}
	}
	return out, nil
}

// strVal stringifies a JSON scalar the way Python str() does for
// the id/sub fields (a numeric GitHub id becomes "12345").
func strVal(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%v", t)
	case bool:
		if t {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprintf("%v", t)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

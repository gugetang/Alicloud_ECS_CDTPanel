package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/aliyun"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/oauth"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

func testOAuthAdapter(t *testing.T) (*oauthAdapter, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir, DBPath: filepath.Join(dir, "cdt.db"), TZ: "Asia/Shanghai", ListenHost: "0.0.0.0", ListenPort: 1999}
	if _, err := db.Connect(cfg.DBPath); err != nil {
		t.Fatal(err)
	}
	if err := db.InitDB(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetSettings(map[string]string{"google_oauth_client_id": "cid", "github_oauth_client_id": "cid2"}); err != nil {
		t.Fatal(err)
	}
	a := &oauthAdapter{svc: oauth.New(), mk: security.NewMasterKey(filepath.Join(dir, "master.key")), cfg: cfg}
	return a, dir
}

// H-C2: redirect_uri comes from the request-derived origin behind a
// reverse proxy; CDT_PUBLIC_ORIGIN wins when set; otherwise the listen
// address is the last resort.
func TestHighC2OAuthOriginFromRequest(t *testing.T) {
	a, _ := testOAuthAdapter(t)
	t.Setenv("CDT_PUBLIC_ORIGIN", "")
	u, err := a.LoginURL("google", "state", "https://cdt.kadi.eu.org")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed.Query().Get("redirect_uri"); got != "https://cdt.kadi.eu.org/api/auth/oauth/google/callback" {
		t.Fatalf("redirect_uri = %q, want the request origin", got)
	}
	// No request origin: listen-address fallback.
	u, err = a.LoginURL("google", "state", "")
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ = url.Parse(u)
	if got := parsed.Query().Get("redirect_uri"); got != "http://127.0.0.1:1999/api/auth/oauth/google/callback" {
		t.Fatalf("redirect_uri = %q, want listen fallback", got)
	}
	// Explicit CDT_PUBLIC_ORIGIN wins over the request origin.
	t.Setenv("CDT_PUBLIC_ORIGIN", "https://panel.example.com/")
	u, err = a.LoginURL("github", "state", "https://cdt.kadi.eu.org")
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ = url.Parse(u)
	if got := parsed.Query().Get("redirect_uri"); got != "https://panel.example.com/api/auth/oauth/github/callback" {
		t.Fatalf("redirect_uri = %q, want CDT_PUBLIC_ORIGIN", got)
	}
}

// H-C3: a legacy single binding only counts for its own provider, and
// unbinding one provider must not clear another provider's legacy.
func TestHighC3LegacyBindingIsPerProvider(t *testing.T) {
	a, _ := testOAuthAdapter(t)
	if err := db.SetFlag("admin_oauth_identity", "google:sub-1"); err != nil {
		t.Fatal(err)
	}
	if !a.HasBinding("google") {
		t.Fatalf("legacy google: binding not recognised for google")
	}
	if a.HasBinding("github") {
		t.Fatalf("legacy google: binding must not count for github")
	}
	if got := a.BoundProviders(); len(got) != 1 || got[0] != "google" {
		t.Fatalf("BoundProviders = %v, want [google]", got)
	}
	// A bare sub (no provider prefix) belongs to no channel.
	if err := db.SetFlag("admin_oauth_identity", "plain-sub"); err != nil {
		t.Fatal(err)
	}
	if a.HasBinding("google") || a.HasBinding("github") {
		t.Fatalf("bare legacy sub must not bind any provider")
	}
	// Unbind google (per-provider flag) while the legacy belongs to
	// github: the github legacy must survive.
	if _, err := db.SetSettings(map[string]string{"admin_password_hash": "x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetFlag("admin_oauth_identity:google", "sub-g"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetFlag("admin_oauth_identity", "github:sub-h"); err != nil {
		t.Fatal(err)
	}
	if err := a.Unbind("google"); err != nil {
		t.Fatal(err)
	}
	if a.HasBinding("github") != true {
		t.Fatalf("unbinding google cleared github's legacy binding")
	}
	if db.GetFlag("admin_oauth_identity") != "github:sub-h" {
		t.Fatalf("legacy flag changed: %q", db.GetFlag("admin_oauth_identity"))
	}
}

// ---- H-C4 ----

type roundTripFuncC4 func(*http.Request) (*http.Response, error)

func (f roundTripFuncC4) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testCloudAdapter(t *testing.T) *cloudAdapter {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir, DBPath: filepath.Join(dir, "cdt.db"), TZ: "Asia/Shanghai"}
	if _, err := db.Connect(cfg.DBPath); err != nil {
		t.Fatal(err)
	}
	if err := db.InitDB(cfg); err != nil {
		t.Fatal(err)
	}
	return &cloudAdapter{mk: security.NewMasterKey(filepath.Join(dir, "master.key"))}
}

// H-C4: SWAS instances are rejected before any cloud call, with the
// SWAS-specific message (not the generic "not bound" one).
func TestHighC4ReplaceEIPRejectsSWAS(t *testing.T) {
	c := testCloudAdapter(t)
	a, err := db.CreateAccount(map[string]interface{}{
		"name": "SWAS1", "access_key_id": "ak", "access_key_secret_enc": "plain-secret",
		"instance_id": "123e4567-e89b-12d3-a456-426614174000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReplaceEIP(context.Background(), a); err == nil || !strings.Contains(err.Error(), "轻量应用服务器没有 EIP") {
		t.Fatalf("SWAS replace err = %v, want the SWAS message", err)
	}
}

// H-C4: rollback releases the new EIP and re-binds the old one only
// when it was actually unbound; otherwise the old EIP is untouched.
func TestHighC4RollbackReplaceEIP(t *testing.T) {
	c := testCloudAdapter(t)
	var actions []string
	rt := roundTripFuncC4(func(r *http.Request) (*http.Response, error) {
		actions = append(actions, r.URL.Query().Get("Action"))
		return &http.Response{StatusCode: 200, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"EipAddresses":{"EipAddress":[]}}`))}, nil
	})
	cl := aliyun.NewClient("ak", "sk", "cn-hongkong", "i-1")
	cl.HTTPClient = &http.Client{Transport: rt}
	note := c.rollbackReplaceEIP(cl, "i-1", "eip-old", "1.1.1.1", "eip-new", true, true)
	if len(actions) < 4 || actions[0] != "UnassociateEipAddress" || actions[1] != "DescribeEipAddresses" ||
		actions[2] != "ReleaseEipAddress" || actions[3] != "AssociateEipAddress" {
		t.Fatalf("rollback actions = %v, want unassociate new -> wait -> release new -> re-bind old", actions)
	}
	for _, want := range []string{"新 EIP 已解绑", "新 EIP 已释放", "旧 EIP 1.1.1.1 已重新绑回"} {
		if !strings.Contains(note, want) {
			t.Fatalf("rollback note %q missing %q", note, want)
		}
	}
	// Old EIP never unbound: no re-bind attempt, note says untouched.
	actions = nil
	note = c.rollbackReplaceEIP(cl, "i-1", "eip-old", "1.1.1.1", "eip-new", false, false)
	if len(actions) != 1 || actions[0] != "ReleaseEipAddress" {
		t.Fatalf("rollback (old untouched) actions = %v, want only release new", actions)
	}
	if !strings.Contains(note, "旧 EIP 1.1.1.1 未动") {
		t.Fatalf("rollback note %q missing 未动", note)
	}
}

type fakeDNSC4 struct {
	fail  bool
	calls int
}

func (f *fakeDNSC4) SetRecord(d *engine.DomainView, ip string) (bool, error) {
	f.calls++
	if f.fail {
		return false, errors.New("fake DNS failure")
	}
	if err := db.UpsertDNSRecord(d.ID, "z", "r", ip, time.Now().Unix()); err != nil {
		return false, err
	}
	return true, nil
}

func (f *fakeDNSC4) CurrentIP(_ *engine.DomainView) (string, bool, error) {
	return "", false, nil
}

// H-C4: refreshDNSForAccount only moves domains served by this account,
// verifies the cached record shows the new IP, and fails the whole
// replacement when a domain does not end up on the new IP.
func TestHighC4RefreshDNSForAccount(t *testing.T) {
	c := testCloudAdapter(t)
	a, err := db.CreateAccount(map[string]interface{}{"name": "A1"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.CreateDomain(map[string]interface{}{"name": "a.example.com", "current_account_id": float64(a.ID), "current_ip": "1.1.1.1"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.CreateDomain(map[string]interface{}{"name": "b.example.com", "current_ip": "9.9.9.9"})
	if err != nil {
		t.Fatal(err)
	}
	_ = other
	dns := &fakeDNSC4{}
	c.dns = dns
	done, err := c.refreshDNSForAccount(a.ID, "2.2.2.2")
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 1 || done[0] != "a.example.com" {
		t.Fatalf("done = %v, want [a.example.com]", done)
	}
	if dns.calls != 1 {
		t.Fatalf("dns calls = %d, want 1 (other domain untouched)", dns.calls)
	}
	rec, _ := db.GetDNSRecord(d.ID)
	if rec == nil || rec.IP != "2.2.2.2" {
		t.Fatalf("dns record = %+v, want ip 2.2.2.2", rec)
	}
	// A domain already on the new IP counts as done without a DNS call.
	if _, err := db.UpdateDomain(d.ID, map[string]interface{}{"current_ip": "3.3.3.3"}); err != nil {
		t.Fatal(err)
	}
	dns.calls = 0
	done, err = c.refreshDNSForAccount(a.ID, "3.3.3.3")
	if err != nil || len(done) != 1 || dns.calls != 0 {
		t.Fatalf("already-new: done=%v err=%v calls=%d", done, err, dns.calls)
	}
	// DNS failure fails the replacement.
	if _, err := db.UpdateDomain(d.ID, map[string]interface{}{"current_ip": "1.1.1.1"}); err != nil {
		t.Fatal(err)
	}
	dns.fail = true
	if _, err := c.refreshDNSForAccount(a.ID, "2.2.2.2"); err == nil || !strings.Contains(err.Error(), "DNS 同步失败") {
		t.Fatalf("dns failure err = %v, want DNS 同步失败", err)
	}
}

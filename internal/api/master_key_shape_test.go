package api

import (
	"path/filepath"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

// N9: master_key shape {status, detail} on /api/settings and
// /api/status, and secret_invalid on account rows (same value as
// needs_secret_reentry, matching Python's secret_invalid).
func TestMasterKeyShape(t *testing.T) {
	s, h := testServer(t)
	rec := doReq(t, h, "POST", "/api/auth/setup", map[string]string{"password": "secret123"}, "")
	if rec.Code != 200 {
		t.Fatalf("setup = %d, %s", rec.Code, rec.Body.String())
	}
	token := decode(t, rec)["token"].(string)

	rec = doReq(t, h, "GET", "/api/settings", nil, token)
	if rec.Code != 200 {
		t.Fatalf("settings = %d, %s", rec.Code, rec.Body.String())
	}
	mk, ok := decode(t, rec)["master_key"].(map[string]interface{})
	if !ok {
		t.Fatalf("settings missing master_key")
	}
	if mk["status"] != "ok" {
		t.Fatalf("settings master_key.status = %v, want ok", mk["status"])
	}
	if _, ok := mk["detail"]; !ok {
		t.Fatalf("settings master_key.detail missing")
	}

	rec = doReq(t, h, "GET", "/api/status", nil, token)
	if rec.Code != 200 {
		t.Fatalf("status = %d, %s", rec.Code, rec.Body.String())
	}
	mk, ok = decode(t, rec)["master_key"].(map[string]interface{})
	if !ok {
		t.Fatalf("status missing master_key")
	}
	if mk["status"] != "ok" || mk["recovered_from_backup"] != false || mk["rotated"] != false {
		t.Fatalf("status master_key = %v", mk)
	}

	// Account with a decryptable secret: secret_invalid false.
	rec = doReq(t, h, "POST", "/api/accounts", map[string]interface{}{"name": "HK-A", "access_key_secret": "LTAI-test"}, token)
	if rec.Code != 201 {
		t.Fatalf("create account = %d, %s", rec.Code, rec.Body.String())
	}
	acc := decode(t, rec)
	if acc["secret_invalid"] != false {
		t.Fatalf("secret_invalid = %v, want false", acc["secret_invalid"])
	}

	// Swap the server master key for a different one: the stored
	// ciphertext no longer decrypts, so secret_invalid must be true.
	dir2 := t.TempDir()
	s.MasterKey = security.NewMasterKey(filepath.Join(dir2, "master.key"))
	if _, err := s.MasterKey.Get(); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, h, "GET", "/api/accounts", nil, token)
	if rec.Code != 200 {
		t.Fatalf("list accounts = %d", rec.Code)
	}
	list := decode(t, rec)["accounts"].([]interface{})
	acc = list[0].(map[string]interface{})
	if acc["secret_invalid"] != true {
		t.Fatalf("after rotation secret_invalid = %v, want true", acc["secret_invalid"])
	}
	if acc["needs_secret_reentry"] != true {
		t.Fatalf("needs_secret_reentry = %v, want true", acc["needs_secret_reentry"])
	}
}

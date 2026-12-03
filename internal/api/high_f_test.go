package api

import (
	"testing"
)

// Auto-backup settings (new feature) + webdav_configured (backup
// dialog password mask): PUT validation, GET round-trip, defaults.
func TestHighFAutoBackupSettings(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.0.9")
	st := func() map[string]interface{} {
		rec := doReqIP(t, h, "GET", "/api/settings", nil, token, "10.0.0.9")
		if rec.Code != 200 {
			t.Fatalf("GET settings = %d: %s", rec.Code, rec.Body.String())
		}
		return decode(t, rec)
	}
	// Defaults: disabled, 02:00 (one hour before the 03:00 cleanup).
	got := st()
	if got["auto_backup_enabled"] != "0" || got["auto_backup_time"] != "02:00" {
		t.Fatalf("defaults: enabled=%v time=%v", got["auto_backup_enabled"], got["auto_backup_time"])
	}
	if got["webdav_configured"] != false {
		t.Fatalf("webdav_configured = %v, want false with no url", got["webdav_configured"])
	}
	// Valid save round-trips.
	rec := doReqIP(t, h, "PUT", "/api/settings", map[string]interface{}{
		"auto_backup_enabled": "1", "auto_backup_time": "03:30",
		"webdav_url": "https://dav.example.com/",
	}, token, "10.0.0.9")
	if rec.Code != 200 {
		t.Fatalf("PUT settings = %d: %s", rec.Code, rec.Body.String())
	}
	got = st()
	if got["auto_backup_enabled"] != "1" || got["auto_backup_time"] != "03:30" {
		t.Fatalf("saved: enabled=%v time=%v", got["auto_backup_enabled"], got["auto_backup_time"])
	}
	if got["webdav_configured"] != true {
		t.Fatalf("webdav_configured = %v, want true with a url", got["webdav_configured"])
	}
	// Illegal time is rejected.
	rec = doReqIP(t, h, "PUT", "/api/settings", map[string]interface{}{"auto_backup_time": "25:99"}, token, "10.0.0.9")
	if rec.Code != 400 {
		t.Fatalf("illegal auto_backup_time = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	// Empty time falls back to the 02:00 default.
	rec = doReqIP(t, h, "PUT", "/api/settings", map[string]interface{}{"auto_backup_time": ""}, token, "10.0.0.9")
	if rec.Code != 200 {
		t.Fatalf("empty auto_backup_time = %d: %s", rec.Code, rec.Body.String())
	}
	if got := st(); got["auto_backup_time"] != "02:00" {
		t.Fatalf("empty time stored as %v, want 02:00", got["auto_backup_time"])
	}
}

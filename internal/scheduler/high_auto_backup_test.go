package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// Auto-backup (new feature, no Python equivalent): trigger at the
// configured time, once per day, only when enabled; skip (once) when
// WebDAV is not configured; a failed upload is logged once per day.
func TestMaybeAutoBackupDaily(t *testing.T) {
	setupTestDB(t)
	loc := time.FixedZone("CST", 8*3600)
	settings := testSettings()
	settings["auto_backup_enabled"] = "1"
	settings["auto_backup_time"] = "02:00"
	settings["webdav_url"] = "https://dav.example.com/"
	calls := 0
	s := &Scheduler{Settings: settings, AutoBackup: func(ctx context.Context) (map[string]interface{}, error) {
		calls++
		return map[string]interface{}{"size": 1234}, nil
	}}
	defer func() { _ = db.DeleteFlag("auto_backup_done") }()
	// Before the time: no trigger.
	if s.maybeAutoBackupDaily(settings, time.Date(2026, 12, 3, 1, 59, 0, 0, loc)) {
		t.Fatalf("must not trigger before 02:00")
	}
	if calls != 0 {
		t.Fatalf("calls = %d, want 0", calls)
	}
	// At the time: triggers once.
	if !s.maybeAutoBackupDaily(settings, time.Date(2026, 12, 3, 2, 0, 0, 0, loc)) {
		t.Fatalf("must trigger at 02:00")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	// Same day again: no second trigger.
	if s.maybeAutoBackupDaily(settings, time.Date(2026, 12, 3, 2, 30, 0, 0, loc)) {
		t.Fatalf("must trigger only once per day")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	// Next day: triggers again.
	_ = db.DeleteFlag("auto_backup_done")
	if !s.maybeAutoBackupDaily(settings, time.Date(2026, 12, 4, 2, 0, 0, 0, loc)) {
		t.Fatalf("must trigger next day")
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	// Disabled: no trigger.
	_ = db.DeleteFlag("auto_backup_done")
	settings["auto_backup_enabled"] = "0"
	if s.maybeAutoBackupDaily(settings, time.Date(2026, 12, 5, 2, 0, 0, 0, loc)) {
		t.Fatalf("disabled must not trigger")
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	// No WebDAV: skipped (flag set, one event), AutoBackup not called.
	settings["auto_backup_enabled"] = "1"
	settings["webdav_url"] = ""
	if !s.maybeAutoBackupDaily(settings, time.Date(2026, 12, 6, 2, 0, 0, 0, loc)) {
		t.Fatalf("no-webdav day must still mark done")
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (no-webdav must not call AutoBackup)", calls)
	}
	// Failure: error event, still once per day.
	_ = db.DeleteFlag("auto_backup_done")
	settings["webdav_url"] = "https://dav.example.com/"
	s.AutoBackup = func(ctx context.Context) (map[string]interface{}, error) {
		calls++
		return nil, errors.New("upload boom")
	}
	if !s.maybeAutoBackupDaily(settings, time.Date(2026, 12, 7, 2, 0, 0, 0, loc)) {
		t.Fatalf("failed run must still mark done")
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
	evs, err := db.ListEvents(100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		if e.Title == "自动备份失败" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no 自动备份失败 event recorded")
	}
}

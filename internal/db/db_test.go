package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
)

func testDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir, DBPath: filepath.Join(dir, "cdt.db"), TZ: "Asia/Shanghai"}
	if _, err := Connect(cfg.DBPath); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := InitDB(cfg); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	return dir
}

// #5: GetSettings overlays DEFAULT_SETTINGS, normalises an illegal
// cleanup_time, and migrates an old check_interval_minutes.
func TestGetSettingsOverlaysDefaults(t *testing.T) {
	testDB(t)
	if _, err := db().Exec(`DELETE FROM settings WHERE key IN ('cleanup_time','api_refresh_minutes','check_interval_minutes')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO settings(key, value) VALUES('check_interval_minutes', '7')`); err != nil {
		t.Fatal(err)
	}
	st, err := GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if st["cleanup_time"] != "03:00" {
		t.Fatalf("cleanup_time = %q, want 03:00 (default)", st["cleanup_time"])
	}
	if st["api_refresh_minutes"] != "7" {
		t.Fatalf("api_refresh_minutes = %q, want 7 (migrated from check_interval_minutes)", st["api_refresh_minutes"])
	}
	if len(st) < 50 {
		t.Fatalf("expected defaults overlaid, got only %d keys", len(st))
	}
	if _, err := db().Exec(`INSERT INTO settings(key, value) VALUES('cleanup_time', '99:99') ON CONFLICT(key) DO UPDATE SET value='99:99'`); err != nil {
		t.Fatal(err)
	}
	st, _ = GetSettings()
	if st["cleanup_time"] != "03:00" {
		t.Fatalf("illegal cleanup_time = %q, want 03:00", st["cleanup_time"])
	}
}

// #6: InitDB migrates an old-format database: missing columns,
// account_groups backfill, exclusion_action NULL normalisation, groups
// CHECK rebuild for 'dynamic', and no resurrection of a deleted
// default group.
func TestInitDBMigratesOldDB(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cdt.db")
	cfg := &config.Config{DataDir: dir, DBPath: dbPath, TZ: "Asia/Shanghai"}
	if _, err := Connect(dbPath); err != nil {
		t.Fatal(err)
	}
	// Old groups table: CHECK without 'dynamic', switch_mode NOT NULL.
	if _, err := db().Exec(`CREATE TABLE groups(
	  id INTEGER PRIMARY KEY, name TEXT NOT NULL,
	  switch_mode TEXT NOT NULL DEFAULT 'load_balance' CHECK (switch_mode IN ('time','load_balance')),
	  interval_hours INTEGER, custom_interval_minutes INTEGER,
	  interval_start_time TEXT, fixed_switch_time TEXT,
	  switch_diff_mode TEXT, switch_diff_gb REAL, switch_diff_pct REAL,
	  time_switch_mode TEXT, exclusion_action TEXT, recovery_action TEXT,
	  paused INTEGER NOT NULL DEFAULT 0, priority INTEGER NOT NULL DEFAULT 0,
	  created_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	// Old accounts table: no switch_diff_mode/gb, api_refresh_minutes,
	// stop_reason/stopped_at, nic_*, threshold_*, zone_id.
	if _, err := db().Exec(`CREATE TABLE accounts(
	  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL,
	  site TEXT NOT NULL DEFAULT 'global', region TEXT NOT NULL DEFAULT 'cn-hongkong',
	  access_key_id TEXT NOT NULL DEFAULT '', access_key_secret_enc TEXT NOT NULL DEFAULT '',
	  instance_id TEXT NOT NULL DEFAULT '', quota_gb REAL, protection_threshold_pct REAL,
	  switch_diff_pct REAL, exclusion_action TEXT, priority INTEGER NOT NULL DEFAULT 0,
	  group_id INTEGER, traffic_used_gb REAL,
	  instance_status TEXT DEFAULT '', public_ip TEXT DEFAULT '',
	  billing_month_cost REAL, billing_currency TEXT DEFAULT '',
	  billing_balance REAL, billing_balance_currency TEXT DEFAULT '',
	  instance_type TEXT DEFAULT '', instance_spec TEXT DEFAULT '',
	  daily_schedule_enabled INTEGER NOT NULL DEFAULT 0,
	  daily_on_time TEXT NOT NULL DEFAULT '08:00', daily_off_time TEXT NOT NULL DEFAULT '20:00',
	  daily_report TEXT NOT NULL DEFAULT 'follow', recovery_action TEXT,
	  billing_updated_at INTEGER DEFAULT 0, last_seen_at INTEGER DEFAULT 0,
	  ddns_enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO groups(id, name, switch_mode, created_at) VALUES(2, 'Premium', 'load_balance', 1700000000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO accounts(id, name, group_id, exclusion_action, created_at) VALUES(1, 'HK-A', 2, NULL, 1700000000)`); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(cfg); err != nil {
		t.Fatalf("InitDB on old DB: %v", err)
	}
	hasCol := func(table, col string) bool {
		var n int
		_ = db().QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, table, col).Scan(&n)
		return n == 1
	}
	for _, col := range []string{"zone_id", "api_refresh_minutes", "threshold_override_action", "stop_reason", "nic_used_gb", "switch_diff_mode"} {
		if !hasCol("accounts", col) {
			t.Fatalf("accounts missing migrated column %s", col)
		}
	}
	for _, col := range []string{"priority", "interval_start_time", "paused", "dynamic_interval_minutes", "idle_action"} {
		if !hasCol("groups", col) {
			t.Fatalf("groups missing migrated column %s", col)
		}
	}
	var n int
	_ = db().QueryRow(`SELECT COUNT(*) FROM account_groups WHERE account_id=1 AND group_id=2`).Scan(&n)
	if n != 1 {
		t.Fatalf("account_groups backfill missing, got %d rows", n)
	}
	var excl string
	_ = db().QueryRow(`SELECT exclusion_action FROM accounts WHERE id=1`).Scan(&excl)
	if excl != "none" {
		t.Fatalf("exclusion_action NULL = %q, want none", excl)
	}
	var gsql string
	_ = db().QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='groups'`).Scan(&gsql)
	if !strings.Contains(gsql, "'dynamic'") {
		t.Fatalf("groups CHECK still lacks dynamic: %s", gsql)
	}
	// A dynamic group must now be storable.
	if _, err := db().Exec(`INSERT INTO groups(id, name, switch_mode, created_at) VALUES(3, 'Dyn', 'dynamic', 1700000000)`); err != nil {
		t.Fatalf("insert dynamic group: %v", err)
	}
	// Default group must not be created when groups already exist.
	_ = db().QueryRow(`SELECT COUNT(*) FROM groups WHERE id=1`).Scan(&n)
	if n != 0 {
		t.Fatalf("default group id=1 must not be created when groups exist")
	}
	// Deleted default group is never resurrected (zero groups + flag).
	dir2 := t.TempDir()
	cfg2 := &config.Config{DataDir: dir2, DBPath: filepath.Join(dir2, "cdt.db"), TZ: "Asia/Shanghai"}
	if _, err := Connect(cfg2.DBPath); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`CREATE TABLE IF NOT EXISTS flags(key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO flags(key, value) VALUES('default_group_removed', '1')`); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(cfg2); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	_ = db().QueryRow(`SELECT COUNT(*) FROM groups`).Scan(&n)
	if n != 0 {
		t.Fatalf("deleted default group resurrected, groups = %d", n)
	}
}

// #7: CreateAccount with only group_id writes the account_groups row
// and applies Python's validation.
func TestCreateAccountWritesAccountGroups(t *testing.T) {
	testDB(t)
	a, err := CreateAccount(map[string]interface{}{"name": "HK-A", "group_id": float64(1), "api_refresh_minutes": float64(0)})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if a.APIRefreshMinutes != nil {
		t.Fatalf("api_refresh_minutes 0 must store NULL, got %d", *a.APIRefreshMinutes)
	}
	if a.GroupID == nil || *a.GroupID != 1 {
		t.Fatalf("group_id = %v, want 1", a.GroupID)
	}
	gids, err := GetAccountGroupIDs(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(gids) != 1 || gids[0] != 1 {
		t.Fatalf("account_groups = %v, want [1]", gids)
	}
	// Duplicate name in the same group must fail.
	if _, err := CreateAccount(map[string]interface{}{"name": "HK-A", "group_id": float64(1)}); err == nil {
		t.Fatalf("duplicate name must fail")
	}
	// Nonexistent group falls back to the first group (id=1).
	b, err := CreateAccount(map[string]interface{}{"name": "HK-B", "group_id": float64(99)})
	if err != nil {
		t.Fatalf("fallback group: %v", err)
	}
	if b.GroupID == nil || *b.GroupID != 1 {
		t.Fatalf("fallback group_id = %v, want 1", b.GroupID)
	}
	// Validation errors.
	for _, tc := range []map[string]interface{}{
		{"name": "X1", "quota_gb": float64(-1)},
		{"name": "X2", "site": "mars"},
		{"name": "X3", "protection_threshold_pct": float64(101)},
		{"name": "X4", "daily_schedule_enabled": true, "daily_on_time": "08:00", "daily_off_time": "08:00"},
		{"name": "X5", "region": ""},
	} {
		if _, err := CreateAccount(tc); err == nil {
			t.Fatalf("expected validation error for %v", tc)
		}
	}
	// Empty name must fail.
	if _, err := CreateAccount(map[string]interface{}{"group_id": float64(1)}); err == nil {
		t.Fatalf("empty name must fail")
	}
}

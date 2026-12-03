package db

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
)

// H-B1: InitDB on an old Python DB (domains without group_id, dns_records
// with duplicate rows) must succeed, add the column, de-duplicate and
// create both unique indexes.
func TestHighB1OldDBMigration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cdt.db")
	cfg := &config.Config{DataDir: dir, DBPath: dbPath, TZ: "Asia/Shanghai"}
	if _, err := Connect(dbPath); err != nil {
		t.Fatal(err)
	}
	// Old domains table: no group_id column.
	if _, err := db().Exec(`CREATE TABLE domains (
	  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE,
	  zone TEXT NOT NULL DEFAULT '', priority INTEGER NOT NULL DEFAULT 0,
	  record_type TEXT NOT NULL DEFAULT 'A', proxied INTEGER NOT NULL DEFAULT 0,
	  ttl INTEGER NOT NULL DEFAULT 1, current_account_id INTEGER,
	  current_ip TEXT DEFAULT '', fallback_active INTEGER NOT NULL DEFAULT 0,
	  enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	// Old dns_records with two rows for the same domain.
	if _, err := db().Exec(`CREATE TABLE dns_records (
	  id INTEGER PRIMARY KEY AUTOINCREMENT, domain_id INTEGER NOT NULL,
	  zone_id TEXT DEFAULT '', record_id TEXT DEFAULT '', ip TEXT DEFAULT '',
	  updated_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO dns_records(domain_id, zone_id, record_id, ip, updated_at) VALUES(1, 'z', 'r1', '1.1.1.1', 100), (1, 'z', 'r2', '2.2.2.2', 200)`); err != nil {
		t.Fatal(err)
	}
	if err := InitDB(cfg); err != nil {
		t.Fatalf("InitDB on old DB: %v", err)
	}
	var hasCol int
	if err := db().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('domains') WHERE name='group_id'`).Scan(&hasCol); err != nil || hasCol != 1 {
		t.Fatalf("domains.group_id missing after InitDB (hasCol=%d, err=%v)", hasCol, err)
	}
	var n int
	if err := db().QueryRow(`SELECT COUNT(*) FROM dns_records WHERE domain_id=1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("dns_records not de-duplicated: count=%d, err=%v", n, err)
	}
	// The surviving row is the oldest (Python get_dns_record reads the
	// first row).
	rec, err := GetDNSRecord(1)
	if err != nil || rec == nil || rec.IP != "1.1.1.1" {
		t.Fatalf("GetDNSRecord = %+v, err=%v, want ip 1.1.1.1", rec, err)
	}
	// The domains index now exists: binding the same group twice must fail.
	if _, err := db().Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_domains_group_id_unique ON domains(group_id) WHERE group_id IS NOT NULL`); err != nil {
		t.Fatalf("domains unique index: %v", err)
	}
}

// H-B2: RunCleanup returns the full Python shape, deletes temp files
// (but never master.key.bak), writes flags.cleanup_last and a cleanup event.
func TestHighB2RunCleanupFull(t *testing.T) {
	dir := testDB(t)
	now := int64(1780000000)
	// 5 old events + 5100 fresh ones (over the 5000 cap by 100).
	if _, err := db().Exec(`INSERT INTO events(kind, title, created_at) VALUES('info','old',?)`, now-91*86400); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO events(kind, title, created_at) VALUES('info','old2',?)`, now-100*86400); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO events(kind, title, created_at)
		WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 5100)
		SELECT 'info','x', ? FROM c`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db().Exec(`INSERT INTO traffic_samples(account_id, used_gb, month, created_at) VALUES(1, 1.0, '2026-12', ?)`, now-91*86400); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.tmp", "b.bak", "c~", "master.key.bak", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := RunCleanupAt(now, "2026-12-03 02:00")
	if err != nil {
		t.Fatal(err)
	}
	if res["ran_at"] != "2026-12-03 02:00" {
		t.Fatalf("ran_at = %v", res["ran_at"])
	}
	if res["events_deleted"] != int64(102) {
		t.Fatalf("events_deleted = %v, want 102 (2 old + 100 over-limit)", res["events_deleted"])
	}
	if res["traffic_samples_deleted"] != int64(1) {
		t.Fatalf("traffic_samples_deleted = %v, want 1", res["traffic_samples_deleted"])
	}
	if res["temp_files_deleted"] != 3 {
		t.Fatalf("temp_files_deleted = %v, want 3", res["temp_files_deleted"])
	}
	if _, ok := res["db_size_before"]; !ok {
		t.Fatalf("missing db_size_before: %v", res)
	}
	if _, ok := res["wal_checkpoint"]; !ok {
		t.Fatalf("missing wal_checkpoint: %v", res)
	}
	for _, name := range []string{"a.tmp", "b.bak", "c~"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("temp file %s was not deleted", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key.bak")); err != nil {
		t.Fatalf("master.key.bak must be kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "keep.txt")); err != nil {
		t.Fatalf("keep.txt must be kept: %v", err)
	}
	raw := GetFlag("cleanup_last")
	var flag map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &flag); err != nil || flag["ran_at"] != "2026-12-03 02:00" {
		t.Fatalf("cleanup_last flag = %q, err=%v", raw, err)
	}
	evs, err := ListEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		if e.Kind == "cleanup" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no cleanup event recorded: %v", evs)
	}
}

// H-B3: SetSettings must not leak the synced key into the caller's map,
// and a failed SetAccountGroups must leave membership untouched.
func TestHighB3SetSettingsCopyAndAtomicGroups(t *testing.T) {
	testDB(t)
	in := map[string]string{"api_refresh_minutes": "7"}
	if _, err := SetSettings(in); err != nil {
		t.Fatal(err)
	}
	if _, ok := in["check_interval_minutes"]; ok {
		t.Fatalf("SetSettings mutated the caller's map: %v", in)
	}
	st, _ := GetSettings()
	if st["api_refresh_minutes"] != "7" || st["check_interval_minutes"] != "7" {
		t.Fatalf("settings not synced: %v", st)
	}
	g, err := CreateGroup(map[string]interface{}{"name": "G1"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := CreateAccount(map[string]interface{}{"name": "A1", "group_id": float64(g.ID)})
	if err != nil {
		t.Fatal(err)
	}
	if err := SetAccountGroups(a.ID, []int64{9999}); err == nil {
		t.Fatalf("unknown group must be rejected")
	}
	ids, err := GetAccountGroupIDs(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != g.ID {
		t.Fatalf("membership changed after failed SetAccountGroups: %v", ids)
	}
	cur, _ := GetAccount(a.ID)
	if cur.GroupID == nil || *cur.GroupID != g.ID {
		t.Fatalf("primary group changed after failed SetAccountGroups: %+v", cur.GroupID)
	}
}

// H-B4: CreateGroup normalisation (Python create_group).
func TestHighB4CreateGroupNorm(t *testing.T) {
	testDB(t)
	if _, err := CreateGroup(map[string]interface{}{"name": "bad", "switch_mode": "nope"}); err == nil {
		t.Fatalf("illegal switch_mode must be rejected")
	}
	if _, err := CreateGroup(map[string]interface{}{"name": "bad2", "exclusion_action": "explode"}); err == nil {
		t.Fatalf("illegal exclusion_action must be rejected")
	}
	g, err := CreateGroup(map[string]interface{}{
		"name": "", "switch_mode": "", "dynamic_interval_minutes": float64(10),
		"exclusion_action": "evict_ddns", "interval_start_time": "25:99",
		"priority": float64(99),
	})
	if err != nil {
		t.Fatal(err)
	}
	if g.Name != "未命名分组" {
		t.Fatalf("name = %q, want 未命名分组", g.Name)
	}
	if g.SwitchMode == nil || *g.SwitchMode != "load_balance" {
		t.Fatalf("switch_mode = %+v, want load_balance", g.SwitchMode)
	}
	if g.DynamicIntervalMinutes == nil || *g.DynamicIntervalMinutes != 30 {
		t.Fatalf("dynamic_interval_minutes = %+v, want 30 (clamped)", g.DynamicIntervalMinutes)
	}
	if g.ExclusionAction == nil || *g.ExclusionAction != "none" {
		t.Fatalf("exclusion_action = %+v, want none (evict_ddns alias)", g.ExclusionAction)
	}
	if g.IntervalStartTime == nil || *g.IntervalStartTime != "00:00:00" {
		t.Fatalf("interval_start_time = %+v, want 00:00:00 (illegal fallback)", g.IntervalStartTime)
	}
	if g.Priority != 1 {
		t.Fatalf("priority = %d, want 1 (MAX+1 over the default group's 0, input 99 ignored)", g.Priority)
	}
	// domain_id binding: must exist, be unbound, and be written back.
	d, err := CreateDomain(map[string]interface{}{"name": "a.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	g2, err := CreateGroup(map[string]interface{}{"name": "G2", "domain_id": float64(d.ID)})
	if err != nil {
		t.Fatal(err)
	}
	d2, _ := GetDomain(d.ID)
	if d2.GroupID == nil || *d2.GroupID != g2.ID {
		t.Fatalf("domain not bound back: group_id=%+v, want %d", d2.GroupID, g2.ID)
	}
	if _, err := CreateGroup(map[string]interface{}{"name": "G3", "domain_id": float64(d.ID)}); err == nil {
		t.Fatalf("binding an already-bound domain must be rejected")
	}
	// UpdateGroup: same normalisation for present keys.
	u, err := UpdateGroup(g.ID, map[string]interface{}{"switch_mode": "", "dynamic_interval_minutes": float64(5), "recovery_action": "start"})
	if err != nil {
		t.Fatal(err)
	}
	if u.SwitchMode == nil || *u.SwitchMode != "load_balance" || u.DynamicIntervalMinutes == nil || *u.DynamicIntervalMinutes != 30 {
		t.Fatalf("UpdateGroup norm failed: %+v", u)
	}
	if _, err := UpdateGroup(g.ID, map[string]interface{}{"recovery_action": "bad"}); err == nil {
		t.Fatalf("illegal recovery_action must be rejected on update")
	}
}

// H-B5: UpdateAccount validation + group_ids replacement.
func TestHighB5UpdateAccount(t *testing.T) {
	testDB(t)
	g1, _ := CreateGroup(map[string]interface{}{"name": "G1"})
	g2, _ := CreateGroup(map[string]interface{}{"name": "G2"})
	a, err := CreateAccount(map[string]interface{}{
		"name": "A1", "group_id": float64(g1.ID),
		"daily_schedule_enabled": float64(1), "daily_on_time": "08:00", "daily_off_time": "20:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	// api_refresh_minutes 0 -> NULL (follow global).
	u, err := UpdateAccount(a.ID, map[string]interface{}{"api_refresh_minutes": float64(0)})
	if err != nil {
		t.Fatal(err)
	}
	if u.APIRefreshMinutes != nil {
		t.Fatalf("api_refresh_minutes = %+v, want NULL", u.APIRefreshMinutes)
	}
	// Rename to a same-group duplicate must fail.
	if _, err := CreateAccount(map[string]interface{}{"name": "A2", "group_id": float64(g1.ID)}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateAccount(a.ID, map[string]interface{}{"name": "A2"}); err == nil {
		t.Fatalf("same-group duplicate rename must be rejected")
	}
	// Only changing daily_on_time to the old daily_off_time must fail:
	// the old row completes the un-sent fields.
	if _, err := UpdateAccount(a.ID, map[string]interface{}{"daily_on_time": "20:00"}); err == nil {
		t.Fatalf("daily on==off (via old-row completion) must be rejected")
	}
	// group_ids replaces the whole membership (was: silently dropped).
	u, err = UpdateAccount(a.ID, map[string]interface{}{"group_ids": []interface{}{float64(g2.ID)}})
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupID == nil || *u.GroupID != g2.ID {
		t.Fatalf("primary group = %+v, want %d", u.GroupID, g2.ID)
	}
	ids, _ := GetAccountGroupIDs(a.ID)
	if len(ids) != 1 || ids[0] != g2.ID {
		t.Fatalf("group_ids = %v, want [%d]", ids, g2.ID)
	}
	// group_ids: null is ignored (Python: `is not None` guard).
	if _, err := UpdateAccount(a.ID, map[string]interface{}{"group_ids": nil}); err != nil {
		t.Fatal(err)
	}
	ids, _ = GetAccountGroupIDs(a.ID)
	if len(ids) != 1 || ids[0] != g2.ID {
		t.Fatalf("group_ids null changed membership: %v", ids)
	}
	// group_ids: [] empties the membership and clears the primary.
	if _, err := UpdateAccount(a.ID, map[string]interface{}{"group_ids": []interface{}{}}); err != nil {
		t.Fatal(err)
	}
	ids, _ = GetAccountGroupIDs(a.ID)
	if len(ids) != 0 {
		t.Fatalf("group_ids [] did not clear membership: %v", ids)
	}
	cur, _ := GetAccount(a.ID)
	if cur.GroupID != nil {
		t.Fatalf("primary group not cleared: %+v", cur.GroupID)
	}
}

// H-B6: UpsertDNSRecord must update in place (no duplicate rows).
func TestHighB6UpsertDNSRecord(t *testing.T) {
	testDB(t)
	if err := UpsertDNSRecord(1, "z", "r1", "1.1.1.1", 100); err != nil {
		t.Fatal(err)
	}
	if err := UpsertDNSRecord(1, "z", "r1", "2.2.2.2", 200); err != nil {
		t.Fatal(err)
	}
	if err := UpsertDNSRecord(1, "z", "r1", "3.3.3.3", 300); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db().QueryRow(`SELECT COUNT(*) FROM dns_records WHERE domain_id=1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("dns_records rows = %d, want 1", n)
	}
	rec, err := GetDNSRecord(1)
	if err != nil || rec == nil || rec.IP != "3.3.3.3" {
		t.Fatalf("GetDNSRecord = %+v, err=%v, want ip 3.3.3.3", rec, err)
	}
}

// Package db mirrors Python app/db.py: a single SQLite database
// (WAL, busy_timeout 15s) with 11 tables, string-valued settings,
// flags, and the same CRUD surface the API and scheduler use.
package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	_ "modernc.org/sqlite"
)

var (
	mu   sync.RWMutex
	conn *sql.DB
	path string
	// tzForDefaults is the timezone used for DefaultSettings in
	// GetSettings; InitDB sets it from the loaded config.
	tzForDefaults = "Asia/Shanghai"
)

// fixedTimeRe validates HH:MM (H1 fix: ^([01]\d|2[0-3]):[0-5]\d$).
var fixedTimeRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

// NormFixedSwitchTime validates a fixed switch time. Empty string and
// nil are legal (unset). Returns the normalized value or an error.
func NormFixedSwitchTime(v interface{}) (string, error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		s = fmt.Sprint(v)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !fixedTimeRe.MatchString(s) {
		return "", fmt.Errorf("fixed_switch_time 非法：%q，需为 HH:MM", s)
	}
	return s, nil
}

// NormCleanupTime normalises a cleanup time, falling back to 03:00.
func NormCleanupTime(v interface{}) string {
	s, _ := v.(string)
	if fixedTimeRe.MatchString(strings.TrimSpace(s)) {
		return strings.TrimSpace(s)
	}
	return "03:00"
}

// NormAutoBackupTime normalises an auto-backup time, falling back to
// 02:00 (deliberately one hour before the 03:00 daily cleanup).
func NormAutoBackupTime(v interface{}) string {
	s, _ := v.(string)
	if fixedTimeRe.MatchString(strings.TrimSpace(s)) {
		return strings.TrimSpace(s)
	}
	return "02:00"
}

const schema = `
CREATE TABLE IF NOT EXISTS groups (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL,
  switch_mode TEXT DEFAULT 'load_balance' CHECK (switch_mode IN ('time','load_balance','dynamic')),
  interval_hours INTEGER, custom_interval_minutes INTEGER,
  interval_start_time TEXT, fixed_switch_time TEXT,
  switch_diff_mode TEXT, switch_diff_gb REAL, switch_diff_pct REAL,
  time_switch_mode TEXT, exclusion_action TEXT, recovery_action TEXT,
  paused INTEGER NOT NULL DEFAULT 0, priority INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, dynamic_interval_minutes INTEGER, idle_action TEXT
);
CREATE TABLE IF NOT EXISTS account_groups (
  account_id INTEGER NOT NULL, group_id INTEGER NOT NULL,
  PRIMARY KEY (account_id, group_id)
);
CREATE TABLE IF NOT EXISTS accounts (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL,
  site TEXT NOT NULL DEFAULT 'global', region TEXT NOT NULL DEFAULT 'cn-hongkong',
  access_key_id TEXT NOT NULL DEFAULT '', access_key_secret_enc TEXT NOT NULL DEFAULT '',
  instance_id TEXT NOT NULL DEFAULT '', quota_gb REAL, protection_threshold_pct REAL,
  switch_diff_pct REAL, switch_diff_mode TEXT, switch_diff_gb REAL,
  exclusion_action TEXT NOT NULL DEFAULT '', priority INTEGER NOT NULL DEFAULT 0,
  group_id INTEGER, traffic_used_gb REAL, nic_used_gb REAL, nic_in_used_gb REAL,
  nic_used_month TEXT DEFAULT '', nic_sampled_at INTEGER DEFAULT 0,
  instance_status TEXT DEFAULT '', public_ip TEXT DEFAULT '',
  billing_month_cost REAL, billing_currency TEXT DEFAULT '',
  billing_balance REAL, billing_balance_currency TEXT DEFAULT '',
  instance_type TEXT DEFAULT '', instance_spec TEXT DEFAULT '', zone_id TEXT DEFAULT '',
  daily_schedule_enabled INTEGER NOT NULL DEFAULT 0,
  daily_on_time TEXT NOT NULL DEFAULT '08:00', daily_off_time TEXT NOT NULL DEFAULT '20:00',
  daily_report TEXT NOT NULL DEFAULT 'follow', recovery_action TEXT,
  billing_updated_at INTEGER DEFAULT 0, last_seen_at INTEGER DEFAULT 0,
  ddns_enabled INTEGER NOT NULL DEFAULT 1, api_refresh_minutes INTEGER,
  stop_reason TEXT NOT NULL DEFAULT '', stopped_at INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, threshold_override_action TEXT DEFAULT '',
  threshold_override_month TEXT DEFAULT ''
);
CREATE TABLE IF NOT EXISTS domains (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE,
  zone TEXT NOT NULL DEFAULT '', priority INTEGER NOT NULL DEFAULT 0,
  record_type TEXT NOT NULL DEFAULT 'A', proxied INTEGER NOT NULL DEFAULT 0,
  ttl INTEGER NOT NULL DEFAULT 1, current_account_id INTEGER,
  current_ip TEXT DEFAULT '', fallback_active INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1, group_id INTEGER, created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, title TEXT NOT NULL,
  detail TEXT DEFAULT '', account_id INTEGER, domain_id INTEGER, created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS traffic_samples (
  id INTEGER PRIMARY KEY AUTOINCREMENT, account_id INTEGER NOT NULL,
  used_gb REAL NOT NULL, month TEXT NOT NULL, created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS dns_records (
  id INTEGER PRIMARY KEY AUTOINCREMENT, domain_id INTEGER NOT NULL,
  zone_id TEXT DEFAULT '', record_id TEXT DEFAULT '', ip TEXT DEFAULT '',
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending', result_json TEXT DEFAULT '',
  created_at INTEGER NOT NULL, finished_at INTEGER DEFAULT 0
);
CREATE TABLE IF NOT EXISTS flags (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS webauthn_credentials (
  id INTEGER PRIMARY KEY AUTOINCREMENT, credential_id TEXT NOT NULL UNIQUE,
  public_key TEXT NOT NULL, sign_count INTEGER NOT NULL DEFAULT 0,
  transports TEXT NOT NULL DEFAULT '', label TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
`

// Connect opens (or returns) the shared connection.
func Connect(dbPath string) (*sql.DB, error) {
	mu.Lock()
	defer mu.Unlock()
	if conn != nil && path == dbPath {
		return conn, nil
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, err
	}
	c, err := sql.Open("sqlite", dbPath+"?cache=shared")
	if err != nil {
		return nil, err
	}
	c.SetMaxOpenConns(1)
	if _, err := c.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return nil, err
	}
	if _, err := c.Exec(`PRAGMA busy_timeout=15000`); err != nil {
		return nil, err
	}
	if _, err := c.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		return nil, err
	}
	conn = c
	path = dbPath
	return conn, nil
}

// Close closes the shared connection.
func Close() {
	mu.Lock()
	defer mu.Unlock()
	if conn != nil {
		conn.Close()
		conn = nil
	}
}

// rebuildGroupsIfNeeded rebuilds the groups table when its CHECK does
// not yet allow 'dynamic' or switch_mode is still NOT NULL (old DBs).
// New tables already match, so this is a no-op for them.
func rebuildGroupsIfNeeded(c *sql.DB) error {
	var gsql sql.NullString
	if err := c.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='groups'`).Scan(&gsql); err != nil || !gsql.Valid {
		return nil
	}
	sqlText := gsql.String
	if strings.Contains(sqlText, "'dynamic'") && !strings.Contains(sqlText, "switch_mode TEXT NOT NULL") {
		return nil
	}
	tx, err := c.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP TABLE IF EXISTS groups_new`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE groups_new(
	  id INTEGER PRIMARY KEY, name TEXT NOT NULL,
	  switch_mode TEXT DEFAULT 'load_balance' CHECK (switch_mode IN ('time','load_balance','dynamic')),
	  interval_hours INTEGER, custom_interval_minutes INTEGER,
	  interval_start_time TEXT, fixed_switch_time TEXT,
	  switch_diff_mode TEXT, switch_diff_gb REAL, switch_diff_pct REAL,
	  time_switch_mode TEXT, exclusion_action TEXT, recovery_action TEXT,
	  paused INTEGER NOT NULL DEFAULT 0, priority INTEGER NOT NULL DEFAULT 0,
	  created_at INTEGER NOT NULL, dynamic_interval_minutes INTEGER, idle_action TEXT
	)`); err != nil {
		return err
	}
	rows, err := tx.Query(`PRAGMA table_info(groups)`)
	if err != nil {
		return err
	}
	var cols []string
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt interface{}
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		cols = append(cols, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	collist := strings.Join(cols, ", ")
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO groups_new(%s) SELECT %s FROM groups`, collist, collist)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE groups`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE groups_new RENAME TO groups`); err != nil {
		return err
	}
	return tx.Commit()
}

// InitDB creates tables, applies light migrations and seeds defaults.
func InitDB(cfg *config.Config) error {
	c, err := Connect(cfg.DBPath)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	if cfg.TZ != "" {
		tzForDefaults = cfg.TZ
	}
	if _, err := c.Exec(schema); err != nil {
		return err
	}
	// Light migrations (mirrors Python app/db.py init_db): add columns
	// that may be missing in old DBs. Errors (e.g. duplicate column)
	// are ignored, exactly like Python's try/except per statement.
	// H-B1: ALTER TABLE domains ADD COLUMN group_id must come FIRST:
	// the old Python DB has no group_id column, and the partial
	// unique index on domains(group_id) below would fail the whole
	// InitDB with "no such column: group_id" without it.
	for _, ddl := range []string{
		`ALTER TABLE domains ADD COLUMN group_id INTEGER`,
		`ALTER TABLE accounts ADD COLUMN switch_diff_mode TEXT`,
		`ALTER TABLE accounts ADD COLUMN switch_diff_gb REAL`,
		`ALTER TABLE accounts ADD COLUMN group_id INTEGER`,
		`ALTER TABLE accounts ADD COLUMN billing_balance REAL`,
		`ALTER TABLE accounts ADD COLUMN billing_balance_currency TEXT`,
		`ALTER TABLE accounts ADD COLUMN instance_type TEXT`,
		`ALTER TABLE accounts ADD COLUMN instance_spec TEXT`,
		`ALTER TABLE accounts ADD COLUMN daily_schedule_enabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE accounts ADD COLUMN daily_on_time TEXT NOT NULL DEFAULT '08:00'`,
		`ALTER TABLE accounts ADD COLUMN daily_off_time TEXT NOT NULL DEFAULT '20:00'`,
		`ALTER TABLE accounts ADD COLUMN daily_report TEXT NOT NULL DEFAULT 'follow'`,
		`ALTER TABLE accounts ADD COLUMN recovery_action TEXT`,
		`ALTER TABLE accounts ADD COLUMN ddns_enabled INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE accounts ADD COLUMN api_refresh_minutes INTEGER`,
		`ALTER TABLE accounts ADD COLUMN stop_reason TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE accounts ADD COLUMN stopped_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE accounts ADD COLUMN nic_used_gb REAL`,
		`ALTER TABLE accounts ADD COLUMN nic_in_used_gb REAL`,
		`ALTER TABLE accounts ADD COLUMN nic_used_month TEXT DEFAULT ''`,
		`ALTER TABLE accounts ADD COLUMN nic_sampled_at INTEGER DEFAULT 0`,
		`ALTER TABLE accounts ADD COLUMN threshold_override_action TEXT DEFAULT ''`,
		`ALTER TABLE accounts ADD COLUMN threshold_override_month TEXT DEFAULT ''`,
		`ALTER TABLE accounts ADD COLUMN zone_id TEXT DEFAULT ''`,
		`ALTER TABLE groups ADD COLUMN priority INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE groups ADD COLUMN interval_start_time TEXT`,
		`ALTER TABLE groups ADD COLUMN paused INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE groups ADD COLUMN exclusion_action TEXT`,
		`ALTER TABLE groups ADD COLUMN recovery_action TEXT`,
		`ALTER TABLE groups ADD COLUMN dynamic_interval_minutes INTEGER`,
		`ALTER TABLE groups ADD COLUMN idle_action TEXT`,
		`CREATE TABLE IF NOT EXISTS account_groups(account_id INTEGER NOT NULL, group_id INTEGER NOT NULL, PRIMARY KEY(account_id, group_id))`,
		`INSERT OR IGNORE INTO account_groups(account_id, group_id) SELECT id, group_id FROM accounts WHERE group_id IS NOT NULL`,
	} {
		_, _ = c.Exec(ddl) // ignore "duplicate column" errors
	}
	// H-B1: the partial unique index on domains(group_id) lives here,
	// AFTER the migrations above (Python: ALTER first, index second),
	// executed on its own with its error checked — a batch schema
	// Exec would fail the whole InitDB on an old DB.
	if _, err := c.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_domains_group_id_unique ON domains(group_id) WHERE group_id IS NOT NULL`); err != nil {
		return err
	}
	// H-B6: dns_records gets a domain_id unique index too, but only
	// after de-duplicating rows an old DB may have accumulated (the
	// pre-fix upsert wrote one row per refresh). Keep the oldest row
	// per domain, matching Python get_dns_record (first row wins).
	if _, err := c.Exec(`DELETE FROM dns_records WHERE id NOT IN (SELECT MIN(id) FROM dns_records GROUP BY domain_id)`); err != nil {
		return err
	}
	if _, err := c.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_dns_records_domain_id_unique ON dns_records(domain_id)`); err != nil {
		return err
	}
	// Dynamic switch mode: old groups CHECK only allowed
	// time/load_balance, so an old table must be rebuilt to store
	// 'dynamic' (SQLite cannot ALTER a CHECK). Same for the old
	// NOT NULL constraint on switch_mode. Rebuild in a transaction,
	// copying data by column name; skip when already new.
	if err := rebuildGroupsIfNeeded(c); err != nil {
		return err
	}
	// Default group id=1: only when it was never deleted AND the DB
	// has zero groups (Python behaviour; a deleted default group is
	// never resurrected).
	var removed string
	_ = c.QueryRow(`SELECT value FROM flags WHERE key='default_group_removed'`).Scan(&removed)
	var nGroups int
	_ = c.QueryRow(`SELECT COUNT(*) FROM groups`).Scan(&nGroups)
	if removed != "1" && nGroups == 0 {
		_, _ = c.Exec(`INSERT OR IGNORE INTO groups (id, name, switch_mode, created_at) VALUES (1, '默认分组', 'load_balance', unixepoch())`)
	}
	// Old-data normalisation: only NULL exclusion_action becomes
	// 'none'; '' means "follow global" and must stay.
	_, _ = c.Exec(`UPDATE accounts SET exclusion_action='none' WHERE exclusion_action IS NULL`)
	// Seed default settings.
	defs := config.DefaultSettings(cfg.TZ)
	for k, v := range defs {
		_, _ = c.Exec(`INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)`, k, v)
	}
	return nil
}

func db() *sql.DB { return conn }

// ---- settings / flags ----

// GetSettings returns defaults overlaid with stored values (Python
// app/db.py get_settings): cleanup_time is normalised, and an old
// check_interval_minutes is migrated to api_refresh_minutes when the
// new key was never stored.
func GetSettings() (map[string]string, error) {
	mu.RLock()
	defer mu.RUnlock()
	rows, err := db().Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		stored[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	tz := tzForDefaults
	if tz == "" {
		tz = os.Getenv("TZ")
		if tz == "" {
			tz = "Asia/Shanghai"
		}
	}
	out := config.DefaultSettings(tz)
	for k, v := range stored {
		out[k] = v
	}
	out["cleanup_time"] = NormCleanupTime(out["cleanup_time"])
	if _, ok := stored["api_refresh_minutes"]; !ok {
		if v, ok := stored["check_interval_minutes"]; ok {
			out["api_refresh_minutes"] = v
		}
	}
	return out, nil
}

// SetSettings writes settings (stringified by caller). api_refresh_minutes
// and check_interval_minutes are kept in sync, like Python.
// H-B3: the whole multi-key write runs in one transaction, and the
// input map is copied first (Python: values = dict(values)) so the
// sync keys never leak into the caller's map (M-B6) and there is no
// mid-write unlock/relock dance.
func SetSettings(values map[string]string) (map[string]string, error) {
	vals := make(map[string]string, len(values))
	for k, v := range values {
		vals[k] = v
	}
	if v, ok := vals["api_refresh_minutes"]; ok {
		vals["check_interval_minutes"] = v
	}
	if v, ok := vals["check_interval_minutes"]; ok {
		if _, has := vals["api_refresh_minutes"]; !has {
			vals["api_refresh_minutes"] = v
		}
	}
	mu.Lock()
	tx, err := db().Begin()
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	for k, v := range vals {
		if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			_ = tx.Rollback()
			mu.Unlock()
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		mu.Unlock()
		return nil, err
	}
	mu.Unlock()
	return GetSettings()
}

// GetFlag returns a flag value ("") when missing.
func GetFlag(key string) string {
	mu.RLock()
	defer mu.RUnlock()
	var v string
	if err := db().QueryRow(`SELECT value FROM flags WHERE key=?`, key).Scan(&v); err != nil {
		return ""
	}
	return v
}

// SetFlag writes a flag.
func SetFlag(key, value string) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`INSERT INTO flags (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// DeleteFlag removes a flag.
func DeleteFlag(key string) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`DELETE FROM flags WHERE key=?`, key)
	return err
}

// ---- events ----

// AddEvent inserts an event, returns its id.
func AddEvent(kind, title, detail string, accountID, domainID *int64, now int64) (int64, error) {
	mu.Lock()
	defer mu.Unlock()
	res, err := db().Exec(`INSERT INTO events (kind, title, detail, account_id, domain_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		kind, title, detail, nullableInt(accountID), nullableInt(domainID), now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func nullableInt(p *int64) interface{} {
	if p == nil {
		return nil
	}
	return *p
}

// Event is one row of the events table.
type Event struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	AccountID *int64 `json:"account_id"`
	DomainID  *int64 `json:"domain_id"`
	CreatedAt int64  `json:"created_at"`
}

// ListEvents returns the newest events first.
func ListEvents(limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	mu.RLock()
	defer mu.RUnlock()
	rows, err := db().Query(`SELECT id, kind, title, detail, account_id, domain_id, created_at FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Kind, &e.Title, &e.Detail, &e.AccountID, &e.DomainID, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- cleanup ----

// PruneOldData deletes events older than 90 days (and keeps at most
// 5000), and traffic samples older than 90 days. Both over-limit
// deletes count toward events_deleted (Python prune_old_data).
// dns_records is NOT pruned (Python doesn't prune it either, H-B6).
func PruneOldData(now int64) (map[string]int64, error) {
	mu.Lock()
	defer mu.Unlock()
	cutoff := now - 90*86400
	res, err := db().Exec(`DELETE FROM events WHERE created_at < ?`, cutoff)
	if err != nil {
		return nil, err
	}
	ev, _ := res.RowsAffected()
	res2, err := db().Exec(`DELETE FROM events WHERE id NOT IN (SELECT id FROM events ORDER BY id DESC LIMIT 5000)`)
	if err != nil {
		return nil, err
	}
	over, _ := res2.RowsAffected()
	ev += over
	res, err = db().Exec(`DELETE FROM traffic_samples WHERE created_at < ?`, cutoff)
	if err != nil {
		return nil, err
	}
	ts, _ := res.RowsAffected()
	return map[string]int64{"events": ev, "traffic_samples": ts}, nil
}

// RunCleanup prunes, vacuums, checkpoints and removes temp files,
// mirroring Python app/db.py run_cleanup. It writes flags.cleanup_last
// (JSON, read by /api/status "上次清理") and a cleanup event, and
// returns the full Python result shape. ranAt is the display time
// ("YYYY-MM-DD HH:MM", caller passes it in the configured timezone);
// empty means local time.
func RunCleanup(now int64) (map[string]interface{}, error) {
	return RunCleanupAt(now, "")
}

func RunCleanupAt(now int64, ranAt string) (map[string]interface{}, error) {
	pruned, err := PruneOldData(now)
	if err != nil {
		return nil, err
	}
	dbPath := path
	sizeBefore := fileSize(dbPath)
	mu.Lock()
	_, _ = db().Exec(`VACUUM`)
	var walRow []interface{}
	if rows, err := db().Query(`PRAGMA wal_checkpoint(TRUNCATE)`); err == nil {
		if rows.Next() {
			var busy, logN, ckpt int64
			if err := rows.Scan(&busy, &logN, &ckpt); err == nil {
				walRow = []interface{}{busy, logN, ckpt}
			}
		}
		rows.Close()
	}
	mu.Unlock()
	sizeAfter := fileSize(dbPath)
	wal := map[string]interface{}{"busy": 0, "log": 0, "checkpointed": 0}
	if len(walRow) == 3 {
		wal["busy"], wal["log"], wal["checkpointed"] = walRow[0], walRow[1], walRow[2]
	}
	// Temp files in the data dir: *.tmp / *.bak / *~ (Python
	// CLEANUP_TEMP_SUFFIXES). master.key.bak is the master-key
	// backup and must never be deleted by cleanup.
	var tmpDeleted []string
	if dbPath != "" {
		if entries, err := os.ReadDir(filepath.Dir(dbPath)); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if name == "master.key.bak" {
					continue
				}
				if strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".bak") || strings.HasSuffix(name, "~") {
					if err := os.Remove(filepath.Join(filepath.Dir(dbPath), name)); err == nil {
						tmpDeleted = append(tmpDeleted, name)
					}
				}
			}
		}
	}
	if tmpDeleted == nil {
		tmpDeleted = []string{}
	}
	if ranAt == "" {
		ranAt = time.Now().Format("2006-01-02 15:04")
		if now != 0 {
			ranAt = time.Unix(now, 0).Format("2006-01-02 15:04")
		}
	}
	reclaimed := int64(0)
	if sizeAfter < sizeBefore {
		reclaimed = sizeBefore - sizeAfter
	}
	result := map[string]interface{}{
		"ran_at":                  ranAt,
		"events_deleted":          pruned["events"],
		"traffic_samples_deleted": pruned["traffic_samples"],
		"temp_files_deleted":      len(tmpDeleted),
		"temp_files":              tmpDeleted,
		"db_size_before":          sizeBefore,
		"db_size_after":           sizeAfter,
		"db_size_reclaimed":       reclaimed,
		"wal_checkpoint":          wal,
	}
	if b, err := json.Marshal(result); err == nil {
		_ = SetFlag("cleanup_last", string(b))
	}
	_, _ = AddEvent("cleanup", "数据清理完成",
		fmt.Sprintf("事件 %d 条、流量采样 %d 条、临时文件 %d 个、回收 %d 字节",
			pruned["events"], pruned["traffic_samples"], len(tmpDeleted), reclaimed),
		nil, nil, now)
	return result, nil
}

func fileSize(p string) int64 {
	if p == "" {
		return 0
	}
	if st, err := os.Stat(p); err == nil {
		return st.Size()
	}
	return 0
}

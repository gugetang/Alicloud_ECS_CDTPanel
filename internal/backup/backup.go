// Package backup mirrors Python app/backup.py: whole-database JSON
// export / import (version 1), including the master key.
//
// The backup carries settings, flags, and 8 tables (groups, accounts,
// domains, dns_records, events capped at 500 rows, traffic_samples
// capped at 5000 rows, webauthn_credentials, account_groups) plus
// master_key_b64 (base64 of the first 32 bytes of master.key), so a
// backup restored on another machine still decrypts the AK secrets.
//
// Restore validates everything before writing, replaces the whole
// database in a single transaction, writes the new master key first
// (H3) and rolls the old key back if the DB transaction fails.
package backup

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

// Version is the only supported backup format version.
const Version = 1

// tableOrder is the restore order: groups first (domains/accounts
// reference them), then accounts, domains, the rest.
var tableOrder = []string{
	"groups", "accounts", "domains", "dns_records",
	"events", "traffic_samples", "webauthn_credentials",
	"account_groups",
}

// columns is the per-table whitelist, mirroring Python COLUMNS.
// Columns not listed here are dropped on export and on restore.
var columns = map[string][]string{
	"groups": {"id", "name", "switch_mode", "interval_hours",
		"custom_interval_minutes", "interval_start_time",
		"fixed_switch_time",
		"switch_diff_mode",
		"switch_diff_gb", "switch_diff_pct", "time_switch_mode",
		"exclusion_action", "recovery_action",
		"priority", "created_at", "dynamic_interval_minutes"},
	"accounts": {"id", "name", "site", "region", "access_key_id",
		"access_key_secret_enc", "instance_id", "quota_gb",
		"protection_threshold_pct", "switch_diff_pct",
		"switch_diff_mode", "switch_diff_gb", "exclusion_action",
		"priority", "traffic_used_gb", "instance_status",
		"public_ip", "billing_month_cost", "billing_currency",
		"billing_balance", "billing_balance_currency",
		"instance_type", "instance_spec",
		"daily_schedule_enabled", "daily_on_time", "daily_off_time",
		"daily_report", "recovery_action", "billing_updated_at",
		"last_seen_at", "created_at", "group_id", "ddns_enabled"},
	"domains": {"id", "name", "zone", "priority", "record_type", "proxied",
		"ttl", "current_account_id", "current_ip", "fallback_active",
		"enabled", "created_at", "group_id"},
	"dns_records": {"id", "domain_id", "zone_id", "record_id", "ip",
		"updated_at"},
	"events": {"id", "kind", "title", "detail", "account_id", "domain_id",
		"created_at"},
	"traffic_samples": {"id", "account_id", "used_gb", "month", "created_at"},
	"webauthn_credentials": {"id", "credential_id", "public_key",
		"sign_count", "transports", "label",
		"created_at"},
	"account_groups": {"account_id", "group_id"},
}

// maxRows caps the exported rows for the two append-only tables.
var maxRows = map[string]int{"events": 500, "traffic_samples": 5000}

// Service builds and restores backups against one database and one
// master key. Get the *sql.DB via db.Connect(cfg.DBPath) (the shared
// connection) and the key via security.NewMasterKey(cfg.MasterKeyPath).
type Service struct {
	DB *sql.DB
	MK *security.MasterKey
}

// New creates a backup Service.
func New(dbConn *sql.DB, mk *security.MasterKey) *Service {
	return &Service{DB: dbConn, MK: mk}
}

// BuildBackup exports the whole database as a version:1 document.
func (s *Service) BuildBackup() (map[string]interface{}, error) {
	ctx := context.Background()
	data := map[string]interface{}{
		"version":     Version,
		"app":         config.AppName,
		"exported_at": time.Now().UTC().Format(time.RFC3339),
	}
	settings, err := db.GetSettings()
	if err != nil {
		return nil, err
	}
	data["settings"] = settings

	flags := map[string]string{}
	rows, err := s.DB.QueryContext(ctx, `SELECT key, value FROM flags`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return nil, err
		}
		flags[k] = v
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	data["flags"] = flags

	// Only include the key when the file exists and holds >= 32 bytes,
	// mirroring Python (which never creates a key just for export).
	if raw, err := os.ReadFile(s.MK.Path); err == nil && len(raw) >= 32 {
		data["master_key_b64"] = base64.StdEncoding.EncodeToString(raw[:32])
	}

	for _, table := range tableOrder {
		rs, err := s.dumpTable(ctx, table)
		if err != nil {
			return nil, err
		}
		data[table] = rs
	}
	return data, nil
}

func (s *Service) dumpTable(ctx context.Context, table string) ([]map[string]interface{}, error) {
	cols := columns[table]
	order := "id DESC"
	if table == "account_groups" {
		// account_groups has no id column.
		order = "account_id, group_id"
	}
	q := fmt.Sprintf(`SELECT %s FROM %s ORDER BY %s`, strings.Join(cols, ", "), table, order)
	if limit, ok := maxRows[table]; ok {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]interface{}{}
	for rows.Next() {
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]interface{}, len(cols))
		for i, c := range cols {
			switch v := vals[i].(type) {
			case []byte:
				m[c] = string(v)
			default:
				m[c] = v
			}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if order == "id DESC" {
		// Exported newest-first from SQL, then reversed to ascending,
		// like Python (SELECT ... ORDER BY id DESC + rows.reverse()).
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

// RestoreBackup validates a backup document and replaces the whole
// database with it in a single transaction. It returns the restored
// row count per table, plus settings and flags counts.
//
// Key order (H3): the new master key is written atomically first;
// only then is the DB transaction committed. If the DB part fails,
// the previous key is written back (or the key file removed when
// there was none) so the panel ends up exactly as before.
func (s *Service) RestoreBackup(data map[string]interface{}) (map[string]int, error) {
	if data == nil {
		return nil, fmt.Errorf("备份文件不是 JSON 对象")
	}
	if !isVersionOne(data["version"]) {
		return nil, fmt.Errorf("不支持的备份版本：%v（需要 %d）", data["version"], Version)
	}
	settingsRaw, ok := asMap(data["settings"])
	if !ok {
		return nil, fmt.Errorf("备份缺少 settings")
	}
	flagsRaw, ok := asMap(data["flags"])
	if !ok {
		return nil, fmt.Errorf("备份缺少 flags")
	}
	tables := make(map[string][]map[string]interface{}, len(tableOrder))
	for _, t := range tableOrder {
		rs, err := cleanRows(t, data[t])
		if err != nil {
			return nil, err
		}
		tables[t] = rs
	}
	for _, a := range tables["accounts"] {
		name, _ := a["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("备份里有账户缺少名称")
		}
	}
	settings := stringifyMap(settingsRaw)
	flags := stringifyMap(flagsRaw)
	// H1: an illegal fixed_switch_time in the backup must be rejected
	// before anything is written, or every scheduler round would fail
	// parsing it afterwards. Both settings and groups are checked.
	if _, err := db.NormFixedSwitchTime(settings["fixed_switch_time"]); err != nil {
		return nil, err
	}
	for _, g := range tables["groups"] {
		if _, err := db.NormFixedSwitchTime(g["fixed_switch_time"]); err != nil {
			return nil, err
		}
	}

	var keyBytes []byte
	if kb, _ := data["master_key_b64"].(string); kb != "" {
		b, err := base64.StdEncoding.DecodeString(kb)
		if err != nil {
			return nil, fmt.Errorf("备份里的主密钥不是合法 base64")
		}
		if len(b) < 32 {
			return nil, fmt.Errorf("备份里的主密钥长度不对")
		}
		keyBytes = b[:32]
	}

	// H3: write the new key first, remembering the old one for rollback.
	var oldKeyRaw []byte
	if keyBytes != nil {
		if raw, err := os.ReadFile(s.MK.Path); err == nil {
			oldKeyRaw = raw
		}
		if err := s.MK.WriteAtomic(keyBytes); err != nil {
			return nil, err
		}
	}
	ctx := context.Background()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		if keyBytes != nil {
			restoreMasterKey(s.MK, oldKeyRaw)
		}
		return nil, err
	}
	if err := s.restoreTx(ctx, tx, tables, settings, flags); err != nil {
		_ = tx.Rollback()
		if keyBytes != nil {
			restoreMasterKey(s.MK, oldKeyRaw)
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		if keyBytes != nil {
			restoreMasterKey(s.MK, oldKeyRaw)
		}
		return nil, err
	}
	counts := make(map[string]int, len(tableOrder)+2)
	for _, t := range tableOrder {
		counts[t] = len(tables[t])
	}
	counts["settings"] = len(settings)
	counts["flags"] = len(flags)
	return counts, nil
}

func (s *Service) restoreTx(ctx context.Context, tx *sql.Tx, tables map[string][]map[string]interface{}, settings, flags map[string]string) error {
	for _, table := range tableOrder {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s`, table)); err != nil {
			return err
		}
		for _, row := range tables[table] {
			var cols []string
			var vals []interface{}
			for _, c := range columns[table] {
				if v, ok := row[c]; ok {
					cols = append(cols, c)
					vals = append(vals, normalizeValue(v))
				}
			}
			if len(cols) == 0 {
				continue
			}
			ph := strings.Repeat("?,", len(cols))
			ph = strings.TrimSuffix(ph, ",")
			q := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(cols, ","), ph)
			if _, err := tx.ExecContext(ctx, q, vals...); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM settings`); err != nil {
		return err
	}
	for k, v := range settings {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES(?, ?)`, k, v); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM flags`); err != nil {
		return err
	}
	for k, v := range flags {
		if _, err := tx.ExecContext(ctx, `INSERT INTO flags(key, value) VALUES(?, ?)`, k, v); err != nil {
			return err
		}
	}
	// Safety net: the default group (id=1) must exist unless the user
	// deliberately removed it (flags.default_group_removed=1); domains
	// pointing at a missing group are re-homed (or unlinked).
	if flags["default_group_removed"] != "1" {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO groups(id, name, switch_mode, created_at) VALUES(1, '默认分组', 'load_balance', ?)`,
			time.Now().Unix()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE domains SET group_id=1 WHERE group_id IS NOT NULL AND group_id NOT IN (SELECT id FROM groups)`); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE domains SET group_id=NULL WHERE group_id IS NOT NULL AND group_id NOT IN (SELECT id FROM groups)`); err != nil {
			return err
		}
	}
	return nil
}

// restoreMasterKey puts the master key back to its pre-restore state
// after a failed restore. old == nil means there was no key file
// before: remove the newly written one. A failure here must not mask
// the original restore error, so errors are swallowed.
func restoreMasterKey(mk *security.MasterKey, old []byte) {
	if old == nil {
		_ = os.Remove(mk.Path)
		return
	}
	_ = mk.WriteAtomic(old)
}

// cleanRows keeps only whitelisted columns of each row. Missing table
// means an empty table; a non-list or a non-object row is rejected.
func cleanRows(table string, v interface{}) ([]map[string]interface{}, error) {
	if v == nil {
		return []map[string]interface{}{}, nil
	}
	list, ok := asSlice(v)
	if !ok {
		return nil, fmt.Errorf("%s 不是列表", table)
	}
	cols := columns[table]
	out := []map[string]interface{}{}
	for _, item := range list {
		row, ok := asMap(item)
		if !ok {
			return nil, fmt.Errorf("%s 里有一行不是对象", table)
		}
		clean := make(map[string]interface{}, len(cols))
		for _, c := range cols {
			if val, ok := row[c]; ok {
				clean[c] = val
			}
		}
		out = append(out, clean)
	}
	return out, nil
}

// isVersionOne accepts the JSON number 1 in its usual Go forms.
func isVersionOne(v interface{}) bool {
	switch t := v.(type) {
	case float64:
		return t == 1
	case float32:
		return t == 1
	case int:
		return t == 1
	case int64:
		return t == 1
	case int32:
		return t == 1
	case string:
		return t == "1"
	}
	return false
}

// stringifyMap converts backup settings/flags values to strings,
// mirroring Python's {str(k): str(v)}.
func stringifyMap(m map[string]interface{}) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		switch t := v.(type) {
		case string:
			out[k] = t
		case nil:
			out[k] = ""
		default:
			out[k] = fmt.Sprint(t)
		}
	}
	return out
}

// normalizeValue converts JSON-decoded values to driver-friendly
// ones: integral floats become int64 (so INTEGER columns store
// integers, not reals), bools become 0/1.
func normalizeValue(v interface{}) interface{} {
	switch t := v.(type) {
	case float64:
		if t == math.Trunc(t) && !math.IsInf(t, 0) && !math.IsNaN(t) {
			return int64(t)
		}
		return t
	case float32:
		f := float64(t)
		if f == math.Trunc(f) {
			return int64(f)
		}
		return f
	case bool:
		if t {
			return int64(1)
		}
		return int64(0)
	case []byte:
		return string(t)
	default:
		return v
	}
}

// asMap accepts map[string]interface{} (JSON-decoded) and
// map[string]string (a BuildBackup result passed directly).
func asMap(v interface{}) (map[string]interface{}, bool) {
	switch m := v.(type) {
	case map[string]interface{}:
		return m, true
	case map[string]string:
		out := make(map[string]interface{}, len(m))
		for k, val := range m {
			out[k] = val
		}
		return out, true
	}
	return nil, false
}

// asSlice accepts []interface{} (JSON-decoded), []map[string]interface{}
// (a BuildBackup result passed directly) and any other slice via
// reflection. nil counts as an empty slice.
func asSlice(v interface{}) ([]interface{}, bool) {
	if v == nil {
		return []interface{}{}, true
	}
	switch s := v.(type) {
	case []interface{}:
		return s, true
	case []map[string]interface{}:
		out := make([]interface{}, len(s))
		for i, m := range s {
			out[i] = m
		}
		return out, true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice {
		out := make([]interface{}, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = rv.Index(i).Interface()
		}
		return out, true
	}
	return nil, false
}

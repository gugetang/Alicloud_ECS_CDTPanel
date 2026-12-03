package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---- shared row helpers ----

func scanMap(rows *sql.Rows) (map[string]interface{}, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	vals := make([]interface{}, len(cols))
	ptrs := make([]interface{}, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	for i, c := range cols {
		v := vals[i]
		switch t := v.(type) {
		case []byte:
			out[c] = string(t)
		case nil:
			out[c] = nil
		default:
			out[c] = t
		}
	}
	return out, nil
}

func queryMaps(q string, args ...interface{}) ([]map[string]interface{}, error) {
	mu.RLock()
	defer mu.RUnlock()
	rows, err := db().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]interface{}
	for rows.Next() {
		m, err := scanMap(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func queryMap(q string, args ...interface{}) (map[string]interface{}, error) {
	mu.RLock()
	defer mu.RUnlock()
	rows, err := db().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, nil
	}
	return scanMap(rows)
}

// ---- groups ----

// Group is a row of the groups table.
type Group struct {
	ID                     int64    `json:"id"`
	Name                   string   `json:"name"`
	SwitchMode             *string  `json:"switch_mode"`
	IntervalHours          *int64   `json:"interval_hours"`
	CustomIntervalMinutes  *int64   `json:"custom_interval_minutes"`
	IntervalStartTime      *string  `json:"interval_start_time"`
	FixedSwitchTime        *string  `json:"fixed_switch_time"`
	SwitchDiffMode         *string  `json:"switch_diff_mode"`
	SwitchDiffGB           *float64 `json:"switch_diff_gb"`
	SwitchDiffPct          *float64 `json:"switch_diff_pct"`
	TimeSwitchMode         *string  `json:"time_switch_mode"`
	ExclusionAction        *string  `json:"exclusion_action"`
	RecoveryAction         *string  `json:"recovery_action"`
	Paused                 int64    `json:"paused"`
	Priority               int64    `json:"priority"`
	CreatedAt              int64    `json:"created_at"`
	DynamicIntervalMinutes *int64   `json:"dynamic_interval_minutes"`
	IdleAction             *string  `json:"idle_action"`
}

func ListGroups() ([]Group, error) {
	rows, err := queryMaps(`SELECT * FROM groups ORDER BY priority, id`)
	if err != nil {
		return nil, err
	}
	return mapsToGroups(rows), nil
}

func mapsToGroups(rows []map[string]interface{}) []Group {
	var out []Group
	for _, m := range rows {
		out = append(out, mapToGroup(m))
	}
	return out
}

func strPtr(v interface{}) *string {
	if v == nil {
		return nil
	}
	s, _ := v.(string)
	return &s
}
func intPtr(v interface{}) *int64 {
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case int64:
		return &t
	case float64:
		n := int64(t)
		return &n
	}
	return nil
}
func floatPtr(v interface{}) *float64 {
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case float64:
		return &t
	case int64:
		f := float64(t)
		return &f
	}
	return nil
}
func asInt(v interface{}) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case float64:
		return int64(t)
	case nil:
		return 0
	}
	return 0
}
func asStr(v interface{}) string {
	s, _ := v.(string)
	return s
}

func mapToGroup(m map[string]interface{}) Group {
	return Group{
		ID: asInt(m["id"]), Name: asStr(m["name"]),
		SwitchMode:            strPtr(m["switch_mode"]),
		IntervalHours:         intPtr(m["interval_hours"]),
		CustomIntervalMinutes: intPtr(m["custom_interval_minutes"]),
		IntervalStartTime:     strPtr(m["interval_start_time"]),
		FixedSwitchTime:       strPtr(m["fixed_switch_time"]),
		SwitchDiffMode:        strPtr(m["switch_diff_mode"]),
		SwitchDiffGB:          floatPtr(m["switch_diff_gb"]),
		SwitchDiffPct:         floatPtr(m["switch_diff_pct"]),
		TimeSwitchMode:        strPtr(m["time_switch_mode"]),
		ExclusionAction:       strPtr(m["exclusion_action"]),
		RecoveryAction:        strPtr(m["recovery_action"]),
		Paused:                asInt(m["paused"]), Priority: asInt(m["priority"]),
		CreatedAt:              asInt(m["created_at"]),
		DynamicIntervalMinutes: intPtr(m["dynamic_interval_minutes"]),
		IdleAction:             strPtr(m["idle_action"]),
	}
}

func GetGroup(gid int64) (*Group, error) {
	m, err := queryMap(`SELECT * FROM groups WHERE id=?`, gid)
	if err != nil || m == nil {
		return nil, err
	}
	g := mapToGroup(m)
	return &g, nil
}

// groupWriteCols is the whitelist for group create/update.
var groupWriteCols = []string{"name", "switch_mode", "interval_hours",
	"custom_interval_minutes", "interval_start_time", "fixed_switch_time",
	"switch_diff_mode", "switch_diff_gb", "switch_diff_pct", "time_switch_mode",
	"exclusion_action", "recovery_action", "paused", "priority",
	"dynamic_interval_minutes", "idle_action"}

// ---- group normalisation (H-B4; mirrors Python app/db.py) ----

// checkSwitchMode mirrors Python _check_switch_mode: nil stays nil
// (explicit "follow"), "" means load_balance, anything else must be a
// known mode.
func checkSwitchMode(v interface{}) (interface{}, error) {
	if v == nil {
		return nil, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("分组切换模式只能是 time（定时轮巡）/ load_balance（负载均衡）/ dynamic（动态切换）")
	}
	m := strings.ToLower(strings.TrimSpace(s))
	if m == "" {
		return "load_balance", nil
	}
	switch m {
	case "time", "load_balance", "dynamic":
		return m, nil
	}
	return nil, fmt.Errorf("分组切换模式只能是 time（定时轮巡）/ load_balance（负载均衡）/ dynamic（动态切换）")
}

// normGroupThreshold mirrors Python _norm_group_threshold: evict_ddns
// is an alias for none, and illegal action values are rejected.
func normGroupThreshold(data map[string]interface{}) error {
	if v, ok := data["exclusion_action"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("阈值动作只能是 none/stop_charging/stop（evict_ddns=none）")
		}
		if s == "evict_ddns" {
			s = "none"
			data["exclusion_action"] = s
		}
		switch s {
		case "", "none", "stop", "stop_charging":
		default:
			return fmt.Errorf("阈值动作只能是 none/stop_charging/stop（evict_ddns=none）")
		}
	}
	if v, ok := data["recovery_action"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("恢复动作只能是 start/keep_stopped")
		}
		switch s {
		case "", "start", "keep_stopped":
		default:
			return fmt.Errorf("恢复动作只能是 start/keep_stopped")
		}
	}
	if v, ok := data["idle_action"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("空闲动作只能是 none/stop_charging/stop")
		}
		switch s {
		case "", "none", "stop", "stop_charging":
		default:
			return fmt.Errorf("空闲动作只能是 none/stop_charging/stop")
		}
	}
	return nil
}

// normDynamicInterval mirrors Python _norm_dynamic_interval: absent or
// illegal/<=0 means NULL; a positive value is clamped to >= 30.
func normDynamicInterval(data map[string]interface{}) {
	v, ok := data["dynamic_interval_minutes"]
	if !ok || v == nil {
		return
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
		data["dynamic_interval_minutes"] = nil
		return
	}
	n, ok := toInt64(v)
	if !ok || n <= 0 {
		data["dynamic_interval_minutes"] = nil
		return
	}
	if n < 30 {
		n = 30
	}
	data["dynamic_interval_minutes"] = n
}

// normStartTime mirrors Python _norm_start_time: nil/empty means NULL,
// a valid HH:MM[:SS] is normalised to HH:MM:SS, anything else falls
// back to 00:00:00.
func normStartTime(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return "00:00:00"
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return "00:00:00"
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return "00:00:00"
		}
		nums[i] = n
	}
	if nums[0] > 23 || nums[1] > 59 || nums[2] > 59 {
		return "00:00:00"
	}
	return fmt.Sprintf("%02d:%02d:%02d", nums[0], nums[1], nums[2])
}

// normPaused mirrors Python's `1 if data.get("paused") else 0`.
func normPaused(v interface{}) int64 {
	if toBool(v) {
		return 1
	}
	return 0
}

// normFixedSwitchTimeField normalises data["fixed_switch_time"] in
// place (nil key is deleted so the column keeps its default/NULL).
func normFixedSwitchTimeField(data map[string]interface{}) error {
	v, ok := data["fixed_switch_time"]
	if !ok {
		return nil
	}
	if v == nil {
		delete(data, "fixed_switch_time")
		return nil
	}
	nv, err := NormFixedSwitchTime(v)
	if err != nil {
		return err
	}
	data["fixed_switch_time"] = nv
	return nil
}

// normIntervalStartTimeField normalises data["interval_start_time"]
// in place (nil key is deleted).
func normIntervalStartTimeField(data map[string]interface{}) {
	v, ok := data["interval_start_time"]
	if !ok {
		return
	}
	nv := normStartTime(v)
	if nv == nil {
		delete(data, "interval_start_time")
		return
	}
	data["interval_start_time"] = nv
}

// CreateGroup inserts a group with the smallest free id (Python behaviour).
func CreateGroup(data map[string]interface{}) (*Group, error) {
	// H-B4: Python create_group normalisation, in Python's order.
	if err := normGroupThreshold(data); err != nil {
		return nil, err
	}
	normDynamicInterval(data)
	if err := normFixedSwitchTimeField(data); err != nil {
		return nil, err
	}
	normIntervalStartTimeField(data)
	if name := strings.TrimSpace(asStr(data["name"])); name == "" {
		data["name"] = "未命名分组"
	} else {
		data["name"] = name
	}
	if v, ok := data["switch_mode"]; !ok || v == "" {
		data["switch_mode"] = "load_balance"
	} else if nv, err := checkSwitchMode(v); err != nil {
		return nil, err
	} else if nv == nil {
		delete(data, "switch_mode")
	} else {
		data["switch_mode"] = nv
	}
	if v, ok := data["paused"]; ok {
		data["paused"] = normPaused(v)
	} else {
		data["paused"] = int64(0)
	}
	// domain_id binding (Python: must exist and be unbound, then the
	// domain row is written back). Read before taking the write lock,
	// like the other validations.
	var domainID *int64
	if v, ok := data["domain_id"]; ok && v != nil {
		id, ok := toInt64(v)
		if !ok {
			return nil, fmt.Errorf("domain_id 非法")
		}
		var gid sql.NullInt64
		if err := db().QueryRow(`SELECT group_id FROM domains WHERE id=?`, id).Scan(&gid); err != nil {
			return nil, fmt.Errorf("域名不存在")
		}
		if gid.Valid {
			return nil, fmt.Errorf("该域名已被其他分组选取")
		}
		domainID = &id
	}
	mu.Lock()
	defer mu.Unlock()
	tx, err := db().Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// smallest free id
	var id int64 = 1
	rows, err := tx.Query(`SELECT id FROM groups ORDER BY id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var cur int64
		rows.Scan(&cur)
		if cur == id {
			id++
		}
	}
	rows.Close()
	// priority is always MAX(priority)+1 (Python _next_group_id
	// ignores any caller-supplied priority).
	var maxP sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(priority) FROM groups`).Scan(&maxP); err != nil {
		return nil, err
	}
	data["priority"] = int64(0)
	if maxP.Valid {
		data["priority"] = maxP.Int64 + 1
	}
	cols := []string{"id", "created_at"}
	vals := []interface{}{id, time.Now().Unix()}
	for _, c := range groupWriteCols {
		if v, ok := data[c]; ok {
			cols = append(cols, c)
			vals = append(vals, v)
		}
	}
	ph := strings.Repeat("?,", len(cols))
	ph = strings.TrimSuffix(ph, ",")
	q := fmt.Sprintf(`INSERT INTO groups (%s) VALUES (%s)`, strings.Join(cols, ","), ph)
	if _, err := tx.Exec(q, vals...); err != nil {
		return nil, err
	}
	if domainID != nil {
		if _, err := tx.Exec(`UPDATE domains SET group_id=? WHERE id=?`, id, *domainID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	mu.Unlock()
	g, err := GetGroup(id)
	mu.Lock()
	return g, err
}

// UpdateGroup updates whitelisted columns. H-B5: same Python
// normalisation as CreateGroup for the keys that are present.
func UpdateGroup(gid int64, data map[string]interface{}) (*Group, error) {
	if err := normGroupThreshold(data); err != nil {
		return nil, err
	}
	normDynamicInterval(data)
	if err := normFixedSwitchTimeField(data); err != nil {
		return nil, err
	}
	normIntervalStartTimeField(data)
	if v, ok := data["switch_mode"]; ok {
		nv, err := checkSwitchMode(v)
		if err != nil {
			return nil, err
		}
		data["switch_mode"] = nv
	}
	if v, ok := data["paused"]; ok {
		data["paused"] = normPaused(v)
	}
	mu.Lock()
	defer mu.Unlock()
	var sets []string
	var vals []interface{}
	for _, c := range groupWriteCols {
		if v, ok := data[c]; ok {
			sets = append(sets, c+"=?")
			vals = append(vals, v)
		}
	}
	if len(sets) == 0 {
		mu.Unlock()
		g, err := GetGroup(gid)
		mu.Lock()
		return g, err
	}
	vals = append(vals, gid)
	tx, err := db().Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE groups SET `+strings.Join(sets, ",")+` WHERE id=?`, vals...); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	mu.Unlock()
	g, err := GetGroup(gid)
	mu.Lock()
	return g, err
}

// ErrGroupHasDomains is returned by DeleteGroup when the group still
// has a bound domain; Python refuses the delete in that case.
var ErrGroupHasDomains = errors.New("该分组下还有域名")

// DeleteGroup removes a group (members are only unlinked, accounts are
// never deleted), mirroring Python app/db.py delete_group:
//   - a group with a bound domain is refused, not unlinked;
//   - each member's primary group_id falls through to its first
//     remaining group, or NULL when it belongs to no group;
//   - deleting the default group (id=1) records flags
//     .default_group_removed so it is not recreated on restart;
//   - the group's scheduler flags (fixed_done:<gid>,
//     last_time_switch:<gid>) are cleared so a later group reusing
//     the id does not inherit stale switch state.
func DeleteGroup(gid int64) error {
	mu.Lock()
	defer mu.Unlock()
	// H-B3: the whole delete (flags, memberships, per-member primary
	// group, flag cleanup, group row) runs in one transaction.
	tx, err := db().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var nDom int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM domains WHERE group_id=?`, gid).Scan(&nDom); err != nil {
		return err
	}
	if nDom > 0 {
		return fmt.Errorf("%w，请先删除或移走其域名再删除分组（%d 个）", ErrGroupHasDomains, nDom)
	}
	if gid == 1 {
		if _, err := tx.Exec(`INSERT INTO flags(key, value) VALUES('default_group_removed', '1') ON CONFLICT(key) DO UPDATE SET value='1'`); err != nil {
			return err
		}
	}
	rows, err := tx.Query(`SELECT account_id FROM account_groups WHERE group_id=?`, gid)
	if err != nil {
		return err
	}
	var members []int64
	for rows.Next() {
		var aid int64
		if err := rows.Scan(&aid); err != nil {
			rows.Close()
			return err
		}
		members = append(members, aid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM account_groups WHERE group_id=?`, gid); err != nil {
		return err
	}
	for _, aid := range members {
		rest, err := accountGroupIDsTx(tx, aid)
		if err != nil {
			return err
		}
		var primary interface{}
		if len(rest) > 0 {
			primary = rest[0]
		}
		if _, err := tx.Exec(`UPDATE accounts SET group_id=? WHERE id=?`, primary, aid); err != nil {
			return err
		}
	}
	for _, key := range []string{
		fmt.Sprintf("fixed_done:%d", gid),
		fmt.Sprintf("last_time_switch:%d", gid),
	} {
		if _, err := tx.Exec(`DELETE FROM flags WHERE key=?`, key); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM groups WHERE id=?`, gid); err != nil {
		return err
	}
	return tx.Commit()
}

// accountGroupIDsTx is accountGroupIDsLocked on a transaction.
func accountGroupIDsTx(tx *sql.Tx, aid int64) ([]int64, error) {
	rows, err := tx.Query(`SELECT group_id FROM account_groups WHERE account_id=? ORDER BY group_id`, aid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var g int64
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// accountGroupIDsLocked reads one account's membership with raw SQL; it
// must be used where mu is already held (GetAccountGroupIDs takes
// RLock and would deadlock there).
func accountGroupIDsLocked(aid int64) ([]int64, error) {
	rows, err := db().Query(`SELECT group_id FROM account_groups WHERE account_id=? ORDER BY group_id`, aid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var g int64
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GroupDomain returns the domain bound to a group.
func GroupDomain(gid int64) (map[string]interface{}, error) {
	return queryMap(`SELECT * FROM domains WHERE group_id=? LIMIT 1`, gid)
}

// ---- accounts ----

// Account is a row of the accounts table (raw DB shape).
type Account struct {
	ID                      int64    `json:"id"`
	Name                    string   `json:"name"`
	Site                    string   `json:"site"`
	Region                  string   `json:"region"`
	AccessKeyID             string   `json:"access_key_id"`
	AccessKeySecretEnc      string   `json:"access_key_secret_enc"`
	InstanceID              string   `json:"instance_id"`
	QuotaGB                 *float64 `json:"quota_gb"`
	ProtectionThresholdPct  *float64 `json:"protection_threshold_pct"`
	SwitchDiffPct           *float64 `json:"switch_diff_pct"`
	SwitchDiffMode          *string  `json:"switch_diff_mode"`
	SwitchDiffGB            *float64 `json:"switch_diff_gb"`
	ExclusionAction         string   `json:"exclusion_action"`
	Priority                int64    `json:"priority"`
	GroupID                 *int64   `json:"group_id"`
	TrafficUsedGB           *float64 `json:"traffic_used_gb"`
	NicUsedGB               *float64 `json:"nic_used_gb"`
	NicInUsedGB             *float64 `json:"nic_in_used_gb"`
	NicUsedMonth            string   `json:"nic_used_month"`
	NicSampledAt            int64    `json:"nic_sampled_at"`
	InstanceStatus          string   `json:"instance_status"`
	PublicIP                string   `json:"public_ip"`
	BillingMonthCost        *float64 `json:"billing_month_cost"`
	BillingCurrency         string   `json:"billing_currency"`
	BillingBalance          *float64 `json:"billing_balance"`
	BillingBalanceCurrency  string   `json:"billing_balance_currency"`
	InstanceType            string   `json:"instance_type"`
	InstanceSpec            string   `json:"instance_spec"`
	ZoneID                  string   `json:"zone_id"`
	DailyScheduleEnabled    int64    `json:"daily_schedule_enabled"`
	DailyOnTime             string   `json:"daily_on_time"`
	DailyOffTime            string   `json:"daily_off_time"`
	DailyReport             string   `json:"daily_report"`
	RecoveryAction          *string  `json:"recovery_action"`
	BillingUpdatedAt        int64    `json:"billing_updated_at"`
	LastSeenAt              int64    `json:"last_seen_at"`
	DdnsEnabled             int64    `json:"ddns_enabled"`
	APIRefreshMinutes       *int64   `json:"api_refresh_minutes"`
	StopReason              string   `json:"stop_reason"`
	StoppedAt               int64    `json:"stopped_at"`
	CreatedAt               int64    `json:"created_at"`
	ThresholdOverrideAction string   `json:"threshold_override_action"`
	ThresholdOverrideMonth  string   `json:"threshold_override_month"`
}

func mapToAccount(m map[string]interface{}) Account {
	return Account{
		ID: asInt(m["id"]), Name: asStr(m["name"]), Site: asStr(m["site"]),
		Region: asStr(m["region"]), AccessKeyID: asStr(m["access_key_id"]),
		AccessKeySecretEnc:     asStr(m["access_key_secret_enc"]),
		InstanceID:             asStr(m["instance_id"]),
		QuotaGB:                floatPtr(m["quota_gb"]),
		ProtectionThresholdPct: floatPtr(m["protection_threshold_pct"]),
		SwitchDiffPct:          floatPtr(m["switch_diff_pct"]),
		SwitchDiffMode:         strPtr(m["switch_diff_mode"]),
		SwitchDiffGB:           floatPtr(m["switch_diff_gb"]),
		ExclusionAction:        asStr(m["exclusion_action"]),
		Priority:               asInt(m["priority"]), GroupID: intPtr(m["group_id"]),
		TrafficUsedGB:           floatPtr(m["traffic_used_gb"]),
		NicUsedGB:               floatPtr(m["nic_used_gb"]),
		NicInUsedGB:             floatPtr(m["nic_in_used_gb"]),
		NicUsedMonth:            asStr(m["nic_used_month"]),
		NicSampledAt:            asInt(m["nic_sampled_at"]),
		InstanceStatus:          asStr(m["instance_status"]),
		PublicIP:                asStr(m["public_ip"]),
		BillingMonthCost:        floatPtr(m["billing_month_cost"]),
		BillingCurrency:         asStr(m["billing_currency"]),
		BillingBalance:          floatPtr(m["billing_balance"]),
		BillingBalanceCurrency:  asStr(m["billing_balance_currency"]),
		InstanceType:            asStr(m["instance_type"]),
		InstanceSpec:            asStr(m["instance_spec"]),
		ZoneID:                  asStr(m["zone_id"]),
		DailyScheduleEnabled:    asInt(m["daily_schedule_enabled"]),
		DailyOnTime:             asStr(m["daily_on_time"]),
		DailyOffTime:            asStr(m["daily_off_time"]),
		DailyReport:             asStr(m["daily_report"]),
		RecoveryAction:          strPtr(m["recovery_action"]),
		BillingUpdatedAt:        asInt(m["billing_updated_at"]),
		LastSeenAt:              asInt(m["last_seen_at"]),
		DdnsEnabled:             asInt(m["ddns_enabled"]),
		APIRefreshMinutes:       intPtr(m["api_refresh_minutes"]),
		StopReason:              asStr(m["stop_reason"]),
		StoppedAt:               asInt(m["stopped_at"]),
		CreatedAt:               asInt(m["created_at"]),
		ThresholdOverrideAction: asStr(m["threshold_override_action"]),
		ThresholdOverrideMonth:  asStr(m["threshold_override_month"]),
	}
}

func ListAccounts() ([]Account, error) {
	rows, err := queryMaps(`SELECT * FROM accounts ORDER BY priority, id`)
	if err != nil {
		return nil, err
	}
	var out []Account
	for _, m := range rows {
		out = append(out, mapToAccount(m))
	}
	return out, nil
}

func GetAccount(aid int64) (*Account, error) {
	m, err := queryMap(`SELECT * FROM accounts WHERE id=?`, aid)
	if err != nil || m == nil {
		return nil, err
	}
	a := mapToAccount(m)
	return &a, nil
}

// GetAccountGroupIDs returns the multi-group membership of an account.
func GetAccountGroupIDs(aid int64) ([]int64, error) {
	rows, err := queryMaps(`SELECT group_id FROM account_groups WHERE account_id=? ORDER BY group_id`, aid)
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, m := range rows {
		out = append(out, asInt(m["group_id"]))
	}
	return out, nil
}

// SetAccountGroups replaces multi-group membership, mirroring Python
// app/db.py set_account_groups: the primary accounts.group_id follows
// the first group in the list, or NULL when the account belongs to no
// group. Unknown groups are rejected (Python: _check_group_exists)
// instead of silently dropped by INSERT OR IGNORE.
// H-B3: the delete + inserts + primary update run in one transaction.
func SetAccountGroups(aid int64, gids []int64) error {
	mu.Lock()
	defer mu.Unlock()
	tx, err := db().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setAccountGroupsTx(tx, aid, gids); err != nil {
		return err
	}
	return tx.Commit()
}

// setAccountGroupsTx is the transactional core of SetAccountGroups,
// reused by UpdateAccount's group_ids branch.
func setAccountGroupsTx(tx *sql.Tx, aid int64, gids []int64) error {
	seen := map[int64]bool{}
	uniq := make([]int64, 0, len(gids))
	for _, g := range gids {
		if !seen[g] {
			seen[g] = true
			uniq = append(uniq, g)
		}
	}
	for _, g := range uniq {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM groups WHERE id=?`, g).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("分组 %d 不存在", g)
		}
	}
	if _, err := tx.Exec(`DELETE FROM account_groups WHERE account_id=?`, aid); err != nil {
		return err
	}
	for _, g := range uniq {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO account_groups (account_id, group_id) VALUES (?, ?)`, aid, g); err != nil {
			return err
		}
	}
	// Primary group follows the first remaining group; kicking the
	// account out of its last group clears it, otherwise the stale
	// group_id would be merged back into group_ids by the status
	// logic (and the scheduler) and the kick would appear to fail.
	var primary interface{}
	if len(uniq) > 0 {
		primary = uniq[0]
	}
	if _, err := tx.Exec(`UPDATE accounts SET group_id=? WHERE id=?`, primary, aid); err != nil {
		return err
	}
	return nil
}

var accountWriteCols = []string{"name", "site", "region", "access_key_id",
	"access_key_secret_enc", "instance_id", "quota_gb", "protection_threshold_pct",
	"switch_diff_pct", "switch_diff_mode", "switch_diff_gb", "exclusion_action",
	"priority", "group_id", "traffic_used_gb", "nic_used_gb", "nic_in_used_gb",
	"nic_used_month", "nic_sampled_at", "instance_status", "public_ip",
	"billing_month_cost", "billing_currency", "billing_balance",
	"billing_balance_currency", "instance_type", "instance_spec", "zone_id",
	"daily_schedule_enabled", "daily_on_time", "daily_off_time", "daily_report",
	"recovery_action", "billing_updated_at", "last_seen_at", "ddns_enabled",
	"api_refresh_minutes", "stop_reason", "stopped_at",
	"threshold_override_action", "threshold_override_month"}

// ---- account-create validation (mirrors Python app/db.py) ----
// These helpers use raw db() calls without taking mu: CreateAccount
// already holds the write lock, and the query* helpers would deadlock
// on RLock.

// toInt64 parses a JSON-decoded value (float64/int64/string) as int64.
func toInt64(v interface{}) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case float64:
		return int64(t), true
	case int:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func toFloat(v interface{}) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int64:
		return float64(t), true
	case *float64:
		if t == nil {
			return 0, false
		}
		return *t, true
	case *int64:
		if t == nil {
			return 0, false
		}
		return float64(*t), true
	case int:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func toBool(v interface{}) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	case int64:
		return t != 0
	case string:
		return t == "1" || strings.EqualFold(strings.TrimSpace(t), "true")
	}
	return false
}

// normRefreshMinutes mirrors Python _norm_refresh_minutes: None/empty/
// 0/illegal api_refresh_minutes means "follow global" (store NULL).
func normRefreshMinutes(data map[string]interface{}) {
	v, ok := data["api_refresh_minutes"]
	if !ok {
		return
	}
	if v == nil {
		return
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
		data["api_refresh_minutes"] = nil
		return
	}
	n, ok := toInt64(v)
	if !ok || n <= 0 {
		data["api_refresh_minutes"] = nil
		return
	}
	data["api_refresh_minutes"] = n
}

// resolveGroupID mirrors Python _resolve_group_id: a given group that
// exists is used; otherwise fall back to the first group (by priority,
// id); with no groups at all, nil (unbound, not an error).
func resolveGroupID(gid interface{}) *int64 {
	if gid != nil {
		if id, ok := toInt64(gid); ok {
			var found int64
			if err := db().QueryRow(`SELECT id FROM groups WHERE id=?`, id).Scan(&found); err == nil {
				return &found
			}
		}
	}
	var first int64
	if err := db().QueryRow(`SELECT id FROM groups ORDER BY priority, id LIMIT 1`).Scan(&first); err == nil {
		return &first
	}
	return nil
}

// checkAccountName mirrors Python _check_account_name: required,
// 1-64 chars, unique within the same group (NULL group counts as 1).
func checkAccountName(name string, groupID *int64, excludeID int64) (string, error) {
	n := strings.TrimSpace(name)
	if n == "" {
		return "", fmt.Errorf("服务器名称不能为空")
	}
	if utf8.RuneCountInString(n) > 64 {
		return "", fmt.Errorf("服务器名称最多 64 个字符")
	}
	gid := int64(1)
	if groupID != nil {
		gid = *groupID
	}
	var id int64
	err := db().QueryRow(`SELECT id FROM accounts WHERE name=? AND COALESCE(group_id, 1)=?`, n, gid).Scan(&id)
	if err == nil && (excludeID == 0 || id != excludeID) {
		return "", fmt.Errorf("同一分组内已存在同名服务器 %s", n)
	}
	return n, nil
}

// checkDailyEff validates the effective daily/schedule fields of an
// account (mirrors Python _check_daily_fields). Values may be nil
// (absent/NULL) and are then skipped, like Python's `is not None`
// guards. eff holds the effective values: the request's, completed
// with the current row's for an update (Python _check_daily_fields
// with cur=old row), or the request's alone for a create.
func checkDailyEff(eff map[string]interface{}) error {
	if v, ok := eff["site"]; ok && v != nil {
		if s, ok := v.(string); !ok || (s != "cn" && s != "global") {
			return fmt.Errorf("站点只能是 cn（国内站）或 global（国际站）")
		}
	}
	if v, ok := eff["region"]; ok && v != nil {
		if strings.TrimSpace(fmt.Sprint(v)) == "" {
			return fmt.Errorf("区域不能为空")
		}
	}
	if v, ok := eff["quota_gb"]; ok && v != nil {
		f, ok := toFloat(v)
		if !ok || f <= 0 {
			return fmt.Errorf("流量额度必须大于 0")
		}
	}
	if v, ok := eff["protection_threshold_pct"]; ok && v != nil {
		f, ok := toFloat(v)
		if !ok || !(f > 0 && f <= 100) {
			return fmt.Errorf("流量保护阈值必须在 0 到 100 之间")
		}
	}
	if v, ok := eff["daily_schedule_enabled"]; ok && toBool(v) {
		on := fmt.Sprint(eff["daily_on_time"])
		off := fmt.Sprint(eff["daily_off_time"])
		if !fixedTimeRe.MatchString(strings.TrimSpace(on)) || !fixedTimeRe.MatchString(strings.TrimSpace(off)) {
			return fmt.Errorf("每日开关机时间必须是 HH:MM 格式")
		}
		if strings.TrimSpace(on) == strings.TrimSpace(off) {
			return fmt.Errorf("每日开机时间与关机时间不能相同")
		}
	}
	return nil
}

// checkDailyFields mirrors Python _check_daily_fields (create path:
// only the fields present in data are checked).
func checkDailyFields(data map[string]interface{}) error {
	return checkDailyEff(data)
}

// effectiveDailyValues builds the effective daily/schedule field map
// for an update: the request's values, completed with the current
// row's values for keys the request did not send (Python
// _check_daily_fields(data, cur=old row)).
func effectiveDailyValues(data map[string]interface{}, cur *Account) map[string]interface{} {
	eff := map[string]interface{}{}
	for _, k := range []string{"site", "region", "quota_gb", "protection_threshold_pct", "daily_schedule_enabled", "daily_on_time", "daily_off_time"} {
		if v, ok := data[k]; ok {
			eff[k] = v
			continue
		}
		if cur == nil {
			continue
		}
		switch k {
		case "site":
			eff[k] = cur.Site
		case "region":
			eff[k] = cur.Region
		case "quota_gb":
			// A nil *float64 must not become a non-nil interface
			// value (Python: None means "skip this check").
			if cur.QuotaGB != nil {
				eff[k] = *cur.QuotaGB
			}
		case "protection_threshold_pct":
			if cur.ProtectionThresholdPct != nil {
				eff[k] = *cur.ProtectionThresholdPct
			}
		case "daily_schedule_enabled":
			eff[k] = cur.DailyScheduleEnabled
		case "daily_on_time":
			eff[k] = cur.DailyOnTime
		case "daily_off_time":
			eff[k] = cur.DailyOffTime
		}
	}
	return eff
}

// CreateAccount inserts an account.
func CreateAccount(data map[string]interface{}) (*Account, error) {
	// Python create_account order: normalise refresh minutes, resolve
	// the group, check the name, check the group exists, check daily
	// fields — then insert with Python's defaults and write the
	// primary-group membership row. Validations run before the write
	// lock, like Python (checks outside `with _lock`).
	normRefreshMinutes(data)
	gid := resolveGroupID(data["group_id"])
	if gid != nil {
		data["group_id"] = *gid
	} else {
		delete(data, "group_id")
	}
	nameStr, _ := data["name"].(string)
	name, err := checkAccountName(nameStr, gid, 0)
	if err != nil {
		return nil, err
	}
	data["name"] = name
	if err := checkDailyFields(data); err != nil {
		return nil, err
	}
	if _, ok := data["site"]; !ok {
		data["site"] = "global"
	}
	if _, ok := data["region"]; !ok {
		data["region"] = "cn-hongkong"
	}
	if _, ok := data["daily_schedule_enabled"]; !ok {
		data["daily_schedule_enabled"] = 0
	}
	if _, ok := data["daily_on_time"]; !ok {
		data["daily_on_time"] = "08:00"
	}
	if _, ok := data["daily_off_time"]; !ok {
		data["daily_off_time"] = "20:00"
	}
	mu.Lock()
	defer mu.Unlock()
	// H-B3: insert + membership row in one transaction.
	tx, err := db().Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cols := []string{"created_at"}
	vals := []interface{}{time.Now().Unix()}
	for _, c := range accountWriteCols {
		if v, ok := data[c]; ok {
			cols = append(cols, c)
			vals = append(vals, v)
		}
	}
	ph := strings.Repeat("?,", len(cols))
	ph = strings.TrimSuffix(ph, ",")
	res, err := tx.Exec(fmt.Sprintf(`INSERT INTO accounts (%s) VALUES (%s)`, strings.Join(cols, ","), ph), vals...)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if gid != nil {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO account_groups(account_id, group_id) VALUES(?, ?)`, id, *gid); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	mu.Unlock()
	a, err := GetAccount(id)
	mu.Lock()
	return a, err
}

// UpdateAccount updates whitelisted columns. H-B5: Python
// update_account validation, in Python's order — refresh-minutes
// normalisation (0/illegal -> NULL), group existence, name uniqueness
// within the (new) group excluding self, daily-field checks with the
// old row completing un-sent fields — and a group_ids value replaces
// the whole membership (Python db.py:1100-1101), instead of being
// silently dropped.
func UpdateAccount(aid int64, data map[string]interface{}) (*Account, error) {
	cur, err := GetAccount(aid)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, fmt.Errorf("账户不存在")
	}
	normRefreshMinutes(data)
	if v, ok := data["group_id"]; ok && v != nil {
		gid, ok := toInt64(v)
		if !ok {
			return nil, fmt.Errorf("group_id 非法")
		}
		var n int
		if err := db().QueryRow(`SELECT COUNT(*) FROM groups WHERE id=?`, gid).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fmt.Errorf("分组 %d 不存在", gid)
		}
	}
	if v, ok := data["name"]; ok {
		gid := cur.GroupID
		if gv, ok := data["group_id"]; ok && gv != nil {
			if id, ok := toInt64(gv); ok {
				gid = &id
			}
		}
		name, err := checkAccountName(asStr(v), gid, aid)
		if err != nil {
			return nil, err
		}
		data["name"] = name
	}
	if err := checkDailyEff(effectiveDailyValues(data, cur)); err != nil {
		return nil, err
	}
	var groupIDs []int64
	hasGroupIDs := false
	if v, ok := data["group_ids"]; ok && v != nil {
		hasGroupIDs = true
		arr, _ := v.([]interface{})
		if arr == nil {
			return nil, fmt.Errorf("group_ids 非法")
		}
		for _, item := range arr {
			if item == nil {
				continue
			}
			id, ok := toInt64(item)
			if !ok {
				return nil, fmt.Errorf("group_ids 非法")
			}
			groupIDs = append(groupIDs, id)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	// H-B3: column update + group_id membership + group_ids
	// replacement in one transaction.
	tx, err := db().Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var sets []string
	var vals []interface{}
	for _, c := range accountWriteCols {
		if v, ok := data[c]; ok {
			sets = append(sets, c+"=?")
			vals = append(vals, v)
		}
	}
	if len(sets) > 0 {
		vals = append(vals, aid)
		if _, err := tx.Exec(`UPDATE accounts SET `+strings.Join(sets, ",")+` WHERE id=?`, vals...); err != nil {
			return nil, err
		}
	}
	// 单改主分组时也把它加进成员关系（不踢掉已有的其他分组），与
	// Python app/db.py update_account 一致；不存在的分组拒绝。
	// （group_id 从不由内部刷新传入，只来自 API 层。）
	if v, ok := data["group_id"]; ok && v != nil {
		gid, _ := toInt64(v)
		if _, err := tx.Exec(`INSERT OR IGNORE INTO account_groups(account_id, group_id) VALUES(?, ?)`, aid, gid); err != nil {
			return nil, err
		}
	}
	if hasGroupIDs {
		if err := setAccountGroupsTx(tx, aid, groupIDs); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	mu.Unlock()
	a, err := GetAccount(aid)
	mu.Lock()
	return a, err
}

// DeleteAccount removes an account and its membership rows.
func DeleteAccount(aid int64) error {
	mu.Lock()
	defer mu.Unlock()
	_, _ = db().Exec(`DELETE FROM account_groups WHERE account_id=?`, aid)
	_, _ = db().Exec(`DELETE FROM traffic_samples WHERE account_id=?`, aid)
	_, err := db().Exec(`DELETE FROM accounts WHERE id=?`, aid)
	return err
}

// SetStopReason sets stop_reason/stopped_at (reason must be one of
// manual/threshold/schedule/idle/"").
func SetStopReason(aid int64, reason string, now int64) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`UPDATE accounts SET stop_reason=?, stopped_at=? WHERE id=?`, reason, now, aid)
	return err
}

// ClearStopReason clears the stop marker.
func ClearStopReason(aid int64) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`UPDATE accounts SET stop_reason='', stopped_at=0 WHERE id=?`, aid)
	return err
}

// ListEvictedAccountIDs returns account ids flagged evicted:<id>.
func ListEvictedAccountIDs() (map[int64]bool, error) {
	rows, err := queryMaps(`SELECT key FROM flags WHERE key LIKE 'evicted:%'`)
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for _, m := range rows {
		var id int64
		fmt.Sscanf(asStr(m["key"]), "evicted:%d", &id)
		if id != 0 {
			out[id] = true
		}
	}
	return out, nil
}

// ---- domains ----

// Domain is a row of the domains table.
type Domain struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Zone             string `json:"zone"`
	Priority         int64  `json:"priority"`
	RecordType       string `json:"record_type"`
	Proxied          int64  `json:"proxied"`
	TTL              int64  `json:"ttl"`
	CurrentAccountID *int64 `json:"current_account_id"`
	CurrentIP        string `json:"current_ip"`
	FallbackActive   int64  `json:"fallback_active"`
	Enabled          int64  `json:"enabled"`
	GroupID          *int64 `json:"group_id"`
	CreatedAt        int64  `json:"created_at"`
}

func mapToDomain(m map[string]interface{}) Domain {
	return Domain{
		ID: asInt(m["id"]), Name: asStr(m["name"]), Zone: asStr(m["zone"]),
		Priority: asInt(m["priority"]), RecordType: asStr(m["record_type"]),
		Proxied: asInt(m["proxied"]), TTL: asInt(m["ttl"]),
		CurrentAccountID: intPtr(m["current_account_id"]),
		CurrentIP:        asStr(m["current_ip"]),
		FallbackActive:   asInt(m["fallback_active"]),
		Enabled:          asInt(m["enabled"]), GroupID: intPtr(m["group_id"]),
		CreatedAt: asInt(m["created_at"]),
	}
}

func ListDomains() ([]Domain, error) {
	rows, err := queryMaps(`SELECT * FROM domains ORDER BY priority, id`)
	if err != nil {
		return nil, err
	}
	var out []Domain
	for _, m := range rows {
		out = append(out, mapToDomain(m))
	}
	return out, nil
}

func GetDomain(did int64) (*Domain, error) {
	m, err := queryMap(`SELECT * FROM domains WHERE id=?`, did)
	if err != nil || m == nil {
		return nil, err
	}
	d := mapToDomain(m)
	return &d, nil
}

var domainWriteCols = []string{"name", "zone", "priority", "record_type",
	"proxied", "ttl", "current_account_id", "current_ip", "fallback_active",
	"enabled", "group_id"}

func CreateDomain(data map[string]interface{}) (*Domain, error) {
	mu.Lock()
	defer mu.Unlock()
	cols := []string{"created_at"}
	vals := []interface{}{time.Now().Unix()}
	for _, c := range domainWriteCols {
		if v, ok := data[c]; ok {
			cols = append(cols, c)
			vals = append(vals, v)
		}
	}
	ph := strings.Repeat("?,", len(cols))
	ph = strings.TrimSuffix(ph, ",")
	res, err := db().Exec(fmt.Sprintf(`INSERT INTO domains (%s) VALUES (%s)`, strings.Join(cols, ","), ph), vals...)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	mu.Unlock()
	d, err := GetDomain(id)
	mu.Lock()
	return d, err
}

func UpdateDomain(did int64, data map[string]interface{}) (*Domain, error) {
	mu.Lock()
	defer mu.Unlock()
	var sets []string
	var vals []interface{}
	for _, c := range domainWriteCols {
		if v, ok := data[c]; ok {
			sets = append(sets, c+"=?")
			vals = append(vals, v)
		}
	}
	if len(sets) > 0 {
		vals = append(vals, did)
		if _, err := db().Exec(`UPDATE domains SET `+strings.Join(sets, ",")+` WHERE id=?`, vals...); err != nil {
			return nil, err
		}
	}
	mu.Unlock()
	d, err := GetDomain(did)
	mu.Lock()
	return d, err
}

func DeleteDomain(did int64) error {
	mu.Lock()
	defer mu.Unlock()
	_, _ = db().Exec(`DELETE FROM dns_records WHERE domain_id=?`, did)
	_, err := db().Exec(`DELETE FROM domains WHERE id=?`, did)
	return err
}

// BindDomainToGroup binds a domain to a group, unbinding the group's old domain.
func BindDomainToGroup(did, gid int64) (*Domain, error) {
	mu.Lock()
	defer mu.Unlock()
	// H-B3: both updates in one transaction.
	tx, err := db().Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE domains SET group_id=NULL WHERE group_id=?`, gid); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE domains SET group_id=? WHERE id=?`, gid, did); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	mu.Unlock()
	d, err := GetDomain(did)
	mu.Lock()
	return d, err
}

// ---- dns_records / traffic samples / jobs / webauthn ----

// DNSRecord is a cached Cloudflare record.
type DNSRecord struct {
	ID        int64  `json:"id"`
	DomainID  int64  `json:"domain_id"`
	ZoneID    string `json:"zone_id"`
	RecordID  string `json:"record_id"`
	IP        string `json:"ip"`
	UpdatedAt int64  `json:"updated_at"`
}

// UpsertDNSRecord writes a cached Cloudflare record. H-B6: like
// Python db.py upsert_dns_record, this is a plain select-then-update
// (or insert) — the old ON CONFLICT(domain_id) was dead code because
// dns_records never had a domain_id unique constraint, so every
// refresh appended a new row. (InitDB now creates that index, but
// the explicit upsert stays the source of truth.)
func UpsertDNSRecord(domainID int64, zoneID, recordID, ip string, now int64) error {
	mu.Lock()
	defer mu.Unlock()
	var id int64
	err := db().QueryRow(`SELECT id FROM dns_records WHERE domain_id=?`, domainID).Scan(&id)
	if err == nil {
		_, err = db().Exec(`UPDATE dns_records SET zone_id=?, record_id=?, ip=?, updated_at=? WHERE id=?`,
			zoneID, recordID, ip, now, id)
		return err
	}
	_, err = db().Exec(`INSERT INTO dns_records (domain_id, zone_id, record_id, ip, updated_at) VALUES (?, ?, ?, ?, ?)`,
		domainID, zoneID, recordID, ip, now)
	return err
}

func GetDNSRecord(domainID int64) (*DNSRecord, error) {
	// H-B6: no ORDER BY — Python get_dns_record takes the first row
	// (the oldest), and with the unique index there is one row anyway.
	m, err := queryMap(`SELECT * FROM dns_records WHERE domain_id=? LIMIT 1`, domainID)
	if err != nil || m == nil {
		return nil, err
	}
	r := DNSRecord{ID: asInt(m["id"]), DomainID: asInt(m["domain_id"]),
		ZoneID: asStr(m["zone_id"]), RecordID: asStr(m["record_id"]),
		IP: asStr(m["ip"]), UpdatedAt: asInt(m["updated_at"])}
	return &r, nil
}

// AddTrafficSample records a traffic sample.
func AddTrafficSample(accountID int64, usedGB float64, month string, now int64) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`INSERT INTO traffic_samples (account_id, used_gb, month, created_at) VALUES (?, ?, ?, ?)`,
		accountID, usedGB, month, now)
	return err
}

// GetLatestTrafficSampleAt returns the newest sample timestamp for an account.
func GetLatestTrafficSampleAt(accountID int64) (int64, bool) {
	mu.RLock()
	defer mu.RUnlock()
	var t sql.NullInt64
	if err := db().QueryRow(`SELECT MAX(created_at) FROM traffic_samples WHERE account_id=?`, accountID).Scan(&t); err != nil || !t.Valid {
		return 0, false
	}
	return t.Int64, true
}

// Job is a background job row.
type Job struct {
	ID         int64                  `json:"id"`
	Kind       string                 `json:"kind"`
	Status     string                 `json:"status"`
	Result     map[string]interface{} `json:"result"`
	CreatedAt  int64                  `json:"created_at"`
	FinishedAt int64                  `json:"finished_at"`
}

func CreateJob(kind string, now int64) (int64, error) {
	mu.Lock()
	defer mu.Unlock()
	res, err := db().Exec(`INSERT INTO jobs (kind, status, created_at) VALUES (?, 'pending', ?)`, kind, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func FinishJob(jobID int64, status string, result map[string]interface{}, now int64) error {
	b, _ := json.Marshal(result)
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`UPDATE jobs SET status=?, result_json=?, finished_at=? WHERE id=?`, status, string(b), now, jobID)
	return err
}

func GetJob(jobID int64) (*Job, error) {
	m, err := queryMap(`SELECT * FROM jobs WHERE id=?`, jobID)
	if err != nil || m == nil {
		return nil, err
	}
	j := Job{ID: asInt(m["id"]), Kind: asStr(m["kind"]), Status: asStr(m["status"]),
		CreatedAt: asInt(m["created_at"]), FinishedAt: asInt(m["finished_at"])}
	if s := asStr(m["result_json"]); s != "" {
		_ = json.Unmarshal([]byte(s), &j.Result)
	}
	return &j, nil
}

// WebAuthnCredential is a stored passkey credential.
type WebAuthnCredential struct {
	ID           int64  `json:"id"`
	CredentialID string `json:"credential_id"`
	PublicKey    string `json:"public_key"`
	SignCount    int64  `json:"sign_count"`
	Transports   string `json:"transports"`
	Label        string `json:"label"`
	CreatedAt    int64  `json:"created_at"`
}

func ListWebAuthnCredentials() ([]WebAuthnCredential, error) {
	rows, err := queryMaps(`SELECT * FROM webauthn_credentials ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var out []WebAuthnCredential
	for _, m := range rows {
		out = append(out, WebAuthnCredential{
			ID: asInt(m["id"]), CredentialID: asStr(m["credential_id"]),
			PublicKey: asStr(m["public_key"]), SignCount: asInt(m["sign_count"]),
			Transports: asStr(m["transports"]), Label: asStr(m["label"]),
			CreatedAt: asInt(m["created_at"]),
		})
	}
	return out, nil
}

func AddWebAuthnCredential(credID, pubKey string, signCount int64, transports, label string, now int64) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`INSERT INTO webauthn_credentials (credential_id, public_key, sign_count, transports, label, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		credID, pubKey, signCount, transports, label, now)
	return err
}

func UpdateWebAuthnSignCount(credID string, signCount int64) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`UPDATE webauthn_credentials SET sign_count=? WHERE credential_id=?`, signCount, credID)
	return err
}

func DeleteWebAuthnCredential(credID string) error {
	mu.Lock()
	defer mu.Unlock()
	_, err := db().Exec(`DELETE FROM webauthn_credentials WHERE credential_id=?`, credID)
	return err
}

// Package scheduler mirrors Python app/scheduler.py: the background
// reconcile loop (refresh cloud snapshots → plan → execute → persist),
// daily on/off, threshold recovery, daily report, daily cleanup and
// idle pre-start timers.
//
// Dependencies on the engine, the cloud and DNS are injected through
// interfaces so this package never imports a concrete implementation
// package (no import cycle): Engine wraps engine.PlanReconcile /
// engine.ExecutePlan with the engine package's own view types,
// Cloud wraps the cloud snapshot refresh plus engine.CloudOps, and DNS
// is engine.DNSOps. The api package's SchedulerIface is satisfied by
// APIAdapter at the bottom of this file.
package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/notify"
)

const (
	// ImmediateCompareDelaySeconds mirrors Python
	// IMMEDIATE_COMPARE_DELAY_SECONDS: member changes debounce this
	// long before the scheduler does an immediate compare.
	ImmediateCompareDelaySeconds = 5
	// PrestartArmHorizonSeconds mirrors Python
	// PRESTART_ARM_HORIZON_SECONDS: only arm a pre-start timer when
	// the switch is within this many seconds.
	PrestartArmHorizonSeconds = 120
	// DDNSCheckIntervalSeconds mirrors Python
	// DDNS_CHECK_INTERVAL_SECONDS: the loop ticks every 60 seconds.
	DDNSCheckIntervalSeconds = 60
	// RefreshMaxWorkers mirrors Python REFRESH_MAX_WORKERS.
	RefreshMaxWorkers = 5
	// ThresholdAlarmPct mirrors Python THRESHOLD_ALARM_PCT (fixed 80%).
	ThresholdAlarmPct = 80.0
)

// StopReasons mirrors Python db.STOP_REASONS.
var StopReasons = []string{"manual", "threshold", "schedule", "idle"}

// StopReasonLabels mirrors Python db.STOP_REASON_LABELS.
var StopReasonLabels = map[string]string{
	"manual":    "手动停机",
	"threshold": "阈值停机",
	"schedule":  "定时关机",
	"idle":      "闲时停机",
}

func isKnownStopReason(reason string) bool {
	for _, r := range StopReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// ---- injected dependencies ----

// Billing is one account's billing snapshot (mirrors Python
// get_billing's return dict).
type Billing struct {
	Cost            float64
	Currency        string
	Balance         *float64
	BalanceCurrency string
}

// Snapshot is one account's cloud snapshot: DescribeInstances + CDT
// traffic + NIC rates + billing (mirrors Python _refresh_one's reads).
// TrafficGB is the CDT value; OutBPS/InBPS are the live NIC rates
// (nil when the query failed — that direction is simply not
// accumulated this round).
type Snapshot struct {
	Status       string
	PublicIP     string
	InstanceType string
	ZoneID       string
	TrafficGB    float64
	OutBPS       *float64
	InBPS        *float64
	Billing      *Billing
}

// CloudRefresher refreshes one account's cloud snapshot.
type CloudRefresher interface {
	Refresh(ctx context.Context, account db.Account, settings map[string]string) (Snapshot, error)
}

// Cloud is the cloud surface the scheduler needs: snapshot refresh
// plus the engine's start/stop operations.
type Cloud interface {
	CloudRefresher
	engine.CloudOps
}

// Engine is the reconcile engine surface (plan + execute). The default
// implementation delegates to the engine package's functions.
type Engine interface {
	PlanReconcile(accounts []engine.AccountView, domains []engine.DomainView, cfg engine.Config, now time.Time, opts engine.PlanOptions) *engine.Plan
	ExecutePlan(plan *engine.Plan, accounts []engine.AccountView, domains []engine.DomainView, cloud engine.CloudOps, dns engine.DNSOps, notify engine.NotifyFunc, dryRun bool) engine.ExecuteResult
}

// DefaultEngine delegates to the engine package.
type DefaultEngine struct{}

// PlanReconcile calls engine.PlanReconcile.
func (DefaultEngine) PlanReconcile(accounts []engine.AccountView, domains []engine.DomainView, cfg engine.Config, now time.Time, opts engine.PlanOptions) *engine.Plan {
	return engine.PlanReconcile(accounts, domains, cfg, now, opts)
}

// ExecutePlan calls engine.ExecutePlan.
func (DefaultEngine) ExecutePlan(plan *engine.Plan, accounts []engine.AccountView, domains []engine.DomainView, cloud engine.CloudOps, dns engine.DNSOps, notify engine.NotifyFunc, dryRun bool) engine.ExecuteResult {
	return engine.ExecutePlan(plan, accounts, domains, cloud, dns, notify, dryRun)
}

// DNSResult is the minimal Cloudflare sync outcome the scheduler's DNS
// adapter needs.
type DNSResult struct {
	Status   string // synced | unchanged | invalid_ip | no_record | failed | conflict
	Changed  bool
	IP       string
	Previous string
	ZoneID   string
	RecordID string
	Detail   string
}

// DNSClient is the minimal Cloudflare surface the scheduler's DNS
// adapter needs (implemented by ddns.CloudflareClient.Sync, wrapped by
// the caller to convert its result type).
type DNSClient interface {
	Sync(domain, zone, newIP, rtype string, ttl int, proxied bool, cached map[string]string) (DNSResult, error)
	// LookupIP reads the live record content without changing it.
	// Returns ("", false, nil) when the record does not exist.
	LookupIP(domain, zone, rtype string, cached map[string]string) (string, bool, error)
}

// DNSAdapter implements engine.DNSOps on top of a DNSClient. It mirrors
// Python scheduler._DnsOps.set_record, including the H2 behaviour:
// a sync failure raises instead of returning false, so execute_plan
// records it in failed and run_once skips persisting that domain.
type DNSAdapter struct {
	Settings map[string]string
	Client   DNSClient
}

// SetRecord syncs one DNS record. Returns changed=true when the record
// actually changed; unchanged records return (false, nil).
func (d *DNSAdapter) SetRecord(domain *engine.DomainView, ip string) (bool, error) {
	token := strings.TrimSpace(d.Settings["cloudflare_token"])
	if token == "" {
		_, _ = db.AddEvent("error", "DDNS 未配置", "Cloudflare Token 未配置，无法同步 DNS", nil, int64Ptr(domain.ID), time.Now().Unix())
		return false, fmt.Errorf("Cloudflare Token 未配置，无法同步 DNS")
	}
	if !isValidIP(ip) {
		_, _ = db.AddEvent("error", "备用地址不是 IP",
			fmt.Sprintf("%s 备用地址 %s 不是 IPv4/IPv6，请在 Cloudflare 上为其建 CNAME 或改填 IP", domain.Name, ip),
			nil, int64Ptr(domain.ID), time.Now().Unix())
		return false, fmt.Errorf("备用地址 %s 不是 IP，无法同步 DNS", ip)
	}
	zone := strings.TrimSpace(d.Settings["cloudflare_zone"])
	if zone == "" {
		zone = domain.Zone
	}
	if zone == "" {
		if i := strings.Index(domain.Name, "."); i >= 0 {
			zone = domain.Name[i+1:]
		} else {
			zone = domain.Name
		}
	}
	var cached map[string]string
	if row, err := db.GetDNSRecord(domain.ID); err == nil && row != nil && row.ZoneID != "" && row.RecordID != "" {
		cached = map[string]string{"zone_id": row.ZoneID, "record_id": row.RecordID}
	}
	res, err := d.Client.Sync(domain.Name, zone, ip, domain.RecordType, domain.TTL, domain.Proxied, cached)
	if err != nil {
		_, _ = db.AddEvent("error", "DDNS 同步失败",
			fmt.Sprintf("%s → %s：%v", domain.Name, ip, err),
			nil, int64Ptr(domain.ID), time.Now().Unix())
		return false, fmt.Errorf("DDNS 同步失败：%s → %s：%w", domain.Name, ip, err)
	}
	if res.Changed {
		_ = db.UpsertDNSRecord(domain.ID, res.ZoneID, res.RecordID, ip, time.Now().Unix())
		_, _ = db.AddEvent("dns_change", "DNS 已同步",
			fmt.Sprintf("%s → %s（%s → %s）", domain.Name, ip, res.Previous, ip),
			nil, int64Ptr(domain.ID), time.Now().Unix())
		return true, nil
	}
	switch res.Status {
	case "failed", "no_record", "invalid_ip", "conflict":
		detail := res.Detail
		if detail == "" {
			detail = res.Status
		}
		_, _ = db.AddEvent("error", "DDNS 同步失败",
			fmt.Sprintf("%s → %s：%s", domain.Name, ip, detail),
			nil, int64Ptr(domain.ID), time.Now().Unix())
		return false, fmt.Errorf("DDNS 同步失败：%s → %s：%s", domain.Name, ip, detail)
	default:
		return false, nil
	}
}

// CurrentIP reads the live record from Cloudflare without changing it.
// A failed lookup returns ("", false, err) and the round stays
// unverified; a missing record returns ("", true, nil) so the planner
// can re-sync it like any other mismatch.
func (d *DNSAdapter) CurrentIP(domain *engine.DomainView) (string, bool, error) {
	token := strings.TrimSpace(d.Settings["cloudflare_token"])
	if token == "" {
		return "", false, fmt.Errorf("Cloudflare Token 未配置，无法核对 DNS")
	}
	zone := strings.TrimSpace(d.Settings["cloudflare_zone"])
	if zone == "" {
		zone = domain.Zone
	}
	if zone == "" {
		if i := strings.Index(domain.Name, "."); i >= 0 {
			zone = domain.Name[i+1:]
		} else {
			zone = domain.Name
		}
	}
	var cached map[string]string
	if row, err := db.GetDNSRecord(domain.ID); err == nil && row != nil && row.ZoneID != "" && row.RecordID != "" {
		cached = map[string]string{"zone_id": row.ZoneID, "record_id": row.RecordID}
	}
	return d.Client.LookupIP(domain.Name, zone, domain.RecordType, cached)
}

func isValidIP(value string) bool {
	ip := strings.TrimSpace(value)
	if ip == "" {
		return false
	}
	// net.ParseIP covers IPv4/IPv6; the ddns package's IsValidIP is
	// the same check, kept local so scheduler does not import ddns.
	return parseIP(ip)
}

// UpdateStatus mirrors the fields of Python update.status() the
// scheduler needs for the update notification.
type UpdateStatus struct {
	Available      bool
	CurrentVersion string
	LatestVersion  string
	LatestMessage  string
}

// ---- Scheduler ----

// Scheduler is the background reconcile loop. Settings, when non-nil,
// is used as-is (tests / embedding); otherwise settings are reloaded
// from the db at the start of every round so UI changes apply at once.
type Scheduler struct {
	Settings map[string]string
	Engine   Engine
	Cloud    Cloud
	DNS      engine.DNSOps
	Notifier *notify.Notifier
	// TZ overrides the timezone from settings; nil means resolve it
	// per round (settings timezone → Asia/Shanghai → UTC+8).
	TZ *time.Location
	// Clock overrides time.Now (tests).
	Clock func() time.Time
	// SecretNeedsReentry, when set, reports whether a stored AK secret
	// can no longer be decrypted (H3: master key rotated). Accounts
	// flagged by it are skipped with a warning instead of silently.
	SecretNeedsReentry func(enc string) bool
	// UpdateChecker, when set, reports panel update status for the
	// per-round update notification; nil skips the check.
	UpdateChecker func() (UpdateStatus, error)
	// ReportAccounts builds the daily-report account rows; nil uses
	// the default db-based mapping.
	ReportAccounts func(accounts []db.Account, settings map[string]string) []notify.ReportAccount
	// AutoBackup, when set, builds a full backup and uploads it to
	// WebDAV; nil disables the automatic backup even when it is
	// enabled in settings. It returns the upload result (e.g.
	// {"size": N}) for the event log.
	AutoBackup func(ctx context.Context) (map[string]interface{}, error)

	mu               sync.Mutex
	stopCh           chan struct{}
	doneCh           chan struct{}
	running          bool
	wakeCh           chan struct{}
	immediateTimer   *time.Timer
	immediateCompare bool
	lastLoopTick     time.Time
	lastFull         time.Time
	lastRun          map[string]interface{}
	prestartTimers   map[int64]*time.Timer
	prestartSwitchAt map[int64]string
	ctx              context.Context
}

func int64Ptr(v int64) *int64 { return &v }

func (s *Scheduler) engineOrDefault() Engine {
	if s.Engine != nil {
		return s.Engine
	}
	return DefaultEngine{}
}

func (s *Scheduler) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

func (s *Scheduler) loadSettings() (map[string]string, error) {
	if s.Settings != nil {
		out := make(map[string]string, len(s.Settings))
		for k, v := range s.Settings {
			out[k] = v
		}
		return out, nil
	}
	return db.GetSettings()
}

func (s *Scheduler) tzFromSettings(settings map[string]string) *time.Location {
	if s.TZ != nil {
		return s.TZ
	}
	name := strings.TrimSpace(settings["timezone"])
	if name == "" {
		name = config.DefaultSettings("Asia/Shanghai")["timezone"]
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("UTC+8", 8*3600)
}

// nowInTZ returns the current time in the scheduler timezone.
func (s *Scheduler) nowInTZ(settings map[string]string) time.Time {
	return s.now().In(s.tzFromSettings(settings))
}

func (s *Scheduler) notifier(settings map[string]string) *notify.Notifier {
	if s.Notifier != nil {
		s.Notifier.Settings = settings
		return s.Notifier
	}
	return &notify.Notifier{Settings: settings}
}

// notify sends a notification; on failure (with a recorded reason) it
// also writes an error event, then always writes the log event —
// mirroring Python run_once's _notify.
func (s *Scheduler) notify(n *notify.Notifier, event, title, body string) {
	sent := n.Send(event, title, body, false)
	if len(sent) == 0 && len(n.LastErrors) > 0 {
		var parts []string
		for k, v := range n.LastErrors {
			parts = append(parts, k+"："+v)
		}
		sort.Strings(parts)
		_, _ = db.AddEvent("error", "通知发送失败", title+"："+strings.Join(parts, "; "), nil, nil, time.Now().Unix())
	}
	_, _ = db.AddEvent(event, title, body, nil, nil, time.Now().Unix())
}

// ---- small helpers (ported from Python) ----

func parseHHMM(value string) (int, int) { return engine.ParseHHMM(value) }

func monthKey(now time.Time) string { return now.Format("2006-01") }

// refreshMinutes mirrors Python _refresh_minutes: api_refresh_minutes
// first, check_interval_minutes as fallback; 0 disables refresh;
// invalid values fall back to 60.
func refreshMinutes(settings map[string]string) int {
	for _, key := range []string{"api_refresh_minutes", "check_interval_minutes"} {
		if v, ok := settings[key]; ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				n := int(f)
				if n >= 0 && n <= 1440 {
					return n
				}
			}
		}
	}
	return 60
}

func trafficSource(settings map[string]string) string {
	v := strings.ToLower(strings.TrimSpace(settings["traffic_source"]))
	if v == "cdt" || v == "nic" {
		return v
	}
	return "cdt"
}

func parseFlagDT(raw string, now time.Time) *time.Time {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil {
		return &t
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05", strings.TrimSpace(raw), now.Location()); err == nil {
		return &t
	}
	return nil
}

func effProtection(a engine.AccountView, cfg engine.Config) float64 {
	if a.ProtectionThresholdPct != nil {
		return *a.ProtectionThresholdPct
	}
	return cfg.ProtectionThresholdPct
}

func accountInGroup(a engine.AccountView, gid int64) bool {
	if len(a.GroupIDs) > 0 {
		for _, id := range a.GroupIDs {
			if id == gid {
				return true
			}
		}
		return false
	}
	g := int64(1)
	if a.GroupID != nil {
		g = *a.GroupID
	}
	return g == gid
}

// toViews mirrors Python _to_views: db rows → engine views, with the
// group-level threshold/recovery actions applied (empty = follow
// global) and the quota falling back to the global setting.
func toViews(accounts []db.Account, settings map[string]string, groups []db.Group) []engine.AccountView {
	gmap := map[int64]db.Group{}
	for _, g := range groups {
		gmap[g.ID] = g
	}
	globalQuota := 200.0
	if f, err := strconv.ParseFloat(strings.TrimSpace(settings["quota_gb"]), 64); err == nil {
		globalQuota = f
	}
	views := make([]engine.AccountView, 0, len(accounts))
	for _, a := range accounts {
		gids, _ := db.GetAccountGroupIDs(a.ID)
		v := engine.AccountViewFromDB(a, gids)
		// engine's helper falls back to the NIC monthly total and to
		// quota 200 when traffic is unknown; the scheduler only ever
		// reads traffic_used_gb, and the quota falls back to settings.
		v.UsedGB = a.TrafficUsedGB
		if a.QuotaGB == nil {
			v.QuotaGB = globalQuota
		}
		if v.DailyOnTime == "" {
			v.DailyOnTime = "08:00"
		}
		if v.DailyOffTime == "" {
			v.DailyOffTime = "20:00"
		}
		gid := a.GroupID
		if gid == nil && len(gids) > 0 {
			gid = &gids[0]
		}
		if gid == nil {
			one := int64(1)
			gid = &one
		}
		if g, ok := gmap[*gid]; ok {
			gv := engine.GroupViewFromDB(g)
			v.ExclusionAction = gv.ExclusionAction
			v.RecoveryAction = gv.RecoveryAction
		} else {
			v.ExclusionAction = nil
			v.RecoveryAction = nil
		}
		views = append(views, v)
	}
	return views
}

func toDomainViews(domains []db.Domain) []engine.DomainView {
	out := make([]engine.DomainView, 0, len(domains))
	for _, d := range domains {
		out = append(out, engine.DomainViewFromDB(d))
	}
	return out
}

func toGroupViews(groups []db.Group) []engine.GroupView {
	out := make([]engine.GroupView, 0, len(groups))
	for _, g := range groups {
		out = append(out, engine.GroupViewFromDB(g))
	}
	return out
}

// ---- RunResult ----

// RecoveryItem is one threshold-recovery evaluation outcome.
type RecoveryItem struct {
	AccountID int64   `json:"account_id"`
	Name      string  `json:"name"`
	Rate      float64 `json:"rate"`
	Threshold float64 `json:"threshold"`
	Line      float64 `json:"line"`
	Fallback  bool    `json:"fallback"`
}

// RunResult is one RunOnce round's outcome.
type RunResult struct {
	DryRun                 bool
	Summary                string
	Executed               []string
	Failed                 []engine.ExecuteFailure
	DailySchedule          []string
	ThresholdRecovery      []string
	Assignments            map[int64]int64
	Actions                []engine.Action
	Notifications          []engine.Notification
	Evicted                []int64
	FallbackDomains        []int64
	PausedDomains          []int64
	KeepaliveSkipped       []engine.KeepaliveSkip
	ThresholdRecoveryItems []RecoveryItem
	RanAt                  time.Time
}

// ToMap converts the result to a JSON-friendly map (for jobs/last_run).
func (r *RunResult) ToMap() map[string]interface{} {
	assign := map[string]interface{}{}
	for k, v := range r.Assignments {
		assign[strconv.FormatInt(k, 10)] = v
	}
	actions := []interface{}{}
	for _, a := range r.Actions {
		actions = append(actions, map[string]interface{}{
			"kind": a.Kind, "domain_id": a.DomainID, "account_id": a.AccountID,
			"reason": a.Reason, "detail": a.Detail,
		})
	}
	b, _ := json.Marshal(map[string]interface{}{
		"dry_run": r.DryRun, "summary": r.Summary, "executed": r.Executed,
		"daily_schedule": r.DailySchedule, "threshold_recovery": r.ThresholdRecovery,
		"assignments": assign, "actions": actions,
		"evicted": r.Evicted, "fallback_domains": r.FallbackDomains,
		"paused_domains": r.PausedDomains,
		"ran_at":         r.RanAt.Format(time.RFC3339),
	})
	var out map[string]interface{}
	_ = json.Unmarshal(b, &out)
	return out
}

// LastRun returns the last non-quiet round's result.
func (s *Scheduler) LastRun() map[string]interface{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]interface{}, len(s.lastRun))
	for k, v := range s.lastRun {
		out[k] = v
	}
	return out
}

// dnsCheckFlagKey 是每轮 DNS 核对结果的 flag key，值是 ok / mismatch /
// unknown；/api/public/status 的 dns_confirmed 只数 ok。
func dnsCheckFlagKey(domainID int64) string {
	return fmt.Sprintf("dns_check:%d", domainID)
}

// verifyLiveDNS reads each enabled domain's live record and records it
// on the view. A failed lookup leaves the view unchecked, so the round
// behaves exactly as before (no spurious sync).
func (s *Scheduler) verifyLiveDNS(domains []engine.DomainView) {
	dns := s.dnsOps()
	for i := range domains {
		if !domains[i].Enabled {
			continue
		}
		ip, checked, err := dns.CurrentIP(&domains[i])
		if err != nil || !checked {
			continue
		}
		domains[i].LiveIP = ip
		domains[i].LiveIPChecked = true
	}
}

// recordDNSChecks persists this round's verification outcome per domain:
// ok = 实读值与分配目标的 IP 一致；mismatch = 不一致；unknown = 本轮
// 没读到权威答案或该域名没有分配目标。
func recordDNSChecks(domains []engine.DomainView, plan *engine.Plan, accounts []engine.AccountView) {
	byID := map[int64]engine.AccountView{}
	for _, a := range accounts {
		byID[a.ID] = a
	}
	for _, d := range domains {
		if !d.Enabled {
			continue
		}
		key := dnsCheckFlagKey(d.ID)
		target, ok := plan.Assignments[d.ID]
		if !ok || target == 0 {
			_ = db.SetFlag(key, "unknown")
			continue
		}
		tgt, ok := byID[target]
		if !ok || tgt.PublicIP == "" || !d.LiveIPChecked {
			_ = db.SetFlag(key, "unknown")
			continue
		}
		if d.LiveIP == tgt.PublicIP {
			_ = db.SetFlag(key, "ok")
		} else {
			_ = db.SetFlag(key, "mismatch")
		}
	}
}

// ---- RunOnce ----

// RunOnce runs one reconcile round, mirroring Python run_once.
// dryRun returns the Plan without touching VPS/DNS; refresh=false
// reuses the db snapshot (immediate compare); quiet suppresses the
// "调度完成" event, the job row and the last_run update (DDNS checks);
// forceDynamic treats dynamic mode as due this round.
func (s *Scheduler) RunOnce(dryRun, refresh, quiet, forceDynamic bool) (*RunResult, error) {
	settings, err := s.loadSettings()
	if err != nil {
		return nil, err
	}
	now := s.nowInTZ(settings)
	var preRefresh []db.Account
	if refresh && !dryRun {
		preRefresh, _ = db.ListAccounts()
	}
	var accounts []db.Account
	if refresh && !dryRun {
		accounts, err = s.refreshCloudStatus(settings)
		if err != nil {
			return nil, err
		}
	} else {
		accounts, err = db.ListAccounts()
		if err != nil {
			return nil, err
		}
	}
	rejoined := keepaliveRejoined(preRefresh, accounts, settings, now)
	domains, err := db.ListDomains()
	if err != nil {
		return nil, err
	}
	cfg := engine.ConfigFromSettings(settings)
	groups, _ := db.ListGroups()
	groupViews := toGroupViews(groups)
	fixedByGroup := map[int64]map[string]bool{}
	anchorByGroup := map[int64]*time.Time{}
	for _, g := range groupViews {
		fixed := map[string]bool{}
		if v := db.GetFlag(fmt.Sprintf("fixed_done:%d", g.ID)); v != "" {
			fixed[v] = true
		}
		fixedByGroup[g.ID] = fixed
		anchorByGroup[g.ID] = parseFlagDT(db.GetFlag(fmt.Sprintf("last_time_switch:%d", g.ID)), now)
	}
	legacyFixed := map[string]bool{}
	if v := db.GetFlag("fixed_done"); v != "" {
		legacyFixed[v] = true
	}
	legacyAnchor := parseFlagDT(db.GetFlag("last_time_switch_at"), now)

	recovered := evaluateThresholdRecovery(settings, accounts, now)
	recoveredIDs := map[int64]bool{}
	for _, r := range recovered {
		recoveredIDs[r.account.ID] = true
	}
	prevEvicted := map[int64]bool{}
	if evicted, err := db.ListEvictedAccountIDs(); err == nil {
		for id := range evicted {
			if !recoveredIDs[id] {
				prevEvicted[id] = true
			}
		}
	}
	views := toViews(accounts, settings, groups)
	domViews := toDomainViews(domains)
	// 每轮先实读一次真实 DNS（只读不改）：数据库里的 current_ip
	// 一旦和真实记录脱节，调度器过去永远发现不了——本轮把实读值
	// 写进视图，规划层据此决定是否重同步。读失败的域名本轮保持
	// 未核对状态，行为与以前完全一致。
	s.verifyLiveDNS(domViews)
	plan := s.engineOrDefault().PlanReconcile(views, domViews, cfg, now, engine.PlanOptions{
		FixedDoneDates:       legacyFixed,
		LastTimeSwitchAt:     legacyAnchor,
		Groups:               groupViews,
		FixedDoneByGroup:     fixedByGroup,
		LastSwitchByGroup:    anchorByGroup,
		PreviouslyEvictedIDs: prevEvicted,
		ForceDynamic:         forceDynamic,
	})
	if len(rejoined) > 0 {
		byID := map[int64]db.Account{}
		for _, a := range accounts {
			byID[a.ID] = a
		}
		for i := range plan.Actions {
			act := &plan.Actions[i]
			if act.Kind == engine.ActionStart && act.AccountID != nil {
				if reason, ok := rejoined[*act.AccountID]; ok {
					name := byID[*act.AccountID].Name
					if name == "" {
						name = strconv.FormatInt(*act.AccountID, 10)
					}
					act.Reason = "keepalive_rejoin"
					act.Detail = fmt.Sprintf("%s 流量更新后重新加入保活拉起（%s）", name, reason)
				}
			}
		}
	}
	n := s.notifier(settings)
	notifyFn := func(event, title, body string) { s.notify(n, event, title, body) }

	if dryRun {
		result := &RunResult{
			DryRun: true, Summary: plan.Summary,
			Assignments: plan.Assignments, Actions: plan.Actions,
			Notifications: plan.Notifications, Evicted: plan.EvictedAccountIDs,
			FallbackDomains: plan.FallbackDomainIDs, PausedDomains: plan.PausedDomainIDs,
			KeepaliveSkipped:       plan.KeepaliveSkipped,
			ThresholdRecoveryItems: recoveryItems(recovered),
			RanAt:                  now,
		}
		jobID, err := db.CreateJob("dry_run", now.Unix())
		if err == nil {
			_ = db.FinishJob(jobID, "done", result.ToMap(), now.Unix())
		}
		return result, nil
	}

	// 非 dry-run：把本轮的 DNS 核对结果记下来，供 /api/public/status
	// 的 dns_confirmed 如实上报（以前它只看数据库里有没有记 IP，
	// 记录错了也报“已确认”）。
	recordDNSChecks(domViews, plan, views)
	executed := s.engineOrDefault().ExecutePlan(plan, views, domViews,
		s.cloudOps(), s.dnsOps(), notifyFn, false)
	// Execution failures: one error event per (action, account/domain),
	// cleared once the action succeeds again.
	failedKeys := map[string]bool{}
	for _, f := range executed.Failed {
		fid := f.AccountID
		if fid == 0 {
			fid = f.DomainID
		}
		key := fmt.Sprintf("action_failed_logged:%s:%d", f.Kind, fid)
		failedKeys[key] = true
		if db.GetFlag(key) != "" {
			continue
		}
		_ = db.SetFlag(key, "1")
		label := map[string]string{
			"start": "启动", "stop": "停机",
			"dns": "DNS 切换", "dns_fallback": "DNS 备用切换",
		}[f.Kind]
		if label == "" {
			label = f.Kind
		}
		name := f.Name
		if name == "" {
			name = strconv.FormatInt(fid, 10)
		}
		var accID, domID *int64
		if f.AccountID != 0 {
			accID = int64Ptr(f.AccountID)
		}
		if f.DomainID != 0 {
			domID = int64Ptr(f.DomainID)
		}
		_, _ = db.AddEvent("error", "执行失败",
			fmt.Sprintf("%s %s失败：%s", name, label, f.Error), accID, domID, now.Unix())
	}
	for _, act := range plan.Actions {
		id := int64(0)
		if act.AccountID != nil {
			id = *act.AccountID
		} else if act.DomainID != nil {
			id = *act.DomainID
		}
		k := fmt.Sprintf("action_failed_logged:%s:%d", act.Kind, id)
		if !failedKeys[k] && db.GetFlag(k) != "" {
			_ = db.DeleteFlag(k)
		}
	}
	// Stop-reason marker transitions (keepalive).
	startedByPlan := map[int64]bool{}
	for _, act := range plan.Actions {
		if act.Kind == engine.ActionStart && act.AccountID != nil {
			startedByPlan[*act.AccountID] = true
		}
	}
	for aid := range startedByPlan {
		_ = db.ClearStopReason(aid)
	}
	for _, act := range plan.Actions {
		if act.AccountID == nil {
			continue
		}
		switch {
		case act.Kind == engine.ActionStop && act.Reason == "exclusion":
			_ = db.SetStopReason(*act.AccountID, "threshold", now.Unix())
		case act.Kind == engine.ActionStop && act.Reason == "idle":
			_ = db.SetStopReason(*act.AccountID, "idle", now.Unix())
		}
	}
	logKeepaliveSkips(accounts, plan.KeepaliveSkipped)
	checkThresholdAlarms(settings, accounts, n)

	// Persist (H2): domains whose DNS sync failed this round are
	// skipped, keeping their old current_account_id/current_ip so the
	// next round retries them.
	dnsFailedIDs := map[int64]bool{}
	for _, f := range executed.Failed {
		if (f.Kind == engine.ActionDNS || f.Kind == engine.ActionDNSFallback) && f.DomainID != 0 {
			dnsFailedIDs[f.DomainID] = true
		}
	}
	pausedSet := map[int64]bool{}
	for _, id := range plan.PausedDomainIDs {
		pausedSet[id] = true
	}
	fallbackSet := map[int64]bool{}
	for _, id := range plan.FallbackDomainIDs {
		fallbackSet[id] = true
	}
	fallbackIP := strings.TrimSpace(settings["fallback_address"])
	// 本轮真正执行了 DNS 切换的域名集合。Assignments 只是计划
	// 目标时（未到切换时间/差值不够）绝不能落库为 current，
	// 否则下一轮会按 DNS 不一致静默同步，绕过切换与通知。
	dnsSwitchedIDs := map[int64]bool{}
	for _, act := range plan.Actions {
		if act.Kind == engine.ActionDNS && act.DomainID != nil {
			dnsSwitchedIDs[*act.DomainID] = true
		}
	}
	for _, d := range domains {
		if dnsFailedIDs[d.ID] {
			continue
		}
		switch {
		case pausedSet[d.ID]:
			_, _ = db.UpdateDomain(d.ID, map[string]interface{}{
				"fallback_active": 0, "current_account_id": nil, "current_ip": "0.0.0.0"})
		case fallbackSet[d.ID]:
			active := 0
			if isValidIP(fallbackIP) {
				active = 1
			}
			_, _ = db.UpdateDomain(d.ID, map[string]interface{}{
				"fallback_active": active, "current_account_id": nil})
		default:
			if target, ok := plan.Assignments[d.ID]; ok && target != 0 &&
				(dnsSwitchedIDs[d.ID] || (d.CurrentAccountID != nil && *d.CurrentAccountID == target)) {
				ip := d.CurrentIP
				for _, a := range accounts {
					if a.ID == target && a.PublicIP != "" {
						ip = a.PublicIP
						break
					}
				}
				_, _ = db.UpdateDomain(d.ID, map[string]interface{}{
					"fallback_active": 0, "current_account_id": target, "current_ip": ip})
			}
		}
	}
	if len(plan.GroupIDs) > 0 {
		for gid, date := range plan.FixedDoneByGroup {
			_ = db.SetFlag(fmt.Sprintf("fixed_done:%d", gid), date)
		}
		for gid, at := range plan.TimeSwitchByGroup {
			_ = db.SetFlag(fmt.Sprintf("last_time_switch:%d", gid), at.Format(time.RFC3339))
		}
		for gid, at := range plan.IntervalAnchorByGroup {
			if _, ok := plan.TimeSwitchByGroup[gid]; !ok {
				_ = db.SetFlag(fmt.Sprintf("last_time_switch:%d", gid), at.Format(time.RFC3339))
			}
		}
	} else {
		if plan.FixedDoneDate != "" {
			_ = db.SetFlag("fixed_done", plan.FixedDoneDate)
		}
		if plan.TimeSwitchAt != nil {
			_ = db.SetFlag("last_time_switch_at", plan.TimeSwitchAt.Format(time.RFC3339))
		} else if plan.IntervalAnchorAt != nil {
			_ = db.SetFlag("last_time_switch_at", plan.IntervalAnchorAt.Format(time.RFC3339))
		}
	}
	if !quiet {
		detail := plan.Summary
		if len(executed.Executed) > 0 {
			detail += "；动作：" + strings.Join(executed.Executed, "、")
		}
		_, _ = db.AddEvent("schedule", "调度完成", detail, nil, nil, now.Unix())
	}
	dailySchedule := s.applyDailySchedule(settings, now)
	thresholdRecovery := s.persistThresholdRecovery(settings, accounts, plan, recovered, startedByPlan, now)
	// Daily report + cleanup run at the end of every real round (the
	// Python loop checks them every iteration); both are idempotent
	// via flags.
	s.maybeSendDailyReport(settings, now)
	s.maybeCleanupDaily(settings, now)
	s.maybeAutoBackupDaily(settings, now)

	result := &RunResult{
		DryRun: false, Summary: plan.Summary, Executed: executed.Executed,
		Failed: executed.Failed, DailySchedule: dailySchedule,
		ThresholdRecovery: thresholdRecovery, Assignments: plan.Assignments,
		Actions: plan.Actions, Notifications: plan.Notifications,
		Evicted: plan.EvictedAccountIDs, FallbackDomains: plan.FallbackDomainIDs,
		PausedDomains: plan.PausedDomainIDs, KeepaliveSkipped: plan.KeepaliveSkipped,
		ThresholdRecoveryItems: recoveryItems(recovered),
		RanAt:                  now,
	}
	if !quiet {
		jobID, err := db.CreateJob("schedule", now.Unix())
		if err == nil {
			_ = db.FinishJob(jobID, "done", result.ToMap(), now.Unix())
		}
		s.mu.Lock()
		s.lastRun = result.ToMap()
		s.mu.Unlock()
	}
	s.refreshIdlePrestartTimers(settings, now)
	return result, nil
}

func recoveryItems(recovered []recoveredItem) []RecoveryItem {
	out := make([]RecoveryItem, 0, len(recovered))
	for _, r := range recovered {
		out = append(out, RecoveryItem{
			AccountID: r.account.ID, Name: r.account.Name,
			Rate: r.rate, Threshold: r.threshold, Line: r.line, Fallback: r.fallback,
		})
	}
	return out
}

func (s *Scheduler) cloudOps() engine.CloudOps {
	if s.Cloud != nil {
		return s.Cloud
	}
	return errorCloudOps{err: fmt.Errorf("未配置云操作")}
}

func (s *Scheduler) dnsOps() engine.DNSOps {
	if s.DNS != nil {
		return s.DNS
	}
	return errorDNSOps{err: fmt.Errorf("未配置 DNS 操作")}
}

type errorCloudOps struct{ err error }

func (e errorCloudOps) Start(_ *engine.AccountView) error        { return e.err }
func (e errorCloudOps) Stop(_ *engine.AccountView, _ bool) error { return e.err }

type errorDNSOps struct{ err error }

func (e errorDNSOps) SetRecord(_ *engine.DomainView, _ string) (bool, error) {
	return false, e.err
}

func (e errorDNSOps) CurrentIP(_ *engine.DomainView) (string, bool, error) {
	return "", false, e.err
}

// RefreshCloudStatus refreshes due accounts and returns the updated
// rows (the api-facing wrapper; loads settings itself).
func (s *Scheduler) RefreshCloudStatus() ([]db.Account, error) {
	settings, err := s.loadSettings()
	if err != nil {
		return nil, err
	}
	return s.refreshCloudStatus(settings)
}

// Pause toggles the scheduler_paused setting (api-facing).
func (s *Scheduler) Pause(paused bool) error {
	v := "0"
	if paused {
		v = "1"
	}
	_, err := db.SetSettings(map[string]string{"scheduler_paused": v})
	return err
}

// ---- loop ----

// Start launches the scheduler goroutine (idempotent).
func (s *Scheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return
	}
	s.stopCh = make(chan struct{})
	s.doneCh = make(chan struct{})
	s.wakeCh = make(chan struct{}, 1)
	s.ctx = context.Background()
	if s.prestartTimers == nil {
		s.prestartTimers = map[int64]*time.Timer{}
		s.prestartSwitchAt = map[int64]string{}
	}
	s.running = true
	go s.loop()
}

// Stop halts the loop and cancels pre-start timers, waiting up to
// timeout for the current round to finish.
func (s *Scheduler) Stop(timeout time.Duration) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	close(s.stopCh)
	for _, t := range s.prestartTimers {
		t.Stop()
	}
	s.prestartTimers = map[int64]*time.Timer{}
	s.prestartSwitchAt = map[int64]string{}
	if s.immediateTimer != nil {
		s.immediateTimer.Stop()
	}
	doneCh := s.doneCh
	s.running = false
	s.mu.Unlock()
	select {
	case <-doneCh:
	case <-time.After(timeout):
	}
}

// Wake interrupts the 60s wait so the next round runs promptly.
func (s *Scheduler) Wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// RequestImmediateCompare debounces 5s after a member change, then
// flags an immediate compare (db-only, dynamic treated as due) for the
// scheduler thread's next round.
func (s *Scheduler) RequestImmediateCompare() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.immediateTimer != nil {
		s.immediateTimer.Stop()
	}
	s.immediateTimer = time.AfterFunc(ImmediateCompareDelaySeconds*time.Second, func() {
		s.mu.Lock()
		s.immediateCompare = true
		s.mu.Unlock()
		s.Wake()
	})
}

func (s *Scheduler) takeImmediateCompare() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.immediateCompare {
		s.immediateCompare = false
		return true
	}
	return false
}

// SecondsUntilNextRound mirrors Python seconds_until_next_round: seconds
// until the next round's judgement (60s after the last loop tick ended);
// 60 when no round has run yet.
func (s *Scheduler) SecondsUntilNextRound() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastLoopTick.IsZero() {
		return DDNSCheckIntervalSeconds
	}
	remaining := s.lastLoopTick.Add(DDNSCheckIntervalSeconds * time.Second).Sub(s.now())
	if remaining <= 0 {
		return 0
	}
	return int(remaining.Seconds())
}

func (s *Scheduler) waitOrStop(d time.Duration) bool {
	if s.wakeCh == nil {
		select {
		case <-s.stopCh:
			return false
		case <-time.After(d):
			return true
		}
	}
	select {
	case <-s.stopCh:
		return false
	case <-s.wakeCh:
		return true
	case <-time.After(d):
		return true
	}
}

func safeRun(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("scheduler: %s 失败: %v", name, r)
		}
	}()
	fn()
}

func (s *Scheduler) loop() {
	defer close(s.doneCh)
	var lastFull time.Time
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}
		settings, err := s.loadSettings()
		if err != nil {
			log.Printf("scheduler: 读设置失败: %v", err)
			if !s.waitOrStop(DDNSCheckIntervalSeconds * time.Second) {
				return
			}
			continue
		}
		now := s.nowInTZ(settings)
		safeRun("每日财报检查", func() { s.maybeSendDailyReport(settings, now) })
		safeRun("面板更新通知检查", func() { s.maybeNotifyUpdateDone(settings); s.maybeNotifyUpdate(settings) })
		if settings["scheduler_paused"] == "1" || refreshMinutes(settings) == 0 {
			if !s.waitOrStop(DDNSCheckIntervalSeconds * time.Second) {
				return
			}
			continue
		}
		safeRun("数据清理检查", func() { s.maybeCleanupDaily(settings, now) })
		safeRun("自动备份检查", func() { s.maybeAutoBackupDaily(settings, now) })
		fullInterval := time.Duration(refreshMinutes(settings)) * time.Minute
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("scheduler: 调度轮次失败: %v", r)
					_, _ = db.AddEvent("error", "调度异常", fmt.Sprintf("%v", r), nil, nil, time.Now().Unix())
				}
			}()
			nowTS := s.now()
			switch {
			case s.takeImmediateCompare():
				_, _ = s.RunOnce(false, false, true, true)
			case lastFull.IsZero() || nowTS.Sub(lastFull) >= fullInterval:
				_, _ = s.RunOnce(false, true, false, false)
				lastFull = s.now()
			default:
				_, _ = s.RunOnce(false, true, true, false)
			}
		}()
		safeRun("闲时预启动定时器刷新", func() {
			st, _ := s.loadSettings()
			s.refreshIdlePrestartTimers(st, s.nowInTZ(st))
		})
		s.mu.Lock()
		s.lastLoopTick = s.now()
		s.mu.Unlock()
		if !s.waitOrStop(DDNSCheckIntervalSeconds * time.Second) {
			return
		}
	}
}

// maybeNotifyUpdateDone pushes once when the running version changed
// since last boot (i.e. an update finished and the panel restarted).
func (s *Scheduler) maybeNotifyUpdateDone(settings map[string]string) bool {
	if s.UpdateChecker == nil {
		return false
	}
	st, err := s.UpdateChecker()
	if err != nil || st.CurrentVersion == "" || st.CurrentVersion == "dev" {
		return false
	}
	prev := db.GetFlag("last_running_version")
	if prev == st.CurrentVersion {
		return false
	}
	if prev == "" {
		_ = db.SetFlag("last_running_version", st.CurrentVersion)
		return false // first record, not an update
	}
	title := "面板更新完成"
	body := fmt.Sprintf("已从 %s 更新到 %s。", prev, st.CurrentVersion)
	n := s.notifier(settings)
	sent := n.Send("update_available", title, body, false)
	if len(sent) > 0 {
		// Record only after a successful send, so a disabled toggle or
		// a transient channel failure does not lose the notification.
		_ = db.SetFlag("last_running_version", st.CurrentVersion)
		_, _ = db.AddEvent("update_done", title, body, nil, nil, time.Now().Unix())
		return true
	}
	return false
}

// maybeNotifyUpdate mirrors Python _maybe_notify_update: push once per
// released version when an update is available.
func (s *Scheduler) maybeNotifyUpdate(settings map[string]string) bool {
	if s.UpdateChecker == nil {
		return false
	}
	st, err := s.UpdateChecker()
	if err != nil {
		log.Printf("scheduler: 面板更新检查失败（跳过）: %v", err)
		return false
	}
	if !st.Available || st.LatestVersion == "" {
		return false
	}
	if db.GetFlag("update_notified_version") == st.LatestVersion {
		return false
	}
	title := "面板有新版本"
	body := fmt.Sprintf("当前版本：%s\n最新版本：%s\n%s\n请到面板右上角铃铛点“立即更新”。",
		firstNonEmpty(st.CurrentVersion, "—"), st.LatestVersion,
		strings.SplitN(st.LatestMessage, "\n", 2)[0])
	body = strings.TrimSpace(body)
	n := s.notifier(settings)
	sent := n.Send("update_available", title, body, false)
	if len(sent) > 0 {
		_ = db.SetFlag("update_notified_version", st.LatestVersion)
		_, _ = db.AddEvent("update_available", title, body, nil, nil, time.Now().Unix())
		return true
	}
	if len(n.LastErrors) > 0 {
		var parts []string
		for k, v := range n.LastErrors {
			parts = append(parts, k+"："+v)
		}
		sort.Strings(parts)
		_, _ = db.AddEvent("error", "更新通知发送失败", title+"："+strings.Join(parts, "; "), nil, nil, time.Now().Unix())
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ---- api-facing adapter ----

// APIAdapter adapts Scheduler to the api package's SchedulerIface
// (RunOnce(ctx, dryRun), RefreshCloudStatus(ctx), Pause(ctx), Wake(ctx)).
type APIAdapter struct {
	S *Scheduler
}

// RunOnce runs a dry-run or a full round, returning a JSON-friendly map.
func (a APIAdapter) RunOnce(_ context.Context, dryRun bool) (map[string]interface{}, error) {
	res, err := a.S.RunOnce(dryRun, true, false, false)
	if err != nil {
		return nil, err
	}
	return res.ToMap(), nil
}

// RefreshCloudStatus refreshes due accounts and returns the updated rows.
func (a APIAdapter) RefreshCloudStatus(_ context.Context) ([]db.Account, error) {
	return a.S.RefreshCloudStatus()
}

// Pause toggles the scheduler_paused setting.
func (a APIAdapter) Pause(_ context.Context, paused bool) error {
	return a.S.Pause(paused)
}

// Wake interrupts the loop's wait.
func (a APIAdapter) Wake(_ context.Context) error {
	a.S.Wake()
	return nil
}

// RequestImmediateCompare debounces 5s after a member change, then
// forces a re-compare (see Scheduler.RequestImmediateCompare).
func (a APIAdapter) RequestImmediateCompare() {
	a.S.RequestImmediateCompare()
}

// Ensure APIAdapter's method set is explicit (api.SchedulerIface is
// satisfied structurally by the api package).
var _ = APIAdapter{}

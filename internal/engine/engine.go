// Package engine 是调度引擎的 Go 移植（对应 Python app/engine.py）。
//
// 纯调度逻辑，不依赖 DB / 云 API / DNS：输入快照（视图类型）→ 输出 Plan，
// 再由 ExecutePlan 按 start → dns → stop 三段执行。
//
// 规则摘要（与 Python 注释一致）：
//   - 排序按流量使用率升序；1 分组 = 1 域名，分组内目标永远是池内用量最低者；
//     无分组 legacy 路径多域名按优先级循环分配。
//   - 阈值踢出：使用率 >= 保护阈值即踢出；已踢出者须回落到阈值 - 2% 以下才恢复。
//   - 负载均衡：差值 >= 阈值（percent 默认 10%，gb 默认 10 GB）才切。
//   - 定时轮巡：固定时刻当天仅一次；间隔按上次切换锚点计时。
//   - 动态切换：间隔 max(30, dynamic_interval_minutes)，不看差值。
//   - 保活拉起全部符合条件者，但 manual / threshold 在排除期内不拉，idle 持久不拉。
//   - 切换原因优先级：threshold > daily_window > initial_assign > fixed_time
//     > interval > dynamic > traffic_diff。
//   - 保守原则：流量或状态未知 → 不踢出、不切换、不停机。
//
// 时间说明：本包不做时区转换，直接使用调用方传入的 time.Time 的墙钟字段，
// 与 Python 的 naive datetime 行为一致；调用方应统一传入同一时区的时间。
package engine

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// ---------------------------------------------------------------------------
// 数据视图
// ---------------------------------------------------------------------------

// GroupView 是一个分组：IP 池 + 最多 1 个域名 + 只选一种切换模式（无 both）。
// 空字符串 SwitchMode 表示跟随系统（对应 Python 的 None）；
// 其余可空字段用指针表示：nil = 继承全局设置。
type GroupView struct {
	ID                     int64
	Name                   string
	SwitchMode             string // time | load_balance | dynamic；""=跟随系统
	IntervalHours          *int
	CustomIntervalMinutes  *int
	IntervalStartTime      *string // "HH:MM:SS"，空=继承全局
	FixedSwitchTime        *string
	SwitchDiffMode         *string
	SwitchDiffGB           *float64
	SwitchDiffPct          *float64
	TimeSwitchMode         *string
	DynamicIntervalMinutes *int
	ExclusionAction        *string // none | stop | stop_charging
	RecoveryAction         *string // start | keep_stopped
	IdleAction             *string // none | stop | stop_charging
	Paused                 bool
}

// NormGroupSwitchMode 归一化分组切换模式：非法值回退 load_balance。
// 空字符串表示跟随系统，原样保留。
func NormGroupSwitchMode(s string) string {
	if s == "" {
		return ""
	}
	m := strings.ToLower(strings.TrimSpace(s))
	switch m {
	case "time", "load_balance", "dynamic":
		return m
	default:
		return "load_balance"
	}
}

// NewGroupView 构造 GroupView 并归一化 SwitchMode（对应 Python __post_init__）。
func NewGroupView(id int64, name, switchMode string) GroupView {
	return GroupView{ID: id, Name: name, SwitchMode: NormGroupSwitchMode(switchMode)}
}

// AccountView 是一个实例的调度视图。
type AccountView struct {
	ID                      int64
	Name                    string
	QuotaGB                 float64
	ProtectionThresholdPct  *float64
	SwitchDiffPct           *float64
	SwitchDiffMode          *string // percent | gb（nil=继承全局）
	SwitchDiffGB            *float64
	ExclusionAction         *string // 分组级阈值动作（nil/""=跟随全局）
	Priority                int64
	UsedGB                  *float64 // nil = 未知
	Status                  string   // Running / Stopped / Starting / Pending / "" 未知
	PublicIP                string
	GroupID                 *int64
	GroupIDs                []int64 // 多对多成员关系；为空时回退 GroupID
	DailyScheduleEnabled    bool
	DailyOnTime             string  // 默认 "08:00"
	DailyOffTime            string  // 默认 "20:00"
	RecoveryAction          *string // 分组级恢复动作（nil/""=跟随全局）
	DDNSEnabled             bool
	StopReason              string // manual | threshold | schedule | idle | ""
	ThresholdOverrideAction string // ""=无覆盖；"none"=仅踢出 DDNS、不停机
	ThresholdOverrideMonth  string // 覆盖所属月份（YYYY-MM）
}

// UsageRate 返回流量使用率（百分比）。流量未知或配额为 0 时返回 ok=false。
func (a AccountView) UsageRate() (rate float64, ok bool) {
	return UsageRate(a.UsedGB, a.QuotaGB)
}

// UsageRate 计算使用率：used 为 nil 或 quota 为 0 时返回 ok=false。
func UsageRate(usedGB *float64, quotaGB float64) (rate float64, ok bool) {
	if usedGB == nil || quotaGB == 0 {
		return 0, false
	}
	return *usedGB / quotaGB * 100.0, true
}

// usage_rate 是 UsageRate 的 Python 命名别名（内部使用）。
func usage_rate(usedGB *float64, quotaGB float64) (float64, bool) {
	return UsageRate(usedGB, quotaGB)
}

// DomainView 是一个域名的调度视图。
type DomainView struct {
	ID               int64
	Name             string
	Zone             string
	Priority         int64
	RecordType       string
	TTL              int
	Proxied          bool
	CurrentAccountID *int64
	CurrentIP        string
	// LiveIP 是本轮从 DNS 服务商实读到的记录值（"" = 未读到记录或未核对），
	// LiveIPChecked 表示本轮确实读到了权威答案（含记录不存在）。
	// CurrentIP 只是面板数据库里记的上次同步值——它和真实 DNS 脱节时，
	// 调度器过去永远发现不了，这正是 premium.kadi.eu.org 错指到 C
	// 却无人察觉的原因：数据库和服务账号都写着 A，就再也不会触发同步。
	LiveIP         string
	LiveIPChecked  bool
	FallbackActive bool
	Enabled        bool
	GroupID        *int64 // nil=默认分组；1 分组最多 1 域名
}

// Config 是调度用的全局配置（对应 Python Config + from_settings）。
type Config struct {
	SwitchMode              string // time | load_balance | dynamic | both（默认 both）
	QuotaGB                 float64
	ProtectionThresholdPct  float64
	SwitchDiffPct           float64
	SwitchDiffMode          string // percent | gb
	SwitchDiffGB            float64
	ExclusionAction         string // none | stop | stop_charging
	IdleAction              string // none | stop | stop_charging
	CheckIntervalMinutes    int
	FixedSwitchTime         string // "" = 不启用
	TimeSwitchMode          string // ""=自动；off/interval/fixed_time=显式模式
	IntervalHours           int    // 1/2/3/4/6/12/24；0=用自定义分钟数
	CustomIntervalMinutes   int
	IntervalStartTime       string // 间隔切换的开始时间（锚点），默认 "00:00:00"
	DynamicIntervalMinutes  int    // 仅 dynamic 模式用；默认 30，最少 30
	FallbackAddress         string
	ThresholdRecoveryAction string // start | keep_stopped
}

// DefaultConfig 返回与 Python Config 默认值一致的配置。
func DefaultConfig() Config {
	return Config{
		SwitchMode: "both", QuotaGB: 200, ProtectionThresholdPct: 95,
		SwitchDiffPct: 10, SwitchDiffMode: "percent", SwitchDiffGB: 10,
		ExclusionAction: "none", IdleAction: "none", CheckIntervalMinutes: 60,
		FixedSwitchTime: "", TimeSwitchMode: "", IntervalHours: 6,
		CustomIntervalMinutes: 0, IntervalStartTime: "00:00:00",
		DynamicIntervalMinutes: 30, FallbackAddress: "fallback.example.xyz",
		ThresholdRecoveryAction: "start",
	}
}

func parseFloatDef(s map[string]string, key string, def float64) float64 {
	v, ok := s[key]
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return def
	}
	return f
}

func parseIntDef(s map[string]string, key string, def int) int {
	return int(parseFloatDef(s, key, float64(def)))
}

// ConfigFromSettings 从 settings 键值表构造 Config（对应 Python Config.from_settings）。
// api_refresh_minutes 优先于 check_interval_minutes；非法值回退默认值。
func ConfigFromSettings(s map[string]string) Config {
	cfg := DefaultConfig()
	mode := strings.ToLower(strings.TrimSpace(s["switch_mode"]))
	if mode == "" {
		mode = "both"
	}
	switch mode {
	case "time", "load_balance", "dynamic", "both":
		cfg.SwitchMode = mode
	default:
		cfg.SwitchMode = "both"
	}
	cfg.QuotaGB = parseFloatDef(s, "quota_gb", 200)
	cfg.ProtectionThresholdPct = parseFloatDef(s, "protection_threshold_pct", 95)
	cfg.SwitchDiffPct = parseFloatDef(s, "switch_diff_pct", 10)
	cfg.SwitchDiffMode = strings.TrimSpace(s["switch_diff_mode"])
	if cfg.SwitchDiffMode == "" {
		cfg.SwitchDiffMode = "percent"
	}
	cfg.SwitchDiffGB = parseFloatDef(s, "switch_diff_gb", 10)
	cfg.ExclusionAction = NormExclusion(s["exclusion_action"])
	cfg.IdleAction = NormIdleAction(s["idle_action"])
	if _, ok := s["api_refresh_minutes"]; ok {
		cfg.CheckIntervalMinutes = parseIntDef(s, "api_refresh_minutes", 60)
	} else {
		cfg.CheckIntervalMinutes = parseIntDef(s, "check_interval_minutes", 60)
	}
	cfg.FixedSwitchTime = strings.TrimSpace(s["fixed_switch_time"])
	cfg.TimeSwitchMode = NormTimeSwitchMode(strings.TrimSpace(s["time_switch_mode"]))
	cfg.IntervalHours = parseIntDef(s, "interval_hours", 6)
	cfg.CustomIntervalMinutes = parseIntDef(s, "custom_interval_minutes", 0)
	cfg.IntervalStartTime = strings.TrimSpace(s["interval_start_time"])
	if cfg.IntervalStartTime == "" {
		cfg.IntervalStartTime = "00:00:00"
	}
	cfg.DynamicIntervalMinutes = maxInt(30, parseIntDef(s, "dynamic_interval_minutes", 30))
	cfg.FallbackAddress = strings.TrimSpace(s["fallback_address"])
	if cfg.FallbackAddress == "" {
		cfg.FallbackAddress = "fallback.example.xyz"
	}
	rec := strings.ToLower(strings.TrimSpace(s["threshold_recovery_action"]))
	if rec == "" {
		rec = "start"
	}
	if rec != "start" && rec != "keep_stopped" {
		rec = "start"
	}
	cfg.ThresholdRecoveryAction = rec
	return cfg
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ---------------------------------------------------------------------------
// DB 行 → 视图的转换（字段对照 internal/db/models.go；不做云端快照合并）
// ---------------------------------------------------------------------------

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func intVal(p *int64) *int {
	if p == nil {
		return nil
	}
	n := int(*p)
	return &n
}

func floatVal(p *float64) *float64 {
	if p == nil {
		return nil
	}
	f := *p
	return &f
}

// GroupViewFromDB 把 db.Group 转为调度视图。
func GroupViewFromDB(g db.Group) GroupView {
	v := GroupView{
		ID: g.ID, Name: g.Name,
		SwitchMode:             NormGroupSwitchMode(strVal(g.SwitchMode)),
		IntervalHours:          intVal(g.IntervalHours),
		CustomIntervalMinutes:  intVal(g.CustomIntervalMinutes),
		IntervalStartTime:      g.IntervalStartTime,
		FixedSwitchTime:        g.FixedSwitchTime,
		SwitchDiffMode:         g.SwitchDiffMode,
		SwitchDiffGB:           g.SwitchDiffGB,
		SwitchDiffPct:          g.SwitchDiffPct,
		TimeSwitchMode:         g.TimeSwitchMode,
		DynamicIntervalMinutes: intVal(g.DynamicIntervalMinutes),
		ExclusionAction:        g.ExclusionAction,
		RecoveryAction:         g.RecoveryAction,
		IdleAction:             g.IdleAction,
		Paused:                 g.Paused != 0,
	}
	if g.SwitchMode == nil {
		v.SwitchMode = "" // nil = 跟随系统
	}
	return v
}

// AccountViewFromDB 把 db.Account 转为调度视图。
// UsedGB 取 TrafficUsedGB（CDT 流量源，默认），为空时回退 NicUsedGB；
// 调用方应按 traffic_source 设置覆盖 UsedGB。QuotaGB 为空时默认 200。
func AccountViewFromDB(a db.Account, groupIDs []int64) AccountView {
	quota := 200.0
	if a.QuotaGB != nil {
		quota = *a.QuotaGB
	}
	used := a.TrafficUsedGB
	if used == nil {
		used = a.NicUsedGB
	}
	return AccountView{
		ID: a.ID, Name: a.Name, QuotaGB: quota,
		ProtectionThresholdPct:  a.ProtectionThresholdPct,
		SwitchDiffPct:           a.SwitchDiffPct,
		SwitchDiffMode:          a.SwitchDiffMode,
		SwitchDiffGB:            a.SwitchDiffGB,
		ExclusionAction:         strPtrOrNil(a.ExclusionAction),
		Priority:                a.Priority,
		UsedGB:                  used,
		Status:                  a.InstanceStatus,
		PublicIP:                a.PublicIP,
		GroupID:                 a.GroupID,
		GroupIDs:                groupIDs,
		DailyScheduleEnabled:    a.DailyScheduleEnabled != 0,
		DailyOnTime:             a.DailyOnTime,
		DailyOffTime:            a.DailyOffTime,
		RecoveryAction:          a.RecoveryAction,
		DDNSEnabled:             a.DdnsEnabled != 0,
		StopReason:              a.StopReason,
		ThresholdOverrideAction: a.ThresholdOverrideAction,
		ThresholdOverrideMonth:  a.ThresholdOverrideMonth,
	}
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// DomainViewFromDB 把 db.Domain 转为调度视图。
func DomainViewFromDB(d db.Domain) DomainView {
	return DomainView{
		ID: d.ID, Name: d.Name, Zone: d.Zone, Priority: d.Priority,
		RecordType: d.RecordType, TTL: int(d.TTL), Proxied: d.Proxied != 0,
		CurrentAccountID: d.CurrentAccountID, CurrentIP: d.CurrentIP,
		FallbackActive: d.FallbackActive != 0, Enabled: d.Enabled != 0,
		GroupID: d.GroupID,
	}
}

// ---------------------------------------------------------------------------
// Plan / Action
// ---------------------------------------------------------------------------

// Action kind 取值。
const (
	ActionStart       = "start"
	ActionStop        = "stop"
	ActionDNS         = "dns"
	ActionDNSFallback = "dns_fallback"
	ActionDNSRestore  = "dns_restore"
)

// Action 是 Plan 中的一个待执行动作。
type Action struct {
	Kind         string // start | stop | dns | dns_fallback | dns_restore
	DomainID     *int64
	AccountID    *int64
	TargetIP     string
	Reason       string
	Detail       string
	StopCharging bool // 仅 stop 动作有效：true=节省停机
}

// Notification 是一条待推送通知（event, title, body）。
type Notification struct {
	Event string
	Title string
	Body  string
}

// KeepaliveSkip 是保活本轮跳过的被排除停机实例。
type KeepaliveSkip struct {
	AccountID int64
	Reason    string // manual | threshold | idle
}

// Plan 是 plan_reconcile 的输出。
type Plan struct {
	// Assignments: domain_id -> account_id；0 = 备用地址（fallback）。
	Assignments map[int64]int64
	Actions     []Action
	// Notifications: (event, title, body)。
	Notifications     []Notification
	EvictedAccountIDs []int64
	FallbackDomainIDs []int64
	PausedDomainIDs   []int64 // 已停止分组的域名：DNS 指向 0.0.0.0
	FixedDoneDate     string
	TimeSwitchAt      *time.Time // 本轮触发间隔切换的时刻（需持久化为锚点）
	IntervalAnchorAt  *time.Time // 本轮新建的间隔锚点（首次检查未到点时）
	Summary           string
	KeepaliveSkipped  []KeepaliveSkip
	// 按组输出（分组路径用；legacy 路径为空，由标量字段承载）。
	FixedDoneByGroup      map[int64]string
	TimeSwitchByGroup     map[int64]time.Time
	IntervalAnchorByGroup map[int64]time.Time
	GroupIDs              []int64
}

func newPlan() *Plan {
	return &Plan{
		Assignments:           map[int64]int64{},
		FixedDoneByGroup:      map[int64]string{},
		TimeSwitchByGroup:     map[int64]time.Time{},
		IntervalAnchorByGroup: map[int64]time.Time{},
	}
}

func int64Ptr(v int64) *int64 { return &v }

// ---------------------------------------------------------------------------
// 小工具：时间解析与归一化
// ---------------------------------------------------------------------------

// ParseHHMM 解析 HH:MM，非法值回退 (0, 0)，绝不报错（H1 要求）。
// "03:00:00" 也是非法的（多一段），回退 (0, 0)。
func ParseHHMM(value string) (int, int) {
	parts := strings.Split(value, ":")
	if len(parts) != 2 {
		return 0, 0
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return 0, 0
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0
	}
	return h, m
}

// TimeOfDay 是一天内的时刻。
type TimeOfDay struct {
	Hour, Minute, Second int
}

// ParseHHMMSS 解析 HH:MM:SS（也接受 HH:MM），非法返回 nil。
func ParseHHMMSS(value string) *TimeOfDay {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(strings.TrimSpace(value), ":")
	var h, m, s int
	var err error
	switch len(parts) {
	case 2:
		h, err = strconv.Atoi(parts[0])
		if err != nil {
			return nil
		}
		m, err = strconv.Atoi(parts[1])
		if err != nil {
			return nil
		}
	case 3:
		h, err = strconv.Atoi(parts[0])
		if err != nil {
			return nil
		}
		m, err = strconv.Atoi(parts[1])
		if err != nil {
			return nil
		}
		s, err = strconv.Atoi(parts[2])
		if err != nil {
			return nil
		}
	default:
		return nil
	}
	if h < 0 || h >= 24 || m < 0 || m >= 60 || s < 0 || s >= 60 {
		return nil
	}
	return &TimeOfDay{Hour: h, Minute: m, Second: s}
}

// NormExclusion 归一化阈值动作：evict_ddns 是 none（踢出 DDNS）的别名，
// 空/非法回退 none。
func NormExclusion(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	if v == "" {
		return "none"
	}
	if v == "evict_ddns" {
		return "none"
	}
	switch v {
	case "none", "stop", "stop_charging":
		return v
	default:
		return "none"
	}
}

// NormTimeSwitchMode 归一化按时间切换模式：旧的 night_only 回退为 off
// （关闭一切按时间切换），不静默改成 interval/fixed_time；
// 其余未知值按 Python 原样保留。
func NormTimeSwitchMode(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	if v == "night_only" {
		return "off"
	}
	switch v {
	case "", "auto", "off", "interval", "fixed_time":
		return v
	default:
		return v
	}
}

// NormIdleAction 归一化闲时动作：空/非法回退 none（不处理，现有行为）。
func NormIdleAction(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "none", "stop", "stop_charging":
		return v
	default:
		return "none"
	}
}

// ---------------------------------------------------------------------------
// 生效值（effective）
// ---------------------------------------------------------------------------

func effProtection(a AccountView, cfg Config) float64 {
	if a.ProtectionThresholdPct != nil {
		return *a.ProtectionThresholdPct
	}
	return cfg.ProtectionThresholdPct
}

func effDiff(a AccountView, cfg Config) float64 {
	if a.SwitchDiffPct != nil {
		return *a.SwitchDiffPct
	}
	return cfg.SwitchDiffPct
}

func effDiffMode(a AccountView, cfg Config) string {
	mode := cfg.SwitchDiffMode
	if a.SwitchDiffMode != nil && *a.SwitchDiffMode != "" {
		mode = *a.SwitchDiffMode
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "percent"
	}
	if mode != "percent" && mode != "gb" {
		return "percent"
	}
	return mode
}

func effDiffGB(a AccountView, cfg Config) float64 {
	if a.SwitchDiffGB != nil {
		return *a.SwitchDiffGB
	}
	return cfg.SwitchDiffGB
}

func effExclusion(a AccountView, cfg Config) string {
	excl := cfg.ExclusionAction
	if a.ExclusionAction != nil && *a.ExclusionAction != "" {
		excl = *a.ExclusionAction
	}
	return NormExclusion(excl)
}

func effIdleAction(cfg Config) string {
	return NormIdleAction(cfg.IdleAction)
}

func effRecovery(a AccountView, cfg Config) string {
	v := cfg.ThresholdRecoveryAction
	if a.RecoveryAction != nil && *a.RecoveryAction != "" {
		v = *a.RecoveryAction
	}
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		v = "start"
	}
	if v != "start" && v != "keep_stopped" {
		return "start"
	}
	return v
}

// thresholdOverrideActive 按实例临时阈值动作覆盖是否生效：覆盖动作为 none
// 且覆盖月份等于当前月份（流量重置周期）时生效；跨月后自动失效。
// now 为 nil 时视为无覆盖。
func thresholdOverrideActive(a AccountView, now *time.Time) bool {
	if strings.ToLower(strings.TrimSpace(a.ThresholdOverrideAction)) != "none" {
		return false
	}
	if now == nil {
		return false
	}
	month := strings.TrimSpace(a.ThresholdOverrideMonth)
	return month != "" && month == now.Format("2006-01")
}

func effExclusionOverride(a AccountView, cfg Config, now *time.Time) string {
	if thresholdOverrideActive(a, now) {
		return "none"
	}
	return effExclusion(a, cfg)
}

// keepaliveBlocked 保活是否不得拉起该实例：stop_reason 为 manual 或
// threshold 时返回原因，否则返回 ""。schedule 不由这里排除，idle 只拦
// 文末保活全量拉起循环，不拦切换目标选取。
func keepaliveBlocked(a AccountView) string {
	reason := strings.ToLower(strings.TrimSpace(a.StopReason))
	if reason == "manual" || reason == "threshold" {
		return reason
	}
	return ""
}

// GroupConfig 返回分组的有效配置：分组字段非空时覆盖全局，否则继承全局。
// 分组 switch_mode 为 "" 时跟随系统（沿用全局 switch_mode，both 仍合法）。
// time 模式的分组未显式设置 time_switch_mode 时默认按 interval 走。
// 注意：与 Python 一致，分组级 exclusion_action / recovery_action 不在这里
// 折进 cfg，而是由调度器按所属分组填入 AccountView 的同名字段后逐实例生效。
func GroupConfig(group *GroupView, cfg Config) Config {
	if group == nil {
		return cfg
	}
	g := cfg
	if group.SwitchMode != "" {
		g.SwitchMode = NormGroupSwitchMode(group.SwitchMode)
	}
	if group.IntervalHours != nil {
		g.IntervalHours = *group.IntervalHours
	}
	if group.CustomIntervalMinutes != nil {
		g.CustomIntervalMinutes = *group.CustomIntervalMinutes
	}
	if group.IntervalStartTime != nil {
		g.IntervalStartTime = *group.IntervalStartTime
	}
	if group.FixedSwitchTime != nil {
		g.FixedSwitchTime = *group.FixedSwitchTime
	}
	if group.SwitchDiffMode != nil {
		g.SwitchDiffMode = *group.SwitchDiffMode
	}
	if group.SwitchDiffGB != nil {
		g.SwitchDiffGB = *group.SwitchDiffGB
	}
	if group.SwitchDiffPct != nil {
		g.SwitchDiffPct = *group.SwitchDiffPct
	}
	if group.TimeSwitchMode != nil {
		g.TimeSwitchMode = NormTimeSwitchMode(*group.TimeSwitchMode)
	} else if g.SwitchMode == "time" {
		g.TimeSwitchMode = "interval"
	}
	if group.DynamicIntervalMinutes != nil {
		g.DynamicIntervalMinutes = *group.DynamicIntervalMinutes
	}
	if group.IdleAction != nil {
		g.IdleAction = NormIdleAction(*group.IdleAction)
	}
	return g
}

// group_config 是 GroupConfig 的 Python 命名别名（内部使用）。
func group_config(group *GroupView, cfg Config) Config { return GroupConfig(group, cfg) }

// EffectiveDynamicIntervalMinutes 动态切换的有效间隔（分钟）：默认 30，最少 30。
func EffectiveDynamicIntervalMinutes(cfg Config) int {
	n := cfg.DynamicIntervalMinutes
	if n == 0 {
		n = 30
	}
	return maxInt(30, n)
}

// EffectiveIntervalMinutes 间隔切换的有效间隔（分钟）：dynamic 模式用动态间隔；
// 否则自定义分钟数优先，再 interval_hours 小时；兜底 360 分钟。
func EffectiveIntervalMinutes(cfg Config) int {
	if strings.ToLower(strings.TrimSpace(cfg.SwitchMode)) == "dynamic" {
		return EffectiveDynamicIntervalMinutes(cfg)
	}
	if cfg.CustomIntervalMinutes > 0 {
		return cfg.CustomIntervalMinutes
	}
	if cfg.IntervalHours > 0 {
		return cfg.IntervalHours * 60
	}
	return 360
}

func effective_interval_minutes(cfg Config) int { return EffectiveIntervalMinutes(cfg) }
func effective_dynamic_interval_minutes(cfg Config) int {
	return EffectiveDynamicIntervalMinutes(cfg)
}

// latestScheduledMoment 返回开始时间 + k*间隔、<= now 的最近一个切换时刻。
func latestScheduledMoment(now time.Time, start *TimeOfDay, minutes int) time.Time {
	base := time.Date(now.Year(), now.Month(), now.Day(),
		start.Hour, start.Minute, start.Second, 0, now.Location())
	if base.After(now) {
		base = base.AddDate(0, 0, -1)
	}
	if minutes > 0 {
		step := time.Duration(minutes) * time.Minute
		k := int(now.Sub(base) / step)
		if k > 0 {
			base = base.Add(time.Duration(k) * step)
		}
	}
	return base
}

// IntervalAnchorFor 首次间隔检查时应建立的锚点：有开始时间时取上一个切换时刻，
// 否则返回 nil（调用方用 now 作锚点）。
func IntervalAnchorFor(now time.Time, cfg Config) *time.Time {
	start := ParseHHMMSS(cfg.IntervalStartTime)
	if start == nil {
		return nil
	}
	t := latestScheduledMoment(now, start, EffectiveIntervalMinutes(cfg))
	return &t
}

// IntervalDue 间隔是否到点。锚点存在时：now - anchor >= 间隔即到点。
// 锚点不存在时：有开始时间则看是否落在开始时间+k*间隔的切换时刻附近（1 分钟内），
// 否则不到点；无开始时间时沿用旧逻辑——自定义分钟无整点对齐概念，
// 固定小时看整点对齐（1h=每小时整点，6h=00/06/12/18，24h=每天 00:00）。
func IntervalDue(now time.Time, anchor *time.Time, cfg Config) bool {
	minutes := EffectiveIntervalMinutes(cfg)
	if anchor == nil {
		start := ParseHHMMSS(cfg.IntervalStartTime)
		if start != nil {
			s := latestScheduledMoment(now, start, minutes)
			return now.Sub(s) < time.Minute
		}
		if cfg.CustomIntervalMinutes > 0 {
			return false
		}
		hours := cfg.IntervalHours
		if hours == 0 {
			hours = 6
		}
		if hours == 0 {
			return false
		}
		return now.Minute() == 0 && now.Hour()%hours == 0
	}
	return now.Sub(*anchor) >= time.Duration(minutes)*time.Minute
}

func interval_due(now time.Time, anchor *time.Time, cfg Config) bool {
	return IntervalDue(now, anchor, cfg)
}

// NextSwitchTime 下一次计划切换时刻（仅 time/dynamic 模式），供闲时预启动定时器用。
// 返回 > now 的下一个切换时刻；算不出来、没有计划切换、或切换已到点
// （本轮直接处理，不用预启动）时返回 nil。
func NextSwitchTime(now time.Time, cfg Config, anchor *time.Time, fixedDoneDates map[string]bool) *time.Time {
	if fixedDoneDates == nil {
		fixedDoneDates = map[string]bool{}
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.SwitchMode))
	today := now.Format("2006-01-02")

	nextInterval := func(minutes int) *time.Time {
		if anchor != nil {
			nxt := anchor.Add(time.Duration(minutes) * time.Minute)
			if !nxt.After(now) {
				return nil // 已到点：本轮切换直接处理，不用预启动
			}
			return &nxt
		}
		start := ParseHHMMSS(cfg.IntervalStartTime)
		if start == nil {
			return nil
		}
		base := latestScheduledMoment(now, start, minutes)
		nxt := base.Add(time.Duration(minutes) * time.Minute)
		return &nxt
	}
	nextFixed := func() *time.Time {
		if strings.TrimSpace(cfg.FixedSwitchTime) == "" {
			return nil
		}
		fh, fm := ParseHHMM(cfg.FixedSwitchTime)
		cand := time.Date(now.Year(), now.Month(), now.Day(), fh, fm, 0, 0, now.Location())
		if !cand.After(now) || fixedDoneDates[today] {
			cand = cand.AddDate(0, 0, 1)
		}
		return &cand
	}

	if mode == "dynamic" {
		return nextInterval(EffectiveDynamicIntervalMinutes(cfg))
	}
	if mode != "time" && mode != "both" {
		return nil
	}
	tmode := NormTimeSwitchMode(cfg.TimeSwitchMode)
	if tmode == "" {
		tmode = "auto"
	}
	switch tmode {
	case "interval":
		return nextInterval(EffectiveIntervalMinutes(cfg))
	case "fixed_time":
		return nextFixed()
	case "off":
		return nil
	default:
		// auto：仅固定时刻。
		return nextFixed()
	}
}

func next_switch_time(now time.Time, cfg Config, anchor *time.Time, fixedDoneDates map[string]bool) *time.Time {
	return NextSwitchTime(now, cfg, anchor, fixedDoneDates)
}

// 阈值恢复滞后值（防抖动）：已踢出的账户只有回落到阈值 - 2% 以下才算恢复。
const RecoveryHysteresisPct = 2.0

// IsInDailyWindow 每日定时开关机窗口：未启用=始终在窗口内；
// 启用时仅 [开机, 关机) 内在窗口。关机时间 <= 开机时间表示跨午夜。
func IsInDailyWindow(a AccountView, now time.Time) bool {
	if !a.DailyScheduleEnabled {
		return true
	}
	onTime := a.DailyOnTime
	if onTime == "" {
		onTime = "08:00"
	}
	offTime := a.DailyOffTime
	if offTime == "" {
		offTime = "20:00"
	}
	onH, onM := ParseHHMM(onTime)
	offH, offM := ParseHHMM(offTime)
	onDT := time.Date(now.Year(), now.Month(), now.Day(), onH, onM, 0, 0, now.Location())
	offDT := time.Date(now.Year(), now.Month(), now.Day(), offH, offM, 0, 0, now.Location())
	if !offDT.After(onDT) {
		offDT = offDT.AddDate(0, 0, 1)
	}
	if now.Before(onDT) {
		onDT = onDT.AddDate(0, 0, -1)
		offDT = offDT.AddDate(0, 0, -1)
	}
	return !now.Before(onDT) && now.Before(offDT)
}

func is_in_daily_window(a AccountView, now time.Time) bool { return IsInDailyWindow(a, now) }

// IsAllocatable 可分配：已选中参与 DDNS、流量已知、未超保护阈值、状态已知
// （Running/Stopped/Starting/Pending 均可）、在每日开机窗口内
// （now 为 nil 时跳过窗口判断）。
func IsAllocatable(a AccountView, cfg Config, now *time.Time) bool {
	if !a.DDNSEnabled {
		return false
	}
	rate, ok := a.UsageRate()
	if !ok {
		return false
	}
	if rate >= effProtection(a, cfg) {
		return false
	}
	switch a.Status {
	case "Running", "Stopped", "Starting", "Pending":
	default:
		return false
	}
	if now != nil && !IsInDailyWindow(a, *now) {
		return false
	}
	return true
}

func is_allocatable(a AccountView, cfg Config, now *time.Time) bool {
	return IsAllocatable(a, cfg, now)
}

// SortedAccounts 使用率升序；未知排最后；同率按 priority / id。
func SortedAccounts(accounts []AccountView) []AccountView {
	out := make([]AccountView, len(accounts))
	copy(out, accounts)
	sort.SliceStable(out, func(i, j int) bool {
		ri, oki := out[i].UsageRate()
		rj, okj := out[j].UsageRate()
		if oki != okj {
			return oki // 已知排在未知前
		}
		if oki && ri != rj {
			return ri < rj
		}
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func sorted_accounts(accounts []AccountView) []AccountView { return SortedAccounts(accounts) }

// AssignDomains 域名按优先级 → 最低使用率账户；账户不足时循环。
// 返回 domain_id -> account_id。excludeIDs 为额外排除的账户
// （如仍在恢复滞后区间的已踢出账户）。
func AssignDomains(domains []DomainView, accounts []AccountView, cfg Config, now *time.Time, excludeIDs map[int64]bool) map[int64]int64 {
	pool := []AccountView{}
	for _, a := range SortedAccounts(accounts) {
		if excludeIDs[a.ID] {
			continue
		}
		if IsAllocatable(a, cfg, now) {
			pool = append(pool, a)
		}
	}
	out := map[int64]int64{}
	if len(pool) == 0 {
		return out
	}
	enabled := []DomainView{}
	for _, d := range domains {
		if d.Enabled {
			enabled = append(enabled, d)
		}
	}
	sort.SliceStable(enabled, func(i, j int) bool {
		if enabled[i].Priority != enabled[j].Priority {
			return enabled[i].Priority < enabled[j].Priority
		}
		return enabled[i].ID < enabled[j].ID
	})
	for i, d := range enabled {
		out[d.ID] = pool[i%len(pool)].ID
	}
	return out
}

func assign_domains(domains []DomainView, accounts []AccountView, cfg Config, now *time.Time, excludeIDs map[int64]bool) map[int64]int64 {
	return AssignDomains(domains, accounts, cfg, now, excludeIDs)
}

// ---------------------------------------------------------------------------
// 纯函数：排班
// ---------------------------------------------------------------------------

const (
	// IdlePrestartLeadSeconds 闲时预启动提前量（秒）：time/dynamic 模式按时间提前。
	IdlePrestartLeadSeconds = 30
	// PrestartGBLead 负载均衡预启动差值余量（GB）：差值距阈值 <= 1 GB 时提前开机。
	PrestartGBLead = 1.0
	// PrestartPctLead 负载均衡预启动差值余量（%）：差值距阈值 <= 1% 时提前开机。
	PrestartPctLead = 1.0
)

func recordKeepaliveSkip(plan *Plan, a AccountView, reason string) {
	for _, s := range plan.KeepaliveSkipped {
		if s.AccountID == a.ID && s.Reason == reason {
			return
		}
	}
	plan.KeepaliveSkipped = append(plan.KeepaliveSkipped, KeepaliveSkip{AccountID: a.ID, Reason: reason})
}

// maybeStopEvicted 阈值踢出的第二步（可选停机）：DNS 切换动作已先于本调用入队，
// 这里只按排除操作决定是否追加停机。exclusion=none → 不追加、不停机。
// 同一账户只停一次。
func maybeStopEvicted(plan *Plan, current AccountView, cfg Config, stoppedIDs map[int64]bool, domain DomainView, now *time.Time) {
	if stoppedIDs[current.ID] {
		return
	}
	excl := effExclusionOverride(current, cfg, now)
	if excl == "none" {
		stoppedIDs[current.ID] = true
		return
	}
	if excl == "stop" || excl == "stop_charging" {
		stoppedIDs[current.ID] = true
		usage := ""
		if rate, ok := current.UsageRate(); ok && current.UsedGB != nil {
			usage = fmt.Sprintf("（用量 %.2f%% / %.2f G，阈值 %.0f%%）", rate, *current.UsedGB, effProtection(current, cfg))
		}
		verb := "停机"
		if excl == "stop_charging" {
			verb = "节省停机"
		}
		plan.Actions = append(plan.Actions, Action{
			Kind: ActionStop, DomainID: int64Ptr(domain.ID), AccountID: int64Ptr(current.ID),
			Reason: "exclusion", StopCharging: excl == "stop_charging",
			Detail: fmt.Sprintf("%s 排除操作：%s%s", current.Name, verb, usage),
		})
		plan.Notifications = append(plan.Notifications, Notification{
			Event: "exclusion", Title: "排除操作完成",
			Body: fmt.Sprintf("%s 已执行%s", current.Name, verb),
		})
	}
}

func accountInGroup(a AccountView, gid int64) bool {
	if len(a.GroupIDs) > 0 {
		for _, id := range a.GroupIDs {
			if id == gid {
				return true
			}
		}
		return false
	}
	gidOf := int64(1)
	if a.GroupID != nil {
		gidOf = *a.GroupID
	}
	return gidOf == gid
}

func sortedDomains(domains []DomainView) []DomainView {
	out := []DomainView{}
	for _, d := range domains {
		if d.Enabled {
			out = append(out, d)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func planSingle(accounts []AccountView, domains []DomainView, cfg Config, now time.Time,
	fixedDoneDates map[string]bool, lastTimeSwitchAt *time.Time, grouped bool,
	previouslyEvictedIDs map[int64]bool, groupName string, forceDynamic bool) *Plan {
	if fixedDoneDates == nil {
		fixedDoneDates = map[string]bool{}
	}
	if previouslyEvictedIDs == nil {
		previouslyEvictedIDs = map[int64]bool{}
	}
	today := now.Format("2006-01-02")
	byID := map[int64]AccountView{}
	for _, a := range accounts {
		byID[a.ID] = a
	}
	plan := newPlan()

	// 阈值踢出（带滞后/防抖动）：首次超阈值即踢出；已踢出的账户只有回落到
	// 恢复线（阈值 - 2%）以下才算恢复。流量未知时不踢出、不恢复。
	evictedIDs := map[int64]bool{}
	for _, a := range accounts {
		rate, ok := a.UsageRate()
		if !ok {
			continue
		}
		thr := effProtection(a, cfg)
		if rate >= thr || (previouslyEvictedIDs[a.ID] && rate >= thr-RecoveryHysteresisPct) {
			evictedIDs[a.ID] = true
		}
	}
	for _, a := range SortedAccounts(accounts) {
		if evictedIDs[a.ID] {
			plan.EvictedAccountIDs = append(plan.EvictedAccountIDs, a.ID)
		}
	}
	pool := []AccountView{}
	for _, a := range SortedAccounts(accounts) {
		if !evictedIDs[a.ID] && IsAllocatable(a, cfg, &now) {
			pool = append(pool, a)
		}
	}
	poolIDs := map[int64]bool{}
	for _, a := range pool {
		poolIDs[a.ID] = true
	}

	// 顶层切换模式门控。
	timeEnabled := cfg.SwitchMode == "time" || cfg.SwitchMode == "both"
	diffEnabled := cfg.SwitchMode == "load_balance" || cfg.SwitchMode == "both"
	dynamicEnabled := cfg.SwitchMode == "dynamic"
	tmode := NormTimeSwitchMode(cfg.TimeSwitchMode)
	if tmode == "" {
		tmode = "auto"
	}
	fixedDue := false
	if timeEnabled && (tmode == "auto" || tmode == "fixed_time") && cfg.FixedSwitchTime != "" {
		fh, fm := ParseHHMM(cfg.FixedSwitchTime)
		fixedDue = (now.Hour()*60+now.Minute() >= fh*60+fm) && !fixedDoneDates[today]
	}
	intervalDueFlag := false
	if timeEnabled && tmode == "interval" {
		if IntervalDue(now, lastTimeSwitchAt, cfg) {
			intervalDueFlag = true
		} else if lastTimeSwitchAt == nil {
			// 首次检查：建锚点，本轮不切。
			if anchor := IntervalAnchorFor(now, cfg); anchor != nil {
				plan.IntervalAnchorAt = anchor
			} else {
				t := now
				plan.IntervalAnchorAt = &t
			}
		}
	}
	dynamicDueFlag := false
	if dynamicEnabled {
		if forceDynamic || IntervalDue(now, lastTimeSwitchAt, cfg) {
			dynamicDueFlag = true
		} else if lastTimeSwitchAt == nil {
			if anchor := IntervalAnchorFor(now, cfg); anchor != nil {
				plan.IntervalAnchorAt = anchor
			} else {
				t := now
				plan.IntervalAnchorAt = &t
			}
		}
	}

	var assignments map[int64]int64
	if grouped {
		// 1 分组=1 域名：只取优先级最高的 1 个启用域名，分给池内最低 IP。
		assignments = map[int64]int64{}
		enabled := sortedDomains(domains)
		if len(enabled) > 0 && len(pool) > 0 {
			assignments[enabled[0].ID] = pool[0].ID
		}
	} else {
		assignments = AssignDomains(domains, accounts, cfg, &now, evictedIDs)
	}
	fixedTriggered := false
	intervalTriggered := false
	dynamicTriggered := false
	stoppedIDs := map[int64]bool{}
	startedIDs := map[int64]bool{}

	for _, d := range sortedDomains(domains) {
		targetID, hasTarget := assignments[d.ID]
		// 分组模式：同组第 2 个域名本轮不调度、不进备用。
		if grouped && len(pool) > 0 && !hasTarget {
			continue
		}
		var current *AccountView
		if d.CurrentAccountID != nil {
			if c, ok := byID[*d.CurrentAccountID]; ok {
				cc := c
				current = &cc
			}
		}

		// --- 无可分配 VPS：备用地址 ---
		if !hasTarget {
			plan.Assignments[d.ID] = 0
			plan.FallbackDomainIDs = append(plan.FallbackDomainIDs, d.ID)
			if !d.FallbackActive {
				plan.Actions = append(plan.Actions, Action{
					Kind: ActionDNSFallback, DomainID: int64Ptr(d.ID),
					TargetIP: cfg.FallbackAddress, Reason: "no_allocatable",
					Detail: fmt.Sprintf("%s 无可分配 VPS，切备用地址", d.Name),
				})
				plan.Notifications = append(plan.Notifications, Notification{
					Event: "fallback", Title: "备用地址已启用",
					Body: fmt.Sprintf("%s：无可分配 VPS，已指向备用地址 %s", d.Name, cfg.FallbackAddress),
				})
			}
			if current != nil && evictedIDs[current.ID] {
				rate, _ := current.UsageRate()
				suffix := ""
				if effExclusion(*current, cfg) == "none" {
					suffix = "；排除操作=无，不停机，用量回落后自动恢复。"
				}
				plan.Notifications = append(plan.Notifications, Notification{
					Event: "traffic_protection", Title: "流量保护：账户已跳出",
					Body: fmt.Sprintf("%s 使用率 %.2f%% ≥ 阈值 %.0f%%，%s 已切到备用地址%s",
						current.Name, rate, effProtection(*current, cfg), d.Name, suffix),
				})
				maybeStopEvicted(plan, *current, cfg, stoppedIDs, d, &now)
			}
			continue
		}

		target := byID[targetID]
		plan.Assignments[d.ID] = targetID
		// Assignments 表示本轮结束后实际服务该域名的实例，调度器会
		// 据此落库 current_account_id。未真正切换（未到切换时间/
		// 差值不够/目标无法切 DNS）时必须改回当前实例，否则计划
		// 目标会被误记为当前，下一轮再按 DNS 不一致静默同步，
		// 绕过切换时间与通知（2026-12-13 Premium C→B 事件）。
		keepCurrent := func() {
			if current != nil {
				plan.Assignments[d.ID] = current.ID
			} else {
				delete(plan.Assignments, d.ID)
			}
		}

		// 恢复：之前在备用地址，现在有 VPS 了。
		if d.FallbackActive {
			plan.Notifications = append(plan.Notifications, Notification{
				Event: "fallback", Title: "备用地址已恢复",
				Body: fmt.Sprintf("%s：已有可分配 VPS，恢复指向 %s", d.Name, target.Name),
			})
		}

		// --- 已是目标：只做保活；到切换时间对比后不切换也通知 ---
		if current != nil && current.ID == targetID {
			if fixedDue || intervalDueFlag || dynamicDueFlag {
				reason := "dynamic_switch"
				if fixedDue {
					reason = "fixed_time"
					fixedTriggered = true
				} else if intervalDueFlag {
					reason = "interval_switch"
					intervalTriggered = true
				} else {
					dynamicTriggered = true
				}
				plan.Notifications = append(plan.Notifications, Notification{
					Event: "group_change", Title: "分组动态",
					Body: fmt.Sprintf("组名：【%s】\n内容：%s 对比后仍为最优，维持不变\n动作：%s", groupName, current.Name, switchRuleText(reason, cfg.SwitchMode)),
				})
			}
			if current.Status == "Stopped" && !startedIDs[current.ID] {
				if blocked := keepaliveBlocked(*current); blocked != "" {
					recordKeepaliveSkip(plan, *current, blocked)
				} else {
					startedIDs[current.ID] = true
					plan.Actions = append(plan.Actions, Action{
						Kind: ActionStart, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(current.ID),
						Reason: "keepalive", Detail: fmt.Sprintf("%s 已停机，保活拉起", current.Name),
					})
				}
			} else if current.Status == "Running" && current.PublicIP != "" && (current.PublicIP != d.CurrentIP || (d.LiveIPChecked && current.PublicIP != d.LiveIP)) {
				reason := "ip_changed"
				detail := fmt.Sprintf("%s IP 已变（%s → %s），重新同步", d.Name, ipOrDash(d.CurrentIP), current.PublicIP)
				if d.LiveIPChecked && current.PublicIP != d.LiveIP {
					// 真实 DNS 与服务账号不一致（数据库里的 CurrentIP
					// 可能是对的，但记录本身在外面被改过/同步丢过）：
					// 只看 CurrentIP 永远发现不了，必须按实读值重同步。
					reason = "dns_mismatch"
					detail = fmt.Sprintf("%s 实际 DNS 指向 %s，与服务账号 IP %s 不一致，重新同步", d.Name, ipOrDash(d.LiveIP), current.PublicIP)
				}
				plan.Actions = append(plan.Actions, Action{
					Kind: ActionDNS, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(current.ID),
					TargetIP: current.PublicIP, Reason: reason, Detail: detail,
				})
			}
			continue
		}

		// --- 需要切换：定原因 ---
		// 优先级：阈值踢出 > 每日窗口出窗 > 无人服务（首次分配） > 固定时刻
		// > 间隔 > 动态 > 流量差值。
		serving := current != nil && poolIDs[current.ID] && current.Status == "Running" &&
			func() bool { _, ok := current.UsageRate(); return ok }()
		reason := ""
		if current != nil && evictedIDs[current.ID] {
			reason = "threshold_eviction"
		} else if current != nil && !IsInDailyWindow(*current, now) {
			reason = "daily_window"
		} else if !serving {
			reason = "initial_assign"
		} else if fixedDue {
			reason = "fixed_time"
			fixedTriggered = true
		} else if intervalDueFlag {
			reason = "interval_switch"
			intervalTriggered = true
		} else if dynamicDueFlag {
			reason = "dynamic_switch"
			dynamicTriggered = true
		} else if diffEnabled && current != nil {
			curRate, curOK := current.UsageRate()
			tgtRate, tgtOK := target.UsageRate()
			if curOK && tgtOK {
				if effDiffMode(*current, cfg) == "gb" {
					gapGB := usedOrZero(current.UsedGB) - usedOrZero(target.UsedGB)
					if gapGB >= effDiffGB(*current, cfg) {
						reason = "traffic_diff_gb"
					} else if target.Status == "Stopped" &&
						(strings.ToLower(strings.TrimSpace(target.StopReason)) == "idle" ||
							strings.TrimSpace(target.StopReason) == "") &&
						gapGB >= effDiffGB(*current, cfg)-PrestartGBLead {
						if !startedIDs[target.ID] {
							startedIDs[target.ID] = true
							plan.Actions = append(plan.Actions, Action{
								Kind: ActionStart, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(target.ID),
								Reason: "idle_prestart",
								Detail: fmt.Sprintf("%s 流量差值进入预启动区（差 %.1f GB，阈值 %.0f GB），提前开机",
									target.Name, gapGB, effDiffGB(*current, cfg)),
							})
						}
					}
				} else {
					diff := curRate - tgtRate
					if diff >= effDiff(*current, cfg) {
						reason = "traffic_diff"
					} else if target.Status == "Stopped" &&
						(strings.ToLower(strings.TrimSpace(target.StopReason)) == "idle" ||
							strings.TrimSpace(target.StopReason) == "") &&
						diff >= effDiff(*current, cfg)-PrestartPctLead {
						if !startedIDs[target.ID] {
							startedIDs[target.ID] = true
							plan.Actions = append(plan.Actions, Action{
								Kind: ActionStart, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(target.ID),
								Reason: "idle_prestart",
								Detail: fmt.Sprintf("%s 流量差值进入预启动区（差 %.2f%%，阈值 %.0f%%），提前开机",
									target.Name, diff, effDiff(*current, cfg)),
							})
						}
					}
				}
			}
		}
		if reason == "" {
			keepCurrent()
			continue // 差值不够/未到切换时间，维持现状
		}

		// 目标停机 → 先保活拉起；Running → 切 DNS；中间态有缓存 IP 也切。
		dnsQueued := false
		switch {
		case target.Status == "Stopped":
			if blocked := keepaliveBlocked(target); blocked != "" {
				recordKeepaliveSkip(plan, target, blocked)
				keepCurrent()
				continue
			}
			if !startedIDs[target.ID] {
				startedIDs[target.ID] = true
				plan.Actions = append(plan.Actions, Action{
					Kind: ActionStart, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(target.ID),
					Reason: "keepalive_before_switch",
					Detail: fmt.Sprintf("切换目标 %s 已停机，先保活拉起", target.Name),
				})
			}
			if target.PublicIP != "" {
				plan.Actions = append(plan.Actions, Action{
					Kind: ActionDNS, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(target.ID),
					TargetIP: target.PublicIP, Reason: reason,
					Detail: fmt.Sprintf("%s 待 %s Running 后切过去", d.Name, target.Name),
				})
				dnsQueued = true
			}
		case target.Status == "Running":
			if target.PublicIP == "" {
				keepCurrent()
				continue
			}
			plan.Actions = append(plan.Actions, Action{
				Kind: ActionDNS, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(target.ID),
				TargetIP: target.PublicIP, Reason: reason,
				Detail: fmt.Sprintf("%s → %s（%s）", d.Name, target.Name, reason),
			})
			dnsQueued = true
		default: // Starting / Pending 等中间态
			if target.PublicIP == "" {
				keepCurrent()
				continue
			}
			plan.Actions = append(plan.Actions, Action{
				Kind: ActionDNS, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(target.ID),
				TargetIP: target.PublicIP, Reason: reason,
				Detail: fmt.Sprintf("%s → %s（%s，实例启动中）", d.Name, target.Name, reason),
			})
			dnsQueued = true
		}

		if !dnsQueued {
			// 只拉起了目标、还没切 DNS：当前仍是旧实例，等目标
			// Running 且有 IP 的那轮真正切换时再更新 Assignments。
			keepCurrent()
		}

		if reason == "threshold_eviction" && current != nil {
			excl := effExclusion(*current, cfg)
			rate, _ := current.UsageRate()
			suffix := ""
			if excl == "none" {
				suffix = "；排除操作=无，只踢出、不停机，用量回落后自动恢复。"
			}
			plan.Notifications = append(plan.Notifications,
				Notification{
					Event: "traffic_protection", Title: "流量保护：账户已跳出",
					Body: fmt.Sprintf("%s 使用率 %.2f%% ≥ 阈值 %.0f%%，%s 已切到 %s%s",
						current.Name, rate, effProtection(*current, cfg), d.Name, target.Name, suffix),
				},
				Notification{
					Event: "group_change", Title: "分组动态",
					Body: GroupChangeBody(groupName, current.Name, target.Name, "threshold_eviction", cfg.SwitchMode),
				})
			maybeStopEvicted(plan, *current, cfg, stoppedIDs, d, &now)
		} else if reason == "traffic_diff" || reason == "traffic_diff_gb" ||
			reason == "fixed_time" || reason == "interval_switch" ||
			reason == "dynamic_switch" || reason == "daily_window" {
			var detail string
			switch reason {
			case "daily_window":
				detail = fmt.Sprintf("%s → %s（当前账户 %s 不在每日开机窗口内）", d.Name, target.Name, current.Name)
			case "traffic_diff_gb":
				detail = fmt.Sprintf("%s → %s（按流量差值切换：%.1f - %.1f = %.1f GB ≥ %.0f GB）",
					d.Name, target.Name, usedOrZero(current.UsedGB), usedOrZero(target.UsedGB),
					usedOrZero(current.UsedGB)-usedOrZero(target.UsedGB), effDiffGB(*current, cfg))
			case "interval_switch":
				detail = fmt.Sprintf("%s → %s（间隔切换：每 %d 分钟，不论差值切到用量最低）",
					d.Name, target.Name, EffectiveIntervalMinutes(cfg))
			case "dynamic_switch":
				detail = fmt.Sprintf("%s → %s（动态切换：每 %d 分钟，切到剩余流量最多）",
					d.Name, target.Name, EffectiveDynamicIntervalMinutes(cfg))
			default:
				detail = fmt.Sprintf("%s → %s（%s）", d.Name, target.Name, reason)
			}
			plan.Notifications = append(plan.Notifications,
				Notification{Event: "dns_change", Title: "DNS 指向变化", Body: detail},
				Notification{Event: "group_change", Title: "分组动态",
					Body: GroupChangeBody(groupName, current.Name, target.Name, reason, cfg.SwitchMode)})
		}

		// 闲时动作：DNS 已切到新实例后，停掉旧实例。阈值踢出走
		// maybeStopEvicted，这里不重复处理。
		if dnsQueued && reason != "threshold_eviction" && current != nil &&
			current.ID != target.ID && poolIDs[current.ID] && current.Status == "Running" {
			idle := effIdleAction(cfg)
			if (idle == "stop" || idle == "stop_charging") && !stoppedIDs[current.ID] {
				stoppedIDs[current.ID] = true
				verb := "停机"
				if idle == "stop_charging" {
					verb = "节省停机"
				}
				plan.Actions = append(plan.Actions, Action{
					Kind: ActionStop, DomainID: int64Ptr(d.ID), AccountID: int64Ptr(current.ID),
					Reason: "idle", StopCharging: idle == "stop_charging",
					Detail: fmt.Sprintf("%s 已被 %s 接替，闲时动作：%s", current.Name, target.Name, verb),
				})
			}
		}
	}

	// --- 保活默认拉起全部（不在当前服务/切换目标里的备用停机实例也拉） ---
	for _, a := range SortedAccounts(accounts) {
		if startedIDs[a.ID] || evictedIDs[a.ID] {
			continue
		}
		if a.Status != "Stopped" {
			continue
		}
		if !IsAllocatable(a, cfg, &now) {
			continue
		}
		if effRecovery(a, cfg) == "keep_stopped" {
			continue
		}
		blocked := keepaliveBlocked(a)
		if blocked == "" && strings.ToLower(strings.TrimSpace(a.StopReason)) == "idle" {
			blocked = "idle"
		}
		if blocked != "" {
			recordKeepaliveSkip(plan, a, blocked)
			continue
		}
		startedIDs[a.ID] = true
		plan.Actions = append(plan.Actions, Action{
			Kind: ActionStart, AccountID: int64Ptr(a.ID),
			Reason: "keepalive", Detail: fmt.Sprintf("%s 已停机，保活拉起", a.Name),
		})
	}

	if fixedTriggered {
		plan.FixedDoneDate = today
	}
	if intervalTriggered || dynamicTriggered {
		t := now
		plan.TimeSwitchAt = &t
	}
	plan.Summary = fmt.Sprintf("域名 %d 个，可分配账户 %d 个，踢出 %d 个，备用 %d 个，动作 %d 条",
		len(sortedDomains(domains)), len(pool), len(plan.EvictedAccountIDs),
		len(plan.FallbackDomainIDs), len(plan.Actions))
	return plan
}

func ipOrDash(ip string) string {
	if ip == "" {
		return "—"
	}
	return ip
}

func usedOrZero(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// thresholdApplyAll 阈值动作全局覆盖：超保护阈值的实例，不论是否在分组内、
// 是否被选中参与 DDNS，都按阈值动作处理。Running 且排除操作为
// stop/stop_charging → 追加 stop 动作；none → 只踢出、不停机；
// 已停机 → 只踢出；Starting/Pending → 不中途停。
func thresholdApplyAll(plan *Plan, accounts []AccountView, cfg Config, previouslyEvictedIDs map[int64]bool, now *time.Time) {
	if previouslyEvictedIDs == nil {
		previouslyEvictedIDs = map[int64]bool{}
	}
	stopped := map[int64]bool{}
	for _, a := range plan.Actions {
		if a.Kind == ActionStop && a.AccountID != nil {
			stopped[*a.AccountID] = true
		}
	}
	inEvicted := map[int64]bool{}
	for _, id := range plan.EvictedAccountIDs {
		inEvicted[id] = true
	}
	for _, a := range SortedAccounts(accounts) {
		rate, ok := a.UsageRate()
		if !ok {
			continue
		}
		thr := effProtection(a, cfg)
		if !(rate >= thr || (previouslyEvictedIDs[a.ID] && rate >= thr-RecoveryHysteresisPct)) {
			continue
		}
		if !inEvicted[a.ID] {
			inEvicted[a.ID] = true
			plan.EvictedAccountIDs = append(plan.EvictedAccountIDs, a.ID)
		}
		if a.Status != "Running" {
			continue
		}
		if stopped[a.ID] {
			continue
		}
		excl := effExclusionOverride(a, cfg, now)
		if excl != "stop" && excl != "stop_charging" {
			continue
		}
		stopped[a.ID] = true
		usage := ""
		if a.UsedGB != nil {
			usage = fmt.Sprintf("（用量 %.2f%% / %.2f G，阈值 %.0f%%）", rate, *a.UsedGB, thr)
		}
		verb := "停机"
		if excl == "stop_charging" {
			verb = "节省停机"
		}
		plan.Actions = append(plan.Actions, Action{
			Kind: ActionStop, AccountID: int64Ptr(a.ID), Reason: "exclusion",
			StopCharging: excl == "stop_charging",
			Detail:       fmt.Sprintf("%s 排除操作：%s%s", a.Name, verb, usage),
		})
	}
}

func idleStopGroup(plan *Plan, accounts []AccountView, cfg Config, servingIDs map[int64]bool, started, stopped map[int64]bool, now time.Time) {
	idle := effIdleAction(cfg)
	if idle != "stop" && idle != "stop_charging" {
		return
	}
	for _, a := range SortedAccounts(accounts) {
		if servingIDs[a.ID] || started[a.ID] || stopped[a.ID] {
			continue
		}
		if a.Status != "Running" {
			continue
		}
		if !IsAllocatable(a, cfg, &now) {
			continue
		}
		stopped[a.ID] = true
		verb := "停机"
		if idle == "stop_charging" {
			verb = "节省停机"
		}
		plan.Actions = append(plan.Actions, Action{
			Kind: ActionStop, AccountID: int64Ptr(a.ID), Reason: "idle",
			StopCharging: idle == "stop_charging",
			Detail:       fmt.Sprintf("%s 未在服务，闲时动作：%s", a.Name, verb),
		})
	}
}

// idleStopStandby 闲时动作：停掉未在服务的池内成员（plan_reconcile 末尾，
// 全局视角）。正在服务的集合 = 各域名当前指向的实例 + 本轮各切换目标。
func idleStopStandby(plan *Plan, accounts []AccountView, domains []DomainView, cfg Config, groups []GroupView, grouped bool, now time.Time) {
	servingIDs := map[int64]bool{}
	for _, d := range domains {
		if d.Enabled && d.CurrentAccountID != nil {
			servingIDs[*d.CurrentAccountID] = true
		}
	}
	for _, tid := range plan.Assignments {
		if tid != 0 {
			servingIDs[tid] = true
		}
	}
	started := map[int64]bool{}
	stopped := map[int64]bool{}
	for _, a := range plan.Actions {
		if a.AccountID == nil {
			continue
		}
		if a.Kind == ActionStart {
			started[*a.AccountID] = true
		}
		if a.Kind == ActionStop {
			stopped[*a.AccountID] = true
		}
	}
	if !grouped {
		idleStopGroup(plan, accounts, cfg, servingIDs, started, stopped, now)
		return
	}
	for _, g := range groups {
		if g.Paused {
			continue
		}
		gcfg := GroupConfig(&g, cfg)
		gaccs := []AccountView{}
		for _, a := range accounts {
			if accountInGroup(a, g.ID) {
				gaccs = append(gaccs, a)
			}
		}
		idleStopGroup(plan, gaccs, gcfg, servingIDs, started, stopped, now)
	}
}

// PlanOptions 是 PlanReconcile 的可选参数。
type PlanOptions struct {
	// FixedDoneDates：legacy 固定时刻已执行日期集合（"YYYY-MM-DD"）。
	FixedDoneDates map[string]bool
	// LastTimeSwitchAt：legacy 上次切换锚点（nil=首次检查）。
	LastTimeSwitchAt *time.Time
	// Groups：nil = legacy 单组全量路径；非 nil（含空切片）= 按组独立调度。
	Groups []GroupView
	// FixedDoneByGroup：按组固定时刻已执行日期；未提供某组时回退 FixedDoneDates。
	FixedDoneByGroup map[int64]map[string]bool
	// LastSwitchByGroup：按组上次切换锚点；未提供某组时回退 LastTimeSwitchAt。
	LastSwitchByGroup map[int64]*time.Time
	// PreviouslyEvictedIDs：上一轮已踢出的账户（用于恢复滞后判断）。
	PreviouslyEvictedIDs map[int64]bool
	// ForceDynamic：成员变更触发的立即对比——动态模式本轮视同间隔到点。
	ForceDynamic bool
}

// PlanReconcile 排班入口。
// Groups 为 nil 时走 legacy 单组全量路径（全局 switch_mode，含 both，
// 多域名循环分配保留，旗标用标量参数）；Groups 给出时按组独立调度，
// 每组只用自己的模式（time、load_balance 或 dynamic，无 both），
// 旗标按组命名空间。group_id 为 nil 的账户/域名归默认分组（id=1）。
func PlanReconcile(accounts []AccountView, domains []DomainView, cfg Config, now time.Time, opts PlanOptions) *Plan {
	if opts.Groups == nil {
		plan := planSingle(accounts, domains, cfg, now,
			opts.FixedDoneDates, opts.LastTimeSwitchAt, false,
			opts.PreviouslyEvictedIDs, "默认分组", opts.ForceDynamic)
		thresholdApplyAll(plan, accounts, cfg, opts.PreviouslyEvictedIDs, &now)
		idleStopStandby(plan, accounts, domains, cfg, nil, false, now)
		return plan
	}
	byGID := map[int64]GroupView{}
	for _, g := range opts.Groups {
		byGID[g.ID] = g
	}
	if _, ok := byGID[1]; !ok {
		byGID[1] = GroupView{ID: 1, Name: "默认分组", SwitchMode: "load_balance"}
	}
	orderedGIDs := []int64{}
	for gid := range byGID {
		orderedGIDs = append(orderedGIDs, gid)
	}
	sort.Slice(orderedGIDs, func(i, j int) bool { return orderedGIDs[i] < orderedGIDs[j] })
	merged := newPlan()
	merged.GroupIDs = orderedGIDs
	for _, gid := range orderedGIDs {
		group := byGID[gid]
		gcfg := GroupConfig(&group, cfg)
		gaccs := []AccountView{}
		for _, a := range accounts {
			if accountInGroup(a, gid) {
				gaccs = append(gaccs, a)
			}
		}
		gdoms := []DomainView{}
		for _, d := range domains {
			// 未绑定域名（group_id NULL）不参与任何分组的调度。
			if d.GroupID != nil && *d.GroupID == gid {
				gdoms = append(gdoms, d)
			}
		}
		if len(gaccs) == 0 && len(gdoms) == 0 {
			continue
		}
		if group.Paused {
			// 停止的分组：域名不再解析（指向 0.0.0.0），不分配实例。
			for _, d := range gdoms {
				if d.Enabled {
					merged.PausedDomainIDs = append(merged.PausedDomainIDs, d.ID)
					if d.CurrentIP != "0.0.0.0" {
						merged.Actions = append(merged.Actions, Action{
							Kind: ActionDNS, DomainID: int64Ptr(d.ID),
							TargetIP: "0.0.0.0", Reason: "group_paused",
						})
					}
				}
			}
			continue
		}
		fd := opts.FixedDoneDates
		if opts.FixedDoneByGroup != nil {
			if v, ok := opts.FixedDoneByGroup[gid]; ok {
				fd = v
			} else {
				fd = map[string]bool{}
			}
		}
		anchor := opts.LastTimeSwitchAt
		if opts.LastSwitchByGroup != nil {
			if v, ok := opts.LastSwitchByGroup[gid]; ok {
				anchor = v
			} else {
				anchor = nil
			}
		}
		sub := planSingle(gaccs, gdoms, gcfg, now, fd, anchor, true,
			opts.PreviouslyEvictedIDs, group.Name, opts.ForceDynamic)
		for k, v := range sub.Assignments {
			merged.Assignments[k] = v
		}
		merged.Actions = append(merged.Actions, sub.Actions...)
		merged.Notifications = append(merged.Notifications, sub.Notifications...)
		merged.EvictedAccountIDs = append(merged.EvictedAccountIDs, sub.EvictedAccountIDs...)
		merged.FallbackDomainIDs = append(merged.FallbackDomainIDs, sub.FallbackDomainIDs...)
		merged.KeepaliveSkipped = append(merged.KeepaliveSkipped, sub.KeepaliveSkipped...)
		if sub.FixedDoneDate != "" {
			merged.FixedDoneByGroup[gid] = sub.FixedDoneDate
			merged.FixedDoneDate = sub.FixedDoneDate
		}
		if sub.TimeSwitchAt != nil {
			merged.TimeSwitchByGroup[gid] = *sub.TimeSwitchAt
			merged.TimeSwitchAt = sub.TimeSwitchAt
		}
		if sub.IntervalAnchorAt != nil {
			merged.IntervalAnchorByGroup[gid] = *sub.IntervalAnchorAt
			merged.IntervalAnchorAt = sub.IntervalAnchorAt
		}
	}
	thresholdApplyAll(merged, accounts, cfg, opts.PreviouslyEvictedIDs, &now)
	idleStopStandby(merged, accounts, domains, cfg, opts.Groups, true, now)
	nDom := 0
	for _, d := range domains {
		if d.Enabled {
			nDom++
		}
	}
	merged.Summary = fmt.Sprintf("分组 %d 个，域名 %d 个，可分配账户 %d 个，踢出 %d 个，备用 %d 个，动作 %d 条",
		len(opts.Groups), nDom, countAllocatable(accounts, cfg, now),
		len(merged.EvictedAccountIDs), len(merged.FallbackDomainIDs), len(merged.Actions))
	return merged
}

func countAllocatable(accounts []AccountView, cfg Config, now time.Time) int {
	n := 0
	for _, a := range accounts {
		if IsAllocatable(a, cfg, &now) {
			n++
		}
	}
	return n
}

func plan_reconcile(accounts []AccountView, domains []DomainView, cfg Config, now time.Time, opts PlanOptions) *Plan {
	return PlanReconcile(accounts, domains, cfg, now, opts)
}

// ---------------------------------------------------------------------------
// 执行 Plan（dry_run 时零调用）
// ---------------------------------------------------------------------------

// CloudOps 是调度器提供的云操作接口（测试用 Fake 替换）。
// 对应 Python CloudOps.start/stop；不要 import aliyun 包，避免循环依赖。
type CloudOps interface {
	Start(account *AccountView) error
	Stop(account *AccountView, stopCharging bool) error
}

// DNSOps 是调度器提供的 DNS 操作接口。
// SetRecord 返回 changed 表示是否实际改了记录。
type DNSOps interface {
	SetRecord(domain *DomainView, ip string) (changed bool, err error)
	// CurrentIP reads the live record from the DNS provider without
	// changing it. Returns ("", false, nil) when the lookup itself
	// failed (caller treats the round as unverified); ("", true, nil)
	// when the record is missing.
	CurrentIP(domain *DomainView) (liveIP string, checked bool, err error)
}

// NotifyFunc 是通知回调（event, title, body）。
type NotifyFunc func(event, title, body string)

// ExecuteFailure 是单个执行失败的动作记录。
type ExecuteFailure struct {
	Kind      string
	AccountID int64 // 无账户时为 0
	DomainID  int64 // 无域名时为 0
	Name      string
	Error     string
}

// ExecuteResult 是 ExecutePlan 的返回。
type ExecuteResult struct {
	Executed []string
	Failed   []ExecuteFailure
	DryRun   bool
	Summary  string
}

// ActionReasonLabels 是推送里写原因用的中文标签。
var ActionReasonLabels = map[string]string{
	"keepalive":               "保活拉起",
	"keepalive_before_switch": "切换前保活拉起",
	"keepalive_rejoin":        "流量更新后重新加入",
	"exclusion":               "阈值踢出",
	"idle":                    "闲时动作",
	"idle_prestart":           "闲时预启动",
}

// ReasonLabel 返回原因的中文标签，未知原因返回 fallback。
func ReasonLabel(reason, fallback string) string {
	if v, ok := ActionReasonLabels[strings.ToLower(strings.TrimSpace(reason))]; ok {
		return v
	}
	return fallback
}

// SwitchModeLabels 是分组动态推送的切换模式中文。
var SwitchModeLabels = map[string]string{
	"time":         "定时轮巡",
	"load_balance": "负载均衡",
	"dynamic":      "负载均衡",
}

// SwitchRuleLabels 是分组动态推送的切换规则中文。
var SwitchRuleLabels = map[string]string{
	"traffic_diff":       "流量差值",
	"traffic_diff_gb":    "流量差值",
	"fixed_time":         "固定时刻",
	"interval_switch":    "间隔切换",
	"dynamic_switch":     "动态切换",
	"daily_window":       "每日开机窗口",
	"threshold_eviction": "阈值踢出",
	"manual":             "手动切换",
}

func switchRuleText(reason, switchMode string) string {
	rule, ok := SwitchRuleLabels[strings.ToLower(strings.TrimSpace(reason))]
	if !ok {
		rule = reason
	}
	mode := SwitchModeLabels[strings.ToLower(strings.TrimSpace(switchMode))]
	if mode != "" && mode != rule {
		return mode + " " + rule
	}
	return rule
}

// GroupChangeBody 返回分组动态推送正文。
func GroupChangeBody(groupName, currentName, targetName, reason, switchMode string) string {
	return fmt.Sprintf("组名：【%s】\n内容：%s 已替换为 %s\n动作：%s", groupName, currentName, targetName, switchRuleText(reason, switchMode))
}

func briefErr(err error) string {
	msg := strings.TrimSpace(err.Error())
	if i := strings.Index(msg, "RequestID"); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	if msg == "" {
		msg = fmt.Sprintf("%T", err)
	}
	return msg
}

// ExecutePlan 三段式执行，强制顺序 start → dns/dns_fallback → stop：
// 停机永远在 DNS 切换之后（即使 Plan 动作顺序被打乱），dry_run 直接返回，
// 不调任何外部接口。单个动作失败不中断整轮：失败的动作记进 Failed，
// 其余动作继续执行。
func ExecutePlan(plan *Plan, accounts []AccountView, domains []DomainView, cloud CloudOps, dns DNSOps, notify NotifyFunc, dryRun bool) ExecuteResult {
	if dryRun {
		return ExecuteResult{Executed: []string{}, Failed: []ExecuteFailure{}, DryRun: true, Summary: plan.Summary}
	}
	byAcc := map[int64]*AccountView{}
	for i := range accounts {
		byAcc[accounts[i].ID] = &accounts[i]
	}
	byDom := map[int64]*DomainView{}
	for i := range domains {
		byDom[domains[i].ID] = &domains[i]
	}
	executed := []string{}
	failed := []ExecuteFailure{}

	// 1) 保活拉起
	for _, act := range plan.Actions {
		if act.Kind != ActionStart || act.AccountID == nil {
			continue
		}
		acc, ok := byAcc[*act.AccountID]
		if !ok {
			continue
		}
		if err := cloud.Start(acc); err != nil {
			failed = append(failed, ExecuteFailure{Kind: ActionStart, AccountID: acc.ID, DomainID: domainIDOrZero(act.DomainID), Name: acc.Name, Error: briefErr(err)})
			continue
		}
		executed = append(executed, "start:"+acc.Name)
		var dom *DomainView
		if act.DomainID != nil {
			dom = byDom[*act.DomainID]
		}
		body := acc.Name + " 已启动"
		if act.Detail != "" {
			body += "（" + act.Detail + "）"
		}
		if dom != nil {
			body += "，域名：" + dom.Name
		}
		body += "，原因：" + ReasonLabel(act.Reason, "保活拉起")
		plan.Notifications = append(plan.Notifications, Notification{Event: "instance_start", Title: "实例启动", Body: body})
	}
	// 2) DNS 切换 / 备用地址
	for _, act := range plan.Actions {
		if act.Kind != ActionDNS && act.Kind != ActionDNSFallback {
			continue
		}
		if act.DomainID == nil {
			continue
		}
		dom, ok := byDom[*act.DomainID]
		if !ok {
			continue
		}
		changed, err := dns.SetRecord(dom, act.TargetIP)
		if err != nil {
			failed = append(failed, ExecuteFailure{Kind: act.Kind, DomainID: dom.ID, Name: dom.Name, Error: briefErr(err)})
			continue
		}
		suffix := " unchanged"
		if changed {
			suffix = " changed"
		}
		executed = append(executed, fmt.Sprintf("%s:%s->%s%s", act.Kind, dom.Name, act.TargetIP, suffix))
		if act.Kind == ActionDNS && (act.Reason == "ip_changed" || act.Reason == "group_paused") {
			body := act.Detail
			if body == "" {
				body = fmt.Sprintf("%s → %s（%s）", dom.Name, act.TargetIP, act.Reason)
			}
			plan.Notifications = append(plan.Notifications, Notification{Event: "dns_change", Title: "DNS 指向变化", Body: body})
		}
	}
	// 3) 排除停机（最后）
	for _, act := range plan.Actions {
		if act.Kind != ActionStop || act.AccountID == nil {
			continue
		}
		acc, ok := byAcc[*act.AccountID]
		if !ok {
			continue
		}
		if err := cloud.Stop(acc, act.StopCharging); err != nil {
			failed = append(failed, ExecuteFailure{Kind: ActionStop, AccountID: acc.ID, DomainID: domainIDOrZero(act.DomainID), Name: acc.Name, Error: briefErr(err)})
			continue
		}
		executed = append(executed, "stop:"+acc.Name)
		var dom *DomainView
		if act.DomainID != nil {
			dom = byDom[*act.DomainID]
		}
		stopKind := "普通停机"
		if act.StopCharging {
			stopKind = "节省停机"
		}
		body := fmt.Sprintf("%s 已停机（%s", acc.Name, stopKind)
		if act.Detail != "" {
			body += "：" + act.Detail
		}
		if dom != nil {
			body += "，域名：" + dom.Name
		}
		body += "，原因：" + ReasonLabel(act.Reason, "排除操作")
		plan.Notifications = append(plan.Notifications, Notification{Event: "instance_stop", Title: "实例停机", Body: body})
	}
	if notify != nil {
		for _, n := range plan.Notifications {
			notify(n.Event, n.Title, n.Body)
		}
	}
	return ExecuteResult{Executed: executed, Failed: failed, DryRun: false, Summary: plan.Summary}
}

func domainIDOrZero(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func execute_plan(plan *Plan, accounts []AccountView, domains []DomainView, cloud CloudOps, dns DNSOps, notify NotifyFunc, dryRun bool) ExecuteResult {
	return ExecutePlan(plan, accounts, domains, cloud, dns, notify, dryRun)
}

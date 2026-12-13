package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func fptr(v float64) *float64 { return &v }
func sptr(v string) *string   { return &v }
func iptr(v int64) *int64     { return &v }

func utc(y, mo, d, h, mi, s int) time.Time {
	return time.Date(y, time.Month(mo), d, h, mi, s, 0, time.UTC)
}

// mkAccount 构造一个默认可分配的实例：配额 200GB，Running，参与 DDNS。
func mkAccount(id int64, usedGB float64, status, ip string) AccountView {
	return AccountView{
		ID: id, Name: fmt.Sprintf("acc-%d", id), QuotaGB: 200,
		UsedGB: fptr(usedGB), Status: status, PublicIP: ip, DDNSEnabled: true,
	}
}

func mkDomain(id int64, currentAccountID *int64, currentIP string) DomainView {
	return DomainView{ID: id, Name: fmt.Sprintf("d%d.example.com", id), Enabled: true,
		CurrentAccountID: currentAccountID, CurrentIP: currentIP}
}

func hasAction(plan *Plan, kind string, accountID int64) bool {
	for _, a := range plan.Actions {
		if a.Kind == kind && a.AccountID != nil && *a.AccountID == accountID {
			return true
		}
	}
	return false
}

func hasDNSAction(plan *Plan, domainID, accountID int64) bool {
	for _, a := range plan.Actions {
		if a.Kind == ActionDNS && a.DomainID != nil && *a.DomainID == domainID &&
			a.AccountID != nil && *a.AccountID == accountID {
			return true
		}
	}
	return false
}

// --- 时间解析 ---

func TestParseHHMM_InvalidNeverErrors(t *testing.T) {
	for _, in := range []string{"25:99", "garbage", "03:00:00", "", "ab:cd", "24:00", "12:60"} {
		if h, m := ParseHHMM(in); h != 0 || m != 0 {
			t.Errorf("ParseHHMM(%q) = (%d,%d), want (0,0)", in, h, m)
		}
	}
	if h, m := ParseHHMM("03:00"); h != 3 || m != 0 {
		t.Errorf("ParseHHMM(03:00) = (%d,%d), want (3,0)", h, m)
	}
	if h, m := ParseHHMM("23:59"); h != 23 || m != 59 {
		t.Errorf("ParseHHMM(23:59) = (%d,%d), want (23,59)", h, m)
	}
}

func TestParseHHMMSS(t *testing.T) {
	if v := ParseHHMMSS("03:00:00"); v == nil || v.Hour != 3 || v.Minute != 0 || v.Second != 0 {
		t.Errorf("ParseHHMMSS(03:00:00) = %+v, want 03:00:00", v)
	}
	if v := ParseHHMMSS("03:00"); v == nil || v.Hour != 3 || v.Minute != 0 || v.Second != 0 {
		t.Errorf("ParseHHMMSS(03:00) = %+v, want 03:00:00", v)
	}
	for _, in := range []string{"25:99:00", "garbage", "", "03:00:60", "1:2:3:4"} {
		if v := ParseHHMMSS(in); v != nil {
			t.Errorf("ParseHHMMSS(%q) = %+v, want nil", in, v)
		}
	}
}

func TestNormFunctions(t *testing.T) {
	if got := NormExclusion("evict_ddns"); got != "none" {
		t.Errorf("NormExclusion(evict_ddns) = %q, want none", got)
	}
	if got := NormExclusion("bogus"); got != "none" {
		t.Errorf("NormExclusion(bogus) = %q, want none", got)
	}
	if got := NormExclusion("stop_charging"); got != "stop_charging" {
		t.Errorf("NormExclusion(stop_charging) = %q", got)
	}
	if got := NormIdleAction("bogus"); got != "none" {
		t.Errorf("NormIdleAction(bogus) = %q, want none", got)
	}
	if got := NormIdleAction("stop"); got != "stop" {
		t.Errorf("NormIdleAction(stop) = %q", got)
	}
	if got := NormTimeSwitchMode("night_only"); got != "off" {
		t.Errorf("NormTimeSwitchMode(night_only) = %q, want off", got)
	}
	if got := NormTimeSwitchMode("interval"); got != "interval" {
		t.Errorf("NormTimeSwitchMode(interval) = %q", got)
	}
}

// --- 使用率 ---

func TestUsageRate(t *testing.T) {
	a := mkAccount(1, 190, "Running", "1.1.1.1")
	if rate, ok := a.UsageRate(); !ok || rate != 95 {
		t.Errorf("UsageRate = (%v,%v), want (95,true)", rate, ok)
	}
	b := mkAccount(2, 0, "Running", "1.1.1.2")
	b.UsedGB = nil
	if _, ok := b.UsageRate(); ok {
		t.Error("unknown traffic must return ok=false")
	}
	c := mkAccount(3, 10, "Running", "1.1.1.3")
	c.QuotaGB = 0
	if _, ok := c.UsageRate(); ok {
		t.Error("zero quota must return ok=false")
	}
}

// --- 阈值踢出与恢复滞后 ---

func TestThresholdEvictionAndRecoveryHysteresis(t *testing.T) {
	cfg := DefaultConfig() // 阈值 95%
	now := utc(2026, 12, 3, 10, 0, 0)
	// 190GB/200 = 95%：恰在阈值上，踢出。
	over := mkAccount(1, 190, "Running", "1.1.1.1")
	under := mkAccount(2, 100, "Running", "1.1.1.2")
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile([]AccountView{over, under}, []DomainView{dom}, cfg, now, PlanOptions{})
	if plan.Assignments[1] != 2 {
		t.Errorf("evicted account still assigned: assignments=%v", plan.Assignments)
	}
	if len(plan.EvictedAccountIDs) != 1 || plan.EvictedAccountIDs[0] != 1 {
		t.Errorf("EvictedAccountIDs = %v, want [1]", plan.EvictedAccountIDs)
	}
	// 188GB = 94%：仍在恢复线（93%）之上、阈值之下，已踢出者不恢复。
	prev := map[int64]bool{1: true}
	still := mkAccount(1, 188, "Running", "1.1.1.1")
	plan2 := PlanReconcile([]AccountView{still, under}, []DomainView{dom}, cfg, now,
		PlanOptions{PreviouslyEvictedIDs: prev})
	if plan2.Assignments[1] != 2 {
		t.Errorf("94%% in hysteresis band must stay evicted: assignments=%v", plan2.Assignments)
	}
	// 184GB = 92%：低于恢复线 93%，恢复入池（不再被踢出）；与用量 93% 的
	// 对手相比又是池内最低者，重新成为切换目标。
	under2 := mkAccount(2, 186, "Running", "1.1.1.2")
	recovered := mkAccount(1, 184, "Running", "1.1.1.1")
	plan3 := PlanReconcile([]AccountView{recovered, under2}, []DomainView{dom}, cfg, now,
		PlanOptions{PreviouslyEvictedIDs: prev})
	if plan3.Assignments[1] != 1 {
		t.Errorf("92%% below recovery line must be readmitted: assignments=%v", plan3.Assignments)
	}
	if len(plan3.EvictedAccountIDs) != 0 {
		t.Errorf("EvictedAccountIDs = %v, want []", plan3.EvictedAccountIDs)
	}
}

func TestWholePoolOverThresholdFallsBack(t *testing.T) {
	cfg := DefaultConfig()
	now := utc(2026, 12, 3, 10, 0, 0)
	accs := []AccountView{mkAccount(1, 196, "Running", "1.1.1.1"), mkAccount(2, 198, "Running", "1.1.1.2")}
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile(accs, []DomainView{dom}, cfg, now, PlanOptions{})
	if plan.Assignments[1] != 0 {
		t.Errorf("whole pool over threshold must fall back: assignments=%v", plan.Assignments)
	}
	if len(plan.FallbackDomainIDs) != 1 {
		t.Errorf("FallbackDomainIDs = %v, want [1]", plan.FallbackDomainIDs)
	}
	if !hasAction(plan, ActionDNSFallback, 0) && len(plan.Actions) == 0 {
		t.Error("expected a dns_fallback action")
	}
}

// --- 差值边界 ---

func TestTrafficDiffBoundary_EqualTriggers(t *testing.T) {
	cfg := DefaultConfig() // both 模式，差值阈值 10%
	now := utc(2026, 12, 3, 10, 0, 0)
	// 当前 100GB=50%，候选 80GB=40%，差值恰好 10% → 切。
	cur := mkAccount(1, 100, "Running", "1.1.1.1")
	cand := mkAccount(2, 80, "Running", "1.1.1.2")
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now, PlanOptions{})
	if !hasDNSAction(plan, 1, 2) {
		t.Errorf("diff exactly at threshold must switch: actions=%+v", plan.Actions)
	}
	// 差值 9.5%（当前 99GB=49.5%，候选 80GB=40%）→ 不切。
	cur2 := mkAccount(1, 99, "Running", "1.1.1.1")
	plan2 := PlanReconcile([]AccountView{cur2, cand}, []DomainView{dom}, cfg, now, PlanOptions{})
	if hasDNSAction(plan2, 1, 2) {
		t.Errorf("diff below threshold must not switch: actions=%+v", plan2.Actions)
	}
}

func TestTrafficDiffGBBoundary_EqualTriggers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwitchDiffMode = "gb"
	now := utc(2026, 12, 3, 10, 0, 0)
	cur := mkAccount(1, 100, "Running", "1.1.1.1")
	cand := mkAccount(2, 90, "Running", "1.1.1.2") // 差值恰好 10GB → 切
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now, PlanOptions{})
	if !hasDNSAction(plan, 1, 2) {
		t.Errorf("GB diff exactly at threshold must switch: actions=%+v", plan.Actions)
	}
	cand2 := mkAccount(2, 91, "Running", "1.1.1.2") // 差值 9GB → 不切
	plan2 := PlanReconcile([]AccountView{cur, cand2}, []DomainView{dom}, cfg, now, PlanOptions{})
	if hasDNSAction(plan2, 1, 2) {
		t.Errorf("GB diff below threshold must not switch: actions=%+v", plan2.Actions)
	}
}

// --- 固定时刻当天一次 ---

func TestFixedTimeOncePerDay(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwitchMode = "time"
	cfg.FixedSwitchTime = "03:00"
	cfg.TimeSwitchMode = "fixed_time"
	now := utc(2026, 12, 3, 3, 5, 0) // 03:05，已过固定时刻
	cur := mkAccount(1, 100, "Running", "1.1.1.1")
	cand := mkAccount(2, 99, "Running", "1.1.1.2") // 差值仅 0.5%，固定时刻仍应切
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now, PlanOptions{})
	if !hasDNSAction(plan, 1, 2) {
		t.Errorf("fixed time due must switch: actions=%+v", plan.Actions)
	}
	if plan.FixedDoneDate != "2026-12-03" {
		t.Errorf("FixedDoneDate = %q, want 2026-12-03", plan.FixedDoneDate)
	}
	// 同一天已执行过 → 不再切。
	plan2 := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now,
		PlanOptions{FixedDoneDates: map[string]bool{"2026-12-03": true}})
	if hasDNSAction(plan2, 1, 2) {
		t.Errorf("fixed time must fire only once per day: actions=%+v", plan2.Actions)
	}
	// 固定时刻未到（02:00）→ 不切。
	early := utc(2026, 12, 3, 2, 0, 0)
	plan3 := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, early, PlanOptions{})
	if hasDNSAction(plan3, 1, 2) {
		t.Errorf("fixed time not yet due must not switch: actions=%+v", plan3.Actions)
	}
}

// --- 间隔锚点 ---

func TestIntervalAnchor_FirstCheckSetsAnchorWithoutSwitching(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwitchMode = "time"
	cfg.TimeSwitchMode = "interval"
	cfg.IntervalHours = 6
	now := utc(2026, 12, 3, 10, 0, 0)
	cur := mkAccount(1, 100, "Running", "1.1.1.1")
	cand := mkAccount(2, 50, "Running", "1.1.1.2")
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	// 首次检查（无锚点）：建锚点，本轮不切。
	plan := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now,
		PlanOptions{LastTimeSwitchAt: nil})
	if hasDNSAction(plan, 1, 2) {
		t.Errorf("first interval check must not switch: actions=%+v", plan.Actions)
	}
	if plan.IntervalAnchorAt == nil {
		t.Error("first interval check must set an anchor")
	}
	// 锚点 7 小时前（间隔 6h）：now-anchor >= 间隔 → 切。
	anchor := utc(2026, 12, 3, 3, 0, 0)
	plan2 := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now,
		PlanOptions{LastTimeSwitchAt: &anchor})
	if !hasDNSAction(plan2, 1, 2) {
		t.Errorf("interval due must switch: actions=%+v", plan2.Actions)
	}
	if plan2.TimeSwitchAt == nil || !plan2.TimeSwitchAt.Equal(now) {
		t.Errorf("TimeSwitchAt = %v, want %v", plan2.TimeSwitchAt, now)
	}
	// 锚点 5 小时前：未到点 → 不切。
	anchor2 := utc(2026, 12, 3, 5, 0, 0)
	plan3 := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now,
		PlanOptions{LastTimeSwitchAt: &anchor2})
	if hasDNSAction(plan3, 1, 2) {
		t.Errorf("interval not due must not switch: actions=%+v", plan3.Actions)
	}
}

func TestIntervalDue_NoAnchorClockAlignment(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwitchMode = "time"
	cfg.TimeSwitchMode = "interval"
	cfg.IntervalHours = 6
	cfg.IntervalStartTime = "" // 无开始时间：走整点对齐
	if !IntervalDue(utc(2026, 12, 3, 6, 0, 0), nil, cfg) {
		t.Error("06:00 with 6h interval must be due")
	}
	if IntervalDue(utc(2026, 12, 3, 7, 0, 0), nil, cfg) {
		t.Error("07:00 with 6h interval must not be due")
	}
	if IntervalDue(utc(2026, 12, 3, 6, 30, 0), nil, cfg) {
		t.Error("06:30 must not be due (minute != 0)")
	}
}

func TestNextSwitchTime(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwitchMode = "dynamic"
	cfg.DynamicIntervalMinutes = 30
	anchor := utc(2026, 12, 3, 10, 0, 0)
	nxt := NextSwitchTime(utc(2026, 12, 3, 10, 10, 0), cfg, &anchor, nil)
	if nxt == nil || !nxt.Equal(utc(2026, 12, 3, 10, 30, 0)) {
		t.Errorf("next dynamic switch = %v, want 10:30", nxt)
	}
	// 已到点（锚点+间隔 <= now）→ nil，本轮直接处理。
	nxt2 := NextSwitchTime(utc(2026, 12, 3, 10, 30, 0), cfg, &anchor, nil)
	if nxt2 != nil {
		t.Errorf("due switch must return nil next time, got %v", nxt2)
	}
	// 固定时刻：今天已过 → 明天。
	cfg2 := DefaultConfig()
	cfg2.SwitchMode = "time"
	cfg2.TimeSwitchMode = "fixed_time"
	cfg2.FixedSwitchTime = "03:00"
	nxt3 := NextSwitchTime(utc(2026, 12, 3, 10, 0, 0), cfg2, nil, nil)
	if nxt3 == nil || !nxt3.Equal(utc(2026, 12, 4, 3, 0, 0)) {
		t.Errorf("next fixed switch = %v, want 2026-12-04 03:00", nxt3)
	}
}

// --- 每日窗口 / 可分配 ---

func TestIsInDailyWindow_CrossMidnight(t *testing.T) {
	a := mkAccount(1, 10, "Running", "1.1.1.1")
	a.DailyScheduleEnabled = true
	a.DailyOnTime = "20:00"
	a.DailyOffTime = "08:00" // 跨午夜：20:00 开机，次日 08:00 关机
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{utc(2026, 12, 3, 23, 0, 0), true},
		{utc(2026, 12, 3, 7, 59, 0), true},
		{utc(2026, 12, 3, 8, 0, 0), false},
		{utc(2026, 12, 3, 12, 0, 0), false},
		{utc(2026, 12, 3, 20, 0, 0), true},
		{utc(2026, 12, 3, 19, 59, 0), false},
	} {
		if got := IsInDailyWindow(a, tc.now); got != tc.want {
			t.Errorf("IsInDailyWindow(%v) = %v, want %v", tc.now, got, tc.want)
		}
	}
	b := mkAccount(2, 10, "Running", "1.1.1.2")
	if !IsInDailyWindow(b, utc(2026, 12, 3, 3, 0, 0)) {
		t.Error("schedule disabled must always be in window")
	}
}

func TestIsAllocatable(t *testing.T) {
	cfg := DefaultConfig()
	now := utc(2026, 12, 3, 10, 0, 0)
	ok := mkAccount(1, 10, "Running", "1.1.1.1")
	if !IsAllocatable(ok, cfg, &now) {
		t.Error("healthy account must be allocatable")
	}
	noDDNS := mkAccount(2, 10, "Running", "1.1.1.2")
	noDDNS.DDNSEnabled = false
	if IsAllocatable(noDDNS, cfg, &now) {
		t.Error("ddns disabled must not be allocatable")
	}
	unknown := mkAccount(3, 10, "Running", "1.1.1.3")
	unknown.UsedGB = nil
	if IsAllocatable(unknown, cfg, &now) {
		t.Error("unknown traffic must not be allocatable")
	}
	over := mkAccount(4, 196, "Running", "1.1.1.4")
	if IsAllocatable(over, cfg, &now) {
		t.Error("over-threshold must not be allocatable")
	}
	badStatus := mkAccount(5, 10, "Error", "1.1.1.5")
	if IsAllocatable(badStatus, cfg, &now) {
		t.Error("unknown status must not be allocatable")
	}
	stopped := mkAccount(6, 10, "Stopped", "1.1.1.6")
	if !IsAllocatable(stopped, cfg, &now) {
		t.Error("Stopped must still be allocatable (keepalive starts it)")
	}
}

// --- 分配 ---

func TestAssignDomains_LowestFirstAndCycle(t *testing.T) {
	cfg := DefaultConfig()
	now := utc(2026, 12, 3, 10, 0, 0)
	accs := []AccountView{mkAccount(1, 100, "Running", "1.1.1.1"), mkAccount(2, 10, "Running", "1.1.1.2")}
	doms := []DomainView{mkDomain(1, nil, ""), mkDomain(2, nil, "")}
	got := AssignDomains(doms, accs, cfg, &now, nil)
	if got[1] != 2 || got[2] != 1 {
		t.Errorf("AssignDomains = %v, want {1:2, 2:1}", got)
	}
	// 账户不足时循环：3 个域名、1 个账户。
	got2 := AssignDomains([]DomainView{mkDomain(1, nil, ""), mkDomain(2, nil, ""), mkDomain(3, nil, "")},
		[]AccountView{mkAccount(2, 10, "Running", "1.1.1.2")}, cfg, &now, nil)
	for id := int64(1); id <= 3; id++ {
		if got2[id] != 2 {
			t.Errorf("AssignDomains cycle: domain %d -> %d, want 2", id, got2[id])
		}
	}
}

// --- execute_plan ---

type fakeCloud struct {
	calls   []string
	failOn  map[string]error // "start:acc-1" / "stop:acc-1"
	started []string
	stopped []string
	order   *[]string // 共享的全局执行顺序记录（非 nil 时追加）
}

func (f *fakeCloud) Start(a *AccountView) error {
	f.calls = append(f.calls, "start:"+a.Name)
	if f.order != nil {
		*f.order = append(*f.order, "start:"+a.Name)
	}
	if err, ok := f.failOn["start:"+a.Name]; ok {
		return err
	}
	f.started = append(f.started, a.Name)
	return nil
}
func (f *fakeCloud) Stop(a *AccountView, stopCharging bool) error {
	f.calls = append(f.calls, "stop:"+a.Name)
	if f.order != nil {
		*f.order = append(*f.order, "stop:"+a.Name)
	}
	if err, ok := f.failOn["stop:"+a.Name]; ok {
		return err
	}
	f.stopped = append(f.stopped, a.Name)
	return nil
}

type fakeDNS struct {
	calls  []string
	failOn map[string]error // domain name
	order  *[]string
}

func (f *fakeDNS) SetRecord(d *DomainView, ip string) (bool, error) {
	f.calls = append(f.calls, "dns:"+d.Name+"->"+ip)
	if f.order != nil {
		*f.order = append(*f.order, "dns:"+d.Name+"->"+ip)
	}
	if err, ok := f.failOn[d.Name]; ok {
		return false, err
	}
	return true, nil
}

func (f *fakeDNS) CurrentIP(_ *DomainView) (string, bool, error) {
	return "", false, nil
}

func TestExecutePlan_OrderStartDNSStop_AndSingleFailureDoesNotInterrupt(t *testing.T) {
	accs := []AccountView{mkAccount(1, 10, "Stopped", "1.1.1.1"), mkAccount(2, 100, "Running", "1.1.1.2")}
	doms := []DomainView{mkDomain(1, iptr(2), "1.1.1.2")}
	plan := &Plan{Summary: "test"}
	// 故意把动作顺序打乱：stop 在前，执行仍须是 start → dns → stop。
	plan.Actions = []Action{
		{Kind: ActionStop, DomainID: iptr(1), AccountID: iptr(2), Reason: "idle"},
		{Kind: ActionDNS, DomainID: iptr(1), AccountID: iptr(1), TargetIP: "1.1.1.1", Reason: "traffic_diff"},
		{Kind: ActionStart, DomainID: iptr(1), AccountID: iptr(1), Reason: "keepalive"},
	}
	var order []string
	cloud := &fakeCloud{order: &order}
	dnsOps := &fakeDNS{order: &order}
	res := ExecutePlan(plan, accs, doms, cloud, dnsOps, nil, false)
	if len(res.Failed) != 0 {
		t.Fatalf("unexpected failures: %+v", res.Failed)
	}
	want := []string{"start:acc-1", "dns:d1.example.com->1.1.1.1", "stop:acc-2"}
	if len(order) != len(want) {
		t.Fatalf("execution order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("execution order = %v, want %v", order, want)
		}
	}
	_ = order
	// cloud 自身的调用顺序也应是 start 在前、stop 在后。
	if len(cloud.calls) != 2 || cloud.calls[0] != "start:acc-1" || cloud.calls[1] != "stop:acc-2" {
		t.Errorf("cloud call order = %v, want [start:acc-1 stop:acc-2]", cloud.calls)
	}
}

func TestExecutePlan_StartFailureDoesNotBlockDNS(t *testing.T) {
	accs := []AccountView{mkAccount(1, 10, "Stopped", "1.1.1.1"), mkAccount(2, 100, "Running", "1.1.1.2")}
	doms := []DomainView{mkDomain(1, iptr(2), "1.1.1.2")}
	plan := &Plan{}
	plan.Actions = []Action{
		{Kind: ActionStart, DomainID: iptr(1), AccountID: iptr(1), Reason: "keepalive"},
		{Kind: ActionDNS, DomainID: iptr(1), AccountID: iptr(1), TargetIP: "1.1.1.1", Reason: "traffic_diff"},
	}
	cloud := &fakeCloud{failOn: map[string]error{"start:acc-1": errors.New("instance expired")}}
	dnsOps := &fakeDNS{}
	res := ExecutePlan(plan, accs, doms, cloud, dnsOps, nil, false)
	if len(res.Failed) != 1 || res.Failed[0].Kind != ActionStart {
		t.Fatalf("Failed = %+v, want one start failure", res.Failed)
	}
	if len(dnsOps.calls) != 1 {
		t.Errorf("DNS must still run after start failure, calls=%v", dnsOps.calls)
	}
}

func TestExecutePlan_DNSFailureDoesNotBlockStop(t *testing.T) {
	accs := []AccountView{mkAccount(1, 10, "Running", "1.1.1.1"), mkAccount(2, 100, "Running", "1.1.1.2")}
	doms := []DomainView{mkDomain(1, iptr(2), "1.1.1.2")}
	plan := &Plan{}
	plan.Actions = []Action{
		{Kind: ActionDNS, DomainID: iptr(1), AccountID: iptr(1), TargetIP: "1.1.1.1", Reason: "traffic_diff"},
		{Kind: ActionStop, DomainID: iptr(1), AccountID: iptr(2), Reason: "idle"},
	}
	cloud := &fakeCloud{}
	dnsOps := &fakeDNS{failOn: map[string]error{"d1.example.com": errors.New("cf error RequestID abc")}}
	res := ExecutePlan(plan, accs, doms, cloud, dnsOps, nil, false)
	if len(res.Failed) != 1 || res.Failed[0].Kind != ActionDNS {
		t.Fatalf("Failed = %+v, want one dns failure", res.Failed)
	}
	if !strings.Contains(res.Failed[0].Error, "cf error") || strings.Contains(res.Failed[0].Error, "RequestID") {
		t.Errorf("brief error must strip RequestID tail: %q", res.Failed[0].Error)
	}
	if len(cloud.stopped) != 1 {
		t.Errorf("stop must still run after DNS failure, stopped=%v", cloud.stopped)
	}
}

func TestExecutePlan_DryRunMakesNoCalls(t *testing.T) {
	accs := []AccountView{mkAccount(1, 10, "Stopped", "1.1.1.1")}
	doms := []DomainView{mkDomain(1, nil, "")}
	plan := &Plan{Summary: "dry"}
	plan.Actions = []Action{
		{Kind: ActionStart, AccountID: iptr(1), Reason: "keepalive"},
		{Kind: ActionDNS, DomainID: iptr(1), AccountID: iptr(1), TargetIP: "1.1.1.1", Reason: "traffic_diff"},
	}
	cloud := &fakeCloud{}
	dnsOps := &fakeDNS{}
	notified := 0
	res := ExecutePlan(plan, accs, doms, cloud, dnsOps, func(_, _, _ string) { notified++ }, true)
	if !res.DryRun || len(res.Executed) != 0 || len(res.Failed) != 0 {
		t.Errorf("dry run result = %+v", res)
	}
	if len(cloud.calls) != 0 || len(dnsOps.calls) != 0 || notified != 0 {
		t.Errorf("dry run must make zero calls: cloud=%v dns=%v notified=%d", cloud.calls, dnsOps.calls, notified)
	}
}

// --- 保活排除 / 闲时 / 分组 ---

func TestKeepaliveSkipsManualAndIdleButStartsUnmarked(t *testing.T) {
	cfg := DefaultConfig()
	now := utc(2026, 12, 3, 10, 0, 0)
	// 当前服务者 acc-1（Running），另有 3 台 Stopped 备用实例。
	srv := mkAccount(1, 10, "Running", "1.1.1.1")
	manual := mkAccount(2, 20, "Stopped", "1.1.1.2")
	manual.StopReason = "manual"
	idle := mkAccount(3, 30, "Stopped", "1.1.1.3")
	idle.StopReason = "idle"
	plain := mkAccount(4, 40, "Stopped", "1.1.1.4")
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile([]AccountView{srv, manual, idle, plain}, []DomainView{dom}, cfg, now, PlanOptions{})
	if !hasAction(plan, ActionStart, 4) {
		t.Errorf("unmarked stopped instance must be keepalive-started: actions=%+v", plan.Actions)
	}
	if hasAction(plan, ActionStart, 2) {
		t.Error("manual stopped instance must NOT be keepalive-started")
	}
	if hasAction(plan, ActionStart, 3) {
		t.Error("idle stopped instance must NOT be keepalive-started")
	}
	skipped := map[int64]bool{}
	for _, s := range plan.KeepaliveSkipped {
		skipped[s.AccountID] = true
	}
	if !skipped[2] || !skipped[3] {
		t.Errorf("KeepaliveSkipped = %+v, want 2 and 3", plan.KeepaliveSkipped)
	}
}

// LiveIP 与服务账号不一致时，即使数据库里的 CurrentIP 是对的，也要
// 重同步真实 DNS（premium.kadi.eu.org 错指到 C 的回归用例：数据库和
// 服务账号都写着 A，过去永远不会触发同步）。
func TestPlanReconcile_LiveDNSMismatchResyncs(t *testing.T) {
	cfg := DefaultConfig()
	now := utc(2026, 12, 3, 10, 0, 0)
	srv := mkAccount(1, 10, "Running", "47.238.1.1")

	mismatch := mkDomain(1, iptr(1), "47.238.1.1")
	mismatch.LiveIP = "8.218.186.15"
	mismatch.LiveIPChecked = true
	plan := PlanReconcile([]AccountView{srv}, []DomainView{mismatch}, cfg, now, PlanOptions{})
	found := false
	for _, a := range plan.Actions {
		if a.Kind == ActionDNS && a.DomainID != nil && *a.DomainID == 1 &&
			a.AccountID != nil && *a.AccountID == 1 && a.Reason == "dns_mismatch" && a.TargetIP == "47.238.1.1" {
			found = true
		}
	}
	if !found {
		t.Errorf("live DNS mismatch must plan a dns_mismatch resync to the serving IP, got %+v", plan.Actions)
	}

	// 实读值一致：不动作。
	match := mkDomain(1, iptr(1), "47.238.1.1")
	match.LiveIP = "47.238.1.1"
	match.LiveIPChecked = true
	plan = PlanReconcile([]AccountView{srv}, []DomainView{match}, cfg, now, PlanOptions{})
	if hasDNSAction(plan, 1, 1) {
		t.Errorf("matching live DNS must not plan a sync, got %+v", plan.Actions)
	}

	// 本轮没读到权威答案：行为与以前一致，不动作。
	unchecked := mkDomain(1, iptr(1), "47.238.1.1")
	unchecked.LiveIP = "8.218.186.15"
	unchecked.LiveIPChecked = false
	plan = PlanReconcile([]AccountView{srv}, []DomainView{unchecked}, cfg, now, PlanOptions{})
	if hasDNSAction(plan, 1, 1) {
		t.Errorf("unchecked live DNS must not plan a sync, got %+v", plan.Actions)
	}

	// 记录不存在（LiveIP 为空但已核对）：同样要重同步。
	missing := mkDomain(1, iptr(1), "47.238.1.1")
	missing.LiveIP = ""
	missing.LiveIPChecked = true
	plan = PlanReconcile([]AccountView{srv}, []DomainView{missing}, cfg, now, PlanOptions{})
	if !hasDNSAction(plan, 1, 1) {
		t.Errorf("missing live record must plan a resync, got %+v", plan.Actions)
	}
}

func TestIdleStopStandby_StopsNonServingMember(t *testing.T) {
	cfg := DefaultConfig()
	cfg.IdleAction = "stop"
	now := utc(2026, 12, 3, 10, 0, 0)
	srv := mkAccount(1, 10, "Running", "1.1.1.1")
	standby := mkAccount(2, 20, "Running", "1.1.1.2")
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile([]AccountView{srv, standby}, []DomainView{dom}, cfg, now, PlanOptions{})
	if !hasAction(plan, ActionStop, 2) {
		t.Errorf("idle standby must be stopped: actions=%+v", plan.Actions)
	}
	if hasAction(plan, ActionStop, 1) {
		t.Error("serving instance must not be idle-stopped")
	}
}

func TestPausedGroupPointsDomainToZero(t *testing.T) {
	cfg := DefaultConfig()
	now := utc(2026, 12, 3, 10, 0, 0)
	acc := mkAccount(1, 10, "Running", "1.1.1.1")
	acc.GroupIDs = []int64{2}
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	dom.GroupID = iptr(2)
	groups := []GroupView{{ID: 2, Name: "G2", SwitchMode: "load_balance", Paused: true}}
	plan := PlanReconcile([]AccountView{acc}, []DomainView{dom}, cfg, now, PlanOptions{Groups: groups})
	if len(plan.PausedDomainIDs) != 1 || plan.PausedDomainIDs[0] != 1 {
		t.Errorf("PausedDomainIDs = %v, want [1]", plan.PausedDomainIDs)
	}
	found := false
	for _, a := range plan.Actions {
		if a.Kind == ActionDNS && a.TargetIP == "0.0.0.0" {
			found = true
		}
	}
	if !found {
		t.Errorf("paused group must point domain to 0.0.0.0: actions=%+v", plan.Actions)
	}
	if plan.Assignments[1] != 0 {
		t.Errorf("paused group must not assign: assignments=%v", plan.Assignments)
	}
}

func TestEffectiveIntervals(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DynamicIntervalMinutes = 10 // 小于 30 → 按 30 算
	if got := EffectiveDynamicIntervalMinutes(cfg); got != 30 {
		t.Errorf("dynamic interval = %d, want 30", got)
	}
	cfg.CustomIntervalMinutes = 45 // 自定义优先于 interval_hours
	if got := EffectiveIntervalMinutes(cfg); got != 45 {
		t.Errorf("custom interval = %d, want 45", got)
	}
	cfg.CustomIntervalMinutes = 0
	cfg.IntervalHours = 2
	if got := EffectiveIntervalMinutes(cfg); got != 120 {
		t.Errorf("interval_hours=2 → %d, want 120", got)
	}
	cfg.IntervalHours = 0
	if got := EffectiveIntervalMinutes(cfg); got != 360 {
		t.Errorf("fallback interval = %d, want 360", got)
	}
}

func TestConfigFromSettings(t *testing.T) {
	cfg := ConfigFromSettings(map[string]string{
		"switch_mode": "bogus", "quota_gb": "abc", "exclusion_action": "evict_ddns",
		"dynamic_interval_minutes": "5", "api_refresh_minutes": "7",
	})
	if cfg.SwitchMode != "both" || cfg.QuotaGB != 200 || cfg.ExclusionAction != "none" {
		t.Errorf("bad settings must fall back to defaults: %+v", cfg)
	}
	if cfg.DynamicIntervalMinutes != 30 || cfg.CheckIntervalMinutes != 7 {
		t.Errorf("dynamic/check intervals = %d/%d, want 30/7", cfg.DynamicIntervalMinutes, cfg.CheckIntervalMinutes)
	}
}

// 回归（2026-12-13 Premium C→B 静默切换）：动态模式未到切换时间时，
// 即使候选 B 用量更低，Assignments 也必须保持当前 C——调度器按
// Assignments 落库 current，写成 B 会在下一轮绕过切换时间静默同步
// DNS 且通知误报「维持不变」。只在固定时间/阈值前 30s 对比、到点
// 判断切换；非对比窗口不改目标。
func TestDynamicNotDueKeepsCurrentAssignment(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SwitchMode = "dynamic"
	cfg.DynamicIntervalMinutes = 120
	anchor := utc(2026, 12, 13, 18, 39, 0)
	now := utc(2026, 12, 13, 19, 44, 0)              // 未到 20:39 切换时间
	cur := mkAccount(1, 10.34, "Running", "1.1.1.1") // C 用量反超
	cand := mkAccount(2, 9.80, "Running", "1.1.1.2") // B 更低
	dom := mkDomain(1, iptr(1), "1.1.1.1")
	plan := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, now,
		PlanOptions{LastTimeSwitchAt: &anchor})
	if plan.Assignments[1] != 1 {
		t.Errorf("not due: assignment must stay current C=1, got %v", plan.Assignments)
	}
	if hasDNSAction(plan, 1, 2) {
		t.Errorf("not due: must not switch DNS, actions=%+v", plan.Actions)
	}
	// 到切换时间：对比后切到 B，Assignments=B 且有 DNS 动作+通知。
	due := utc(2026, 12, 13, 20, 39, 0)
	plan2 := PlanReconcile([]AccountView{cur, cand}, []DomainView{dom}, cfg, due,
		PlanOptions{LastTimeSwitchAt: &anchor})
	if plan2.Assignments[1] != 2 || !hasDNSAction(plan2, 1, 2) {
		t.Errorf("due: must switch to B=2, assignments=%v actions=%+v", plan2.Assignments, plan2.Actions)
	}
	// 到切换时间但当前仍最优：不切换通知，Assignments 保持当前。
	curBest := mkAccount(1, 9.0, "Running", "1.1.1.1")
	plan3 := PlanReconcile([]AccountView{curBest, cand}, []DomainView{dom}, cfg, due,
		PlanOptions{LastTimeSwitchAt: &anchor})
	if plan3.Assignments[1] != 1 || hasDNSAction(plan3, 1, 2) {
		t.Errorf("due+current best: must keep C=1, assignments=%v actions=%+v", plan3.Assignments, plan3.Actions)
	}
	found := false
	for _, n := range plan3.Notifications {
		if strings.Contains(n.Body, "对比后仍为最优，维持不变") {
			found = true
		}
	}
	if !found {
		t.Errorf("due+current best: expected no-switch notification, got %+v", plan3.Notifications)
	}
}

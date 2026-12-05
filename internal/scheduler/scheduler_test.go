package scheduler

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/notify"
)

var (
	testDBOnce sync.Once
	testCfg    *config.Config
)

func setupTestDB(t *testing.T) {
	t.Helper()
	testDBOnce.Do(func() {
		dir, err := os.MkdirTemp("", "cdt-scheduler-test-")
		if err != nil {
			panic(err)
		}
		testCfg = &config.Config{DBPath: dir + "/cdt.db", TZ: "Asia/Shanghai"}
		if _, err := db.Connect(testCfg.DBPath); err != nil {
			panic(err)
		}
		if err := db.InitDB(testCfg); err != nil {
			panic(err)
		}
	})
}

func testSettings() map[string]string {
	s, err := db.GetSettings()
	if err != nil {
		return map[string]string{}
	}
	s["api_refresh_minutes"] = "5"
	s["check_interval_minutes"] = "5"
	s["scheduler_paused"] = "0"
	s["telegram_enabled"] = "0"
	s["email_enabled"] = "0"
	return s
}

func f64(v float64) *float64 { return &v }

func addAccount(t *testing.T, name, status string, used *float64, quota float64) int64 {
	t.Helper()
	a, err := db.CreateAccount(map[string]interface{}{
		"name": name, "instance_status": status, "instance_id": "i-" + name,
		"traffic_used_gb": used, "quota_gb": quota, "group_id": 1,
		"public_ip":     "47.243.1.1",
		"access_key_id": "test-key", "access_key_secret_enc": "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// ---- fakes ----

type fakeCloud struct {
	refresh func(a db.Account) (Snapshot, error)
	starts  []int64
	stops   []int64
}

func (f *fakeCloud) Refresh(_ context.Context, a db.Account, _ map[string]string) (Snapshot, error) {
	if f.refresh != nil {
		return f.refresh(a)
	}
	return Snapshot{Status: "Running", PublicIP: "47.243.1.1", TrafficGB: 10}, nil
}
func (f *fakeCloud) Start(a *engine.AccountView) error {
	f.starts = append(f.starts, a.ID)
	return nil
}
func (f *fakeCloud) Stop(a *engine.AccountView, _ bool) error {
	f.stops = append(f.stops, a.ID)
	return nil
}

type fakeDNS struct {
	fail   map[int64]bool
	sets   []int64
	liveIP map[int64]string // domain ID -> live record IP; absent = lookup unchecked
}

func (f *fakeDNS) SetRecord(d *engine.DomainView, _ string) (bool, error) {
	f.sets = append(f.sets, d.ID)
	if f.fail != nil && f.fail[d.ID] {
		return false, fmt.Errorf("cloudflare boom")
	}
	return true, nil
}

func (f *fakeDNS) CurrentIP(d *engine.DomainView) (string, bool, error) {
	if f.liveIP == nil {
		return "", false, nil
	}
	ip, ok := f.liveIP[d.ID]
	if !ok {
		return "", false, nil
	}
	return ip, true, nil
}

type fakeEngine struct {
	plan *engine.Plan
}

func (f fakeEngine) PlanReconcile(_ []engine.AccountView, _ []engine.DomainView, _ engine.Config, _ time.Time, _ engine.PlanOptions) *engine.Plan {
	return f.plan
}
func (f fakeEngine) ExecutePlan(plan *engine.Plan, accounts []engine.AccountView, domains []engine.DomainView, cloud engine.CloudOps, dns engine.DNSOps, notify engine.NotifyFunc, dryRun bool) engine.ExecuteResult {
	return engine.ExecutePlan(plan, accounts, domains, cloud, dns, notify, dryRun)
}

// ---- tests ----

func TestParseHHMM(t *testing.T) {
	cases := []struct {
		in   string
		h, m int
	}{
		{"08:00", 8, 0}, {"00:00", 0, 0}, {"23:59", 23, 59},
		{"8:00", 8, 0}, // Python int("8") is valid
		{"24:00", 0, 0}, {"08:60", 0, 0}, {"abc", 0, 0},
		{"", 0, 0}, {"03:00:00", 0, 0}, {"-1:00", 0, 0},
		{" 09:05 ", 9, 5},
	}
	for _, c := range cases {
		if h, m := parseHHMM(c.in); h != c.h || m != c.m {
			t.Errorf("parseHHMM(%q) = (%d,%d), want (%d,%d)", c.in, h, m, c.h, c.m)
		}
	}
}

func TestRefreshMinutes(t *testing.T) {
	cases := []struct {
		settings map[string]string
		want     int
	}{
		{map[string]string{"api_refresh_minutes": "5"}, 5},
		{map[string]string{"api_refresh_minutes": "0"}, 0},
		{map[string]string{"check_interval_minutes": "30"}, 30},
		{map[string]string{"api_refresh_minutes": "bad", "check_interval_minutes": "15"}, 15},
		{map[string]string{"api_refresh_minutes": "9999"}, 60},
		{map[string]string{}, 60},
	}
	for i, c := range cases {
		if got := refreshMinutes(c.settings); got != c.want {
			t.Errorf("case %d: refreshMinutes = %d, want %d", i, got, c.want)
		}
	}
}

func TestRecoveryLine(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	// Account A: 90% of 200G, threshold 95 → recovery line 93 → recovered.
	// Account B: 94% → between line and threshold, evicted 1h ago → not recovered.
	// Account C: 94%, evicted 25h ago, fresh sample → 24h fallback recovers.
	// Account D: 96% → still over threshold → not recovered.
	// Account E: traffic unknown → not recovered.
	idA := addAccount(t, "rec-a", "Running", f64(180), 200)
	idB := addAccount(t, "rec-b", "Running", f64(188), 200)
	idC := addAccount(t, "rec-c", "Running", f64(188), 200)
	idD := addAccount(t, "rec-d", "Running", f64(192), 200)
	idE := addAccount(t, "rec-e", "Running", nil, 200)
	defer func() {
		for _, id := range []int64{idA, idB, idC, idD, idE} {
			_ = db.DeleteAccount(id)
			_ = db.DeleteFlag(fmt.Sprintf("evicted:%d", id))
		}
	}()
	_ = db.SetFlag(fmt.Sprintf("evicted:%d", idA), now.Add(-2*time.Hour).Format(time.RFC3339))
	_ = db.SetFlag(fmt.Sprintf("evicted:%d", idB), now.Add(-1*time.Hour).Format(time.RFC3339))
	_ = db.SetFlag(fmt.Sprintf("evicted:%d", idC), now.Add(-25*time.Hour).Format(time.RFC3339))
	_ = db.SetFlag(fmt.Sprintf("evicted:%d", idD), now.Add(-25*time.Hour).Format(time.RFC3339))
	_ = db.SetFlag(fmt.Sprintf("evicted:%d", idE), now.Add(-25*time.Hour).Format(time.RFC3339))
	// Fresh sample for C (10 min ago); D's sample is stale (2h ago).
	_ = db.AddTrafficSample(idC, 188, "2026-12", now.Add(-10*time.Minute).Unix())
	_ = db.AddTrafficSample(idD, 192, "2026-12", now.Add(-2*time.Hour).Unix())
	accounts, _ := db.ListAccounts()
	got := evaluateThresholdRecovery(settings, accounts, now)
	found := map[int64]bool{}
	fallback := map[int64]bool{}
	for _, r := range got {
		found[r.account.ID] = true
		fallback[r.account.ID] = r.fallback
		if r.line != 93.0 || r.threshold != 95.0 {
			t.Errorf("account %d: line=%.1f threshold=%.1f, want 93/95", r.account.ID, r.line, r.threshold)
		}
	}
	if !found[idA] {
		t.Errorf("A (90%% < line 93%%) should recover")
	}
	if found[idB] {
		t.Errorf("B (94%%, evicted 1h ago) should NOT recover")
	}
	if !found[idC] || !fallback[idC] {
		t.Errorf("C (94%%, evicted 25h, fresh sample) should fallback-recover, got found=%v fallback=%v", found[idC], fallback[idC])
	}
	if found[idD] {
		t.Errorf("D (96%% ≥ threshold) should NOT recover")
	}
	if found[idE] {
		t.Errorf("E (traffic unknown) should NOT recover")
	}
}

func TestDailyScheduleWindow(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	now := time.Date(2026, 12, 3, 8, 10, 0, 0, time.FixedZone("CST", 8*3600))
	// A: stopped, on 08:00, window 30min → started, flag set.
	idA := addAccount(t, "sched-a", "Stopped", f64(10), 200)
	// B: stopped, on 08:00 but evicted (190/200 = 95% ≥ 95) → skipped, NO flag.
	idB := addAccount(t, "sched-b", "Stopped", f64(190), 200)
	// C: running, on 07:00 (window already passed) → untouched.
	idC := addAccount(t, "sched-c", "Running", f64(10), 200)
	defer func() {
		for _, id := range []int64{idA, idB, idC} {
			_ = db.DeleteAccount(id)
			_ = db.DeleteFlag(fmt.Sprintf("daily_on_done:%d:2026-12-03", id))
		}
	}()
	for _, id := range []int64{idA, idB, idC} {
		_, _ = db.UpdateAccount(id, map[string]interface{}{
			"daily_schedule_enabled": 1, "daily_on_time": "08:00", "daily_off_time": "20:00",
		})
	}
	// B's on-time is also 08:00; make C's on-time 07:00.
	_, _ = db.UpdateAccount(idC, map[string]interface{}{"daily_on_time": "07:00"})
	cloud := &fakeCloud{}
	s := &Scheduler{Settings: settings, Cloud: cloud, Clock: func() time.Time { return now }}
	done := s.applyDailySchedule(settings, now)
	if len(cloud.starts) != 1 || cloud.starts[0] != idA {
		t.Errorf("starts = %v, want [%d]", cloud.starts, idA)
	}
	if db.GetFlag(fmt.Sprintf("daily_on_done:%d:2026-12-03", idA)) == "" {
		t.Errorf("A should have its on-flag set")
	}
	if db.GetFlag(fmt.Sprintf("daily_on_done:%d:2026-12-03", idB)) != "" {
		t.Errorf("B (evicted) must NOT consume its on-flag")
	}
	skipped := false
	for _, d := range done {
		if strings.Contains(d, "定时开机已跳过") {
			skipped = true
		}
	}
	if !skipped {
		t.Errorf("expected a 定时开机已跳过 note for B, got %v", done)
	}
}

func TestH2PersistFilter(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	settings["fallback_address"] = "1.2.3.4"
	idA := addAccount(t, "h2-a", "Running", f64(10), 200)
	idB := addAccount(t, "h2-b", "Running", f64(20), 200)
	defer func() {
		_ = db.DeleteAccount(idA)
		_ = db.DeleteAccount(idB)
	}()
	dom, err := db.CreateDomain(map[string]interface{}{
		"name": "example.test", "zone": "test", "group_id": 1,
		"current_account_id": idA, "current_ip": "47.243.1.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.DeleteDomain(dom.ID) }()
	plan := &engine.Plan{
		Assignments: map[int64]int64{dom.ID: idB},
		Actions: []engine.Action{
			{Kind: engine.ActionDNS, DomainID: &dom.ID, AccountID: &idB, TargetIP: "47.243.2.2", Reason: "manual"},
		},
		Summary: "test",
	}
	s := &Scheduler{
		Settings: settings,
		Engine:   fakeEngine{plan: plan},
		Cloud:    &fakeCloud{},
		DNS:      &fakeDNS{fail: map[int64]bool{dom.ID: true}},
		Notifier: &notify.Notifier{Settings: settings},
		Clock:    func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) },
	}
	res, err := s.RunOnce(false, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 1 || res.Failed[0].Kind != "dns" {
		t.Fatalf("expected 1 failed dns action, got %+v", res.Failed)
	}
	after, _ := db.GetDomain(dom.ID)
	if after.CurrentAccountID == nil || *after.CurrentAccountID != idA {
		t.Errorf("H2: failed domain must keep old current_account_id=%d, got %+v", idA, after.CurrentAccountID)
	}
	if after.CurrentIP != "47.243.1.1" {
		t.Errorf("H2: failed domain must keep old current_ip, got %q", after.CurrentIP)
	}
}

// 实读 DNS 与服务账号不一致时，一轮调度就要重同步并把核对结果记为
// mismatch（premium.kadi.eu.org 错指到 C 的回归用例）。
func TestRunOnce_LiveDNSMismatchResyncs(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	idA := addAccount(t, "livedns-a", "Running", f64(10), 200)
	defer func() { _ = db.DeleteAccount(idA) }()
	dom, err := db.CreateDomain(map[string]interface{}{
		"name": "livedns.test", "zone": "test", "group_id": 1,
		"current_account_id": idA, "current_ip": "47.243.1.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.DeleteDomain(dom.ID) }()
	s := &Scheduler{
		Settings: settings, Engine: DefaultEngine{}, Cloud: &fakeCloud{},
		DNS:      &fakeDNS{liveIP: map[int64]string{dom.ID: "8.218.186.15"}},
		Notifier: &notify.Notifier{Settings: settings},
		Clock:    func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) },
	}
	res, err := s.RunOnce(false, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range res.Actions {
		if a.Kind == engine.ActionDNS && a.DomainID != nil && *a.DomainID == dom.ID &&
			a.AccountID != nil && *a.AccountID == idA &&
			a.Reason == "dns_mismatch" && a.TargetIP == "47.243.1.1" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a dns_mismatch resync to 47.243.1.1, got %+v", res.Actions)
	}
	if got := db.GetFlag(fmt.Sprintf("dns_check:%d", dom.ID)); got != "mismatch" {
		t.Errorf("dns_check flag = %q, want mismatch", got)
	}
}

func TestRunOnceDryRunDoesNotExecute(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	idA := addAccount(t, "dry-a", "Running", f64(10), 200)
	defer func() { _ = db.DeleteAccount(idA) }()
	plan := &engine.Plan{
		Assignments: map[int64]int64{},
		Actions: []engine.Action{
			{Kind: engine.ActionStart, AccountID: &idA, Reason: "keepalive"},
		},
		Summary: "dry",
	}
	cloud := &fakeCloud{}
	s := &Scheduler{
		Settings: settings, Engine: fakeEngine{plan: plan}, Cloud: cloud,
		DNS: &fakeDNS{}, Notifier: &notify.Notifier{Settings: settings},
		Clock: func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) },
	}
	res, err := s.RunOnce(true, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || len(res.Actions) != 1 {
		t.Errorf("dry run should return the plan actions, got %+v", res)
	}
	if len(cloud.starts) != 0 {
		t.Errorf("dry run must not start instances, got %v", cloud.starts)
	}
}

func TestThresholdAlarmOnce(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	id := addAccount(t, "alarm-a", "Running", f64(170), 200) // 85%
	defer func() {
		_ = db.DeleteAccount(id)
		_ = db.DeleteFlag(fmt.Sprintf("threshold_alarm:%d", id))
	}()
	n := &notify.Notifier{Settings: settings}
	accounts, _ := db.ListAccounts()
	checkThresholdAlarms(settings, accounts, n)
	events, _ := db.ListEvents(10)
	found := false
	for _, e := range events {
		if e.Kind == "threshold_alarm" && e.AccountID != nil && *e.AccountID == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a threshold_alarm event for 85%% usage")
	}
	// Second call: flag set → no duplicate event.
	before := len(events)
	accounts, _ = db.ListAccounts()
	checkThresholdAlarms(settings, accounts, n)
	events, _ = db.ListEvents(50)
	count := 0
	for _, e := range events {
		if e.Kind == "threshold_alarm" && e.AccountID != nil && *e.AccountID == id {
			count++
		}
	}
	if count != 1 {
		t.Errorf("threshold alarm should fire once until recovery, got %d events (before=%d)", count, before)
	}
	// Recover below 80% → flag cleared.
	_, _ = db.UpdateAccount(id, map[string]interface{}{"traffic_used_gb": 100.0})
	accounts, _ = db.ListAccounts()
	checkThresholdAlarms(settings, accounts, n)
	if db.GetFlag(fmt.Sprintf("threshold_alarm:%d", id)) != "" {
		t.Errorf("flag should clear after recovering below 80%%")
	}
}

func TestProviderStopDetection(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	id := addAccount(t, "prov-a", "Running", f64(10), 200)
	defer func() { _ = db.DeleteAccount(id) }()
	cloud := &fakeCloud{
		refresh: func(a db.Account) (Snapshot, error) {
			return Snapshot{Status: "Stopped", PublicIP: "", TrafficGB: 10}, nil
		},
	}
	s := &Scheduler{Settings: settings, Cloud: cloud}
	_, err := s.refreshCloudStatus(settings)
	if err != nil {
		t.Fatal(err)
	}
	events, _ := db.ListEvents(10)
	found := false
	for _, e := range events {
		if e.Kind == "provider_stop" && e.AccountID != nil && *e.AccountID == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("Running→Stopped with no known reason should log provider_stop")
	}
}

func TestRefreshFailureMarksTrafficUnknown(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	id := addAccount(t, "fail-a", "Running", f64(10), 200)
	defer func() { _ = db.DeleteAccount(id) }()
	// Make the account due: last_seen_at is 0 (never refreshed).
	cloud := &fakeCloud{
		refresh: func(a db.Account) (Snapshot, error) {
			return Snapshot{}, fmt.Errorf("api down")
		},
	}
	s := &Scheduler{Settings: settings, Cloud: cloud}
	_, err := s.refreshCloudStatus(settings)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := db.GetAccount(id)
	if a.TrafficUsedGB != nil {
		t.Errorf("failed refresh must set traffic_used_gb=nil, got %v", *a.TrafficUsedGB)
	}
	events, _ := db.ListEvents(10)
	found := false
	for _, e := range events {
		if e.Kind == "error" && e.AccountID != nil && *e.AccountID == id {
			found = true
		}
	}
	if !found {
		t.Errorf("failed refresh should log an error event")
	}
}

func TestRefreshWritesBilling(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	settings["billing_enabled"] = "1"
	id := addAccount(t, "bill-a", "Running", f64(10), 200)
	defer func() { _ = db.DeleteAccount(id) }()
	a, _ := db.GetAccount(id)
	// Give the account credentials so refreshOne does not bail early.
	if _, err := db.UpdateAccount(id, map[string]interface{}{
		"access_key_id": "LTAItest", "access_key_secret_enc": "aesgcm$dummy",
	}); err != nil {
		t.Fatal(err)
	}
	a, _ = db.GetAccount(id)
	bal := 5.5
	cloud := &fakeCloud{
		refresh: func(db.Account) (Snapshot, error) {
			return Snapshot{Status: "Running", PublicIP: "47.243.1.1", TrafficGB: 10,
				Billing: &Billing{Cost: 0.12, Currency: "USD", Balance: &bal, BalanceCurrency: "USD"}}, nil
		},
	}
	s := &Scheduler{Settings: settings, Cloud: cloud}
	s.refreshOne(*a, settings)
	after, _ := db.GetAccount(id)
	if after.BillingMonthCost == nil || *after.BillingMonthCost != 0.12 {
		t.Errorf("billing_month_cost = %v, want 0.12", after.BillingMonthCost)
	}
	if after.BillingCurrency != "USD" {
		t.Errorf("billing_currency = %q, want USD", after.BillingCurrency)
	}
	if after.BillingBalance == nil || *after.BillingBalance != 5.5 {
		t.Errorf("billing_balance = %v, want 5.5", after.BillingBalance)
	}
	if after.BillingUpdatedAt == 0 {
		t.Errorf("billing_updated_at not set")
	}

	// billing_enabled=0: a refresh must not touch the billing fields.
	settings["billing_enabled"] = "0"
	cloud.refresh = func(db.Account) (Snapshot, error) {
		return Snapshot{Status: "Running", PublicIP: "47.243.1.1", TrafficGB: 11,
			Billing: &Billing{Cost: 9.99, Currency: "USD"}}, nil
	}
	a, _ = db.GetAccount(id)
	s.refreshOne(*a, settings)
	after, _ = db.GetAccount(id)
	if after.BillingMonthCost == nil || *after.BillingMonthCost != 0.12 {
		t.Errorf("billing disabled: billing_month_cost = %v, want unchanged 0.12", after.BillingMonthCost)
	}
	if after.TrafficUsedGB == nil || *after.TrafficUsedGB != 11 {
		t.Errorf("billing disabled: traffic should still update, got %v", after.TrafficUsedGB)
	}
}

func TestSecondsUntilNextRound(t *testing.T) {
	s := &Scheduler{}
	if got := s.SecondsUntilNextRound(); got != 60 {
		t.Errorf("never ran: got %d, want 60", got)
	}
}

func TestStopReasonTransitions(t *testing.T) {
	setupTestDB(t)
	settings := testSettings()
	idA := addAccount(t, "mark-a", "Running", f64(10), 200)
	idB := addAccount(t, "mark-b", "Running", f64(190), 200)
	defer func() {
		_ = db.DeleteAccount(idA)
		_ = db.DeleteAccount(idB)
	}()
	plan := &engine.Plan{
		Assignments: map[int64]int64{},
		Actions: []engine.Action{
			{Kind: engine.ActionStart, AccountID: &idA, Reason: "keepalive"},
			{Kind: engine.ActionStop, AccountID: &idB, Reason: "exclusion"},
		},
		Summary: "marks",
	}
	// A starts with a stale manual marker → cleared; B is excluded → threshold.
	_ = db.SetStopReason(idA, "manual", time.Now().Unix())
	s := &Scheduler{
		Settings: settings, Engine: fakeEngine{plan: plan},
		Cloud: &fakeCloud{}, DNS: &fakeDNS{},
		Notifier: &notify.Notifier{Settings: settings},
		Clock:    func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) },
	}
	if _, err := s.RunOnce(false, false, true, false); err != nil {
		t.Fatal(err)
	}
	a, _ := db.GetAccount(idA)
	if a.StopReason != "" {
		t.Errorf("started instance should have its stop marker cleared, got %q", a.StopReason)
	}
	b, _ := db.GetAccount(idB)
	if b.StopReason != "threshold" {
		t.Errorf("excluded instance should be marked threshold, got %q", b.StopReason)
	}
}

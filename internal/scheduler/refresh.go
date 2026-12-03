package scheduler

import (
	"context"
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/notify"
)

func parseIP(value string) bool {
	return net.ParseIP(strings.TrimSpace(value)) != nil
}

// isRefreshDue mirrors Python _is_refresh_due: last_seen_at is at
// least the effective interval old.
func isRefreshDue(a db.Account, settings map[string]string, nowTS int64) bool {
	last := a.LastSeenAt
	return nowTS-last >= int64(refreshMinutes(settings))*60
}

// refreshCloudStatus mirrors Python refresh_cloud_status: refresh due
// accounts (parallel, at most 5 workers), then detect provider stops
// by comparing the before/after snapshots.
func (s *Scheduler) refreshCloudStatus(settings map[string]string) ([]db.Account, error) {
	accounts, err := db.ListAccounts()
	if err != nil {
		return nil, err
	}
	nowTS := s.now().Unix()
	var due []db.Account
	for _, a := range accounts {
		if isRefreshDue(a, settings, nowTS) {
			due = append(due, a)
		}
	}
	if len(due) > 1 {
		var wg sync.WaitGroup
		sem := make(chan struct{}, RefreshMaxWorkers)
		for _, a := range due {
			wg.Add(1)
			go func(a db.Account) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				s.refreshOneSafe(a, settings)
			}(a)
		}
		wg.Wait()
	} else {
		for _, a := range due {
			s.refreshOneSafe(a, settings)
		}
	}
	updated, err := db.ListAccounts()
	if err != nil {
		return nil, err
	}
	oldByID := map[int64]db.Account{}
	for _, a := range accounts {
		oldByID[a.ID] = a
	}
	for _, nw := range updated {
		if old, ok := oldByID[nw.ID]; ok {
			s.detectProviderStop(old, nw.InstanceStatus, settings)
		}
	}
	return updated, nil
}

func (s *Scheduler) refreshOneSafe(a db.Account, settings map[string]string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("scheduler: 刷新 %s 失败（已跳过）: %v", a.Name, r)
		}
	}()
	s.refreshOne(a, settings)
}

// detectProviderStop mirrors Python _detect_provider_stop: Running →
// Stopped with no panel-known stop reason means the provider stopped
// it; log an event + notify (the pull-up itself is plan_reconcile's
// keepalive loop in the same round).
func (s *Scheduler) detectProviderStop(a db.Account, newStatus string, settings map[string]string) {
	if strings.TrimSpace(a.InstanceStatus) != "Running" || strings.TrimSpace(newStatus) != "Stopped" {
		return
	}
	if isKnownStopReason(strings.ToLower(strings.TrimSpace(a.StopReason))) {
		return
	}
	title := "商家停机"
	body := fmt.Sprintf("%s 被商家停机（非正常停机），已自动拉起", a.Name)
	_, _ = db.AddEvent("provider_stop", title, body, int64Ptr(a.ID), nil, time.Now().Unix())
	log.Printf("scheduler: 商家停机：%s 被商家停机（非正常停机），已自动拉起", a.Name)
	s.notifier(settings).Send("provider_stop", title, body, false)
}

// refreshOne mirrors Python _refresh_one: DescribeInstances + CDT
// traffic + NIC rates + billing, then write back. Any failure marks
// traffic unknown (conservative: the engine will not switch on it)
// and logs an error event.
func (s *Scheduler) refreshOne(a db.Account, settings map[string]string) {
	if s.SecretNeedsReentry != nil && s.SecretNeedsReentry(a.AccessKeySecretEnc) {
		// H3: an encrypted AK that no longer decrypts (master key
		// rotated) is not "unconfigured" — say so explicitly.
		log.Printf("scheduler: 账户 %s 的 AK Secret 无法解密（主密钥已更换），请重新录入 AccessKey Secret；本轮跳过该账户刷新", a.Name)
		return
	}
	if a.AccessKeyID == "" || a.AccessKeySecretEnc == "" || a.InstanceID == "" {
		return
	}
	if s.Cloud == nil {
		return
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	snap, err := s.Cloud.Refresh(ctx, a, settings)
	nowTS := s.now().Unix()
	month := monthKey(s.nowInTZ(settings))
	if err != nil {
		_, _ = db.UpdateAccount(a.ID, map[string]interface{}{
			"traffic_used_gb": nil, "last_seen_at": nowTS})
		_, _ = db.AddEvent("error", "查询异常",
			fmt.Sprintf("%s：%s（已保守维持，不做切换）", a.Name, briefError(err)),
			int64Ptr(a.ID), nil, nowTS)
		log.Printf("scheduler: 刷新 %s 失败: %s", a.Name, briefError(err))
		return
	}
	nicGB, _ := accumulateNIC(a, snap.OutBPS, snap.InBPS, nowTS, month)
	var effective float64
	var effectivePtr *float64
	if trafficSource(settings) == "nic" {
		effectivePtr = nicGB
	} else {
		effective = snap.TrafficGB
		effectivePtr = &effective
	}
	updates := map[string]interface{}{
		"instance_status": snap.Status, "public_ip": snap.PublicIP,
		"traffic_used_gb": effectivePtr, "last_seen_at": nowTS,
	}
	if snap.InstanceType != "" {
		updates["instance_type"] = snap.InstanceType
	}
	if snap.ZoneID != "" {
		updates["zone_id"] = snap.ZoneID
	}
	if settings["billing_enabled"] == "1" && snap.Billing != nil {
		updates["billing_month_cost"] = snap.Billing.Cost
		updates["billing_currency"] = snap.Billing.Currency
		if snap.Billing.Balance != nil {
			updates["billing_balance"] = snap.Billing.Balance
			balCur := snap.Billing.BalanceCurrency
			if balCur == "" {
				balCur = snap.Billing.Currency
			}
			updates["billing_balance_currency"] = balCur
		}
		updates["billing_updated_at"] = nowTS
	}
	_, _ = db.UpdateAccount(a.ID, updates)
	if snap.Status == "Running" && a.StopReason != "" {
		_ = db.ClearStopReason(a.ID)
	} else if a.StopReason == "manual" || a.StopReason == "threshold" {
		if reason := stopExclusionLifted(a, effectivePtr, settings); reason != "" {
			_ = db.ClearStopReason(a.ID)
			msg := fmt.Sprintf("%s %s，重新加入保活拉起", a.Name, reason)
			_, _ = db.AddEvent("keepalive_rejoin", "流量更新，重新加入保活", msg, int64Ptr(a.ID), nil, nowTS)
			log.Printf("scheduler: 保活重新加入 %s：%s", a.Name, reason)
		}
	}
	if effectivePtr != nil {
		_ = db.AddTrafficSample(a.ID, *effectivePtr, month, nowTS)
	}
}

// accumulateNIC mirrors Python _accumulate_nic: monthly NIC totals,
// out/in rates × elapsed seconds / 8 → GB. Cross-month resets to 0;
// a direction that cannot be read leaves its total untouched;
// elapsed is capped at 1 hour.
func accumulateNIC(a db.Account, outBPS, inBPS *float64, nowTS int64, month string) (*float64, *float64) {
	prevOut := a.NicUsedGB
	prevIn := a.NicInUsedGB
	prevMonth := a.NicUsedMonth
	prevAt := a.NicSampledAt
	if outBPS == nil && inBPS == nil {
		if prevMonth != "" && prevMonth != month {
			_, _ = db.UpdateAccount(a.ID, map[string]interface{}{
				"nic_used_gb": 0.0, "nic_in_used_gb": 0.0, "nic_used_month": month})
			zero := 0.0
			return &zero, &zero
		}
		return prevOut, prevIn
	}
	baseOut := 0.0
	if prevMonth == month && prevOut != nil {
		baseOut = *prevOut
	}
	baseIn := 0.0
	if prevMonth == month && prevIn != nil {
		baseIn = *prevIn
	}
	elapsed := int64(60)
	if prevAt != 0 {
		elapsed = nowTS - prevAt
	}
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > 3600 {
		elapsed = 3600
	}
	add := float64(elapsed) / 8.0 / (1024 * 1024 * 1024)
	newOut := baseOut
	if outBPS != nil {
		newOut = baseOut + *outBPS*add
	}
	newIn := baseIn
	if inBPS != nil {
		newIn = baseIn + *inBPS*add
	}
	_, _ = db.UpdateAccount(a.ID, map[string]interface{}{
		"nic_used_gb": newOut, "nic_in_used_gb": newIn,
		"nic_used_month": month, "nic_sampled_at": nowTS})
	return &newOut, &newIn
}

// stopExclusionLifted mirrors Python _stop_exclusion_lifted: a manual /
// threshold stop exclusion lasts only until the next API traffic
// refresh; usage back under the recovery line (threshold − 2%) lifts
// it. Returns the reason text, or "" when still excluded.
func stopExclusionLifted(a db.Account, usedGB *float64, settings map[string]string) string {
	if a.StopReason != "manual" && a.StopReason != "threshold" {
		return ""
	}
	if usedGB == nil {
		return ""
	}
	quota := 200.0
	if a.QuotaGB != nil {
		quota = *a.QuotaGB
	} else if f, err := parseFloat(settings["quota_gb"]); err == nil {
		quota = f
	}
	if quota == 0 {
		return ""
	}
	thr := 95.0
	if a.ProtectionThresholdPct != nil {
		thr = *a.ProtectionThresholdPct
	} else if f, err := parseFloat(settings["protection_threshold_pct"]); err == nil {
		thr = f
	}
	line := thr - engine.RecoveryHysteresisPct
	rate := *usedGB / quota * 100.0
	if rate < line {
		return fmt.Sprintf("用量 %.2f%% 在阈值内（恢复线 %.0f%%）", rate, line)
	}
	return ""
}

func parseFloat(v string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(v), 64)
}

// keepaliveRejoined mirrors Python _keepalive_rejoined: accounts whose
// manual/threshold stop marker was cleared by this round's refresh
// (usage back under the recovery line).
func keepaliveRejoined(before, after []db.Account, settings map[string]string, now time.Time) map[int64]string {
	afterByID := map[int64]db.Account{}
	for _, a := range after {
		afterByID[a.ID] = a
	}
	out := map[int64]string{}
	for _, row := range before {
		if row.StopReason != "manual" && row.StopReason != "threshold" {
			continue
		}
		if strings.TrimSpace(row.InstanceStatus) != "Stopped" {
			continue
		}
		nw, ok := afterByID[row.ID]
		if !ok || nw.StopReason != "" {
			continue
		}
		if reason := stopExclusionLifted(row, nw.TrafficUsedGB, settings); reason != "" {
			out[row.ID] = reason
		}
	}
	return out
}

// logKeepaliveSkips mirrors Python _log_keepalive_skips: log every
// round; one event per (account, reason, stopped_at).
func logKeepaliveSkips(accounts []db.Account, skipped []engine.KeepaliveSkip) {
	if len(skipped) == 0 {
		return
	}
	byID := map[int64]db.Account{}
	for _, a := range accounts {
		byID[a.ID] = a
	}
	for _, sk := range skipped {
		row := byID[sk.AccountID]
		name := row.Name
		if name == "" {
			name = fmt.Sprintf("%d", sk.AccountID)
		}
		label := StopReasonLabels[sk.Reason]
		if label == "" {
			label = sk.Reason
		}
		log.Printf("scheduler: 保活跳过 %s：%s，保活不拉起", name, label)
		key := fmt.Sprintf("keepalive_skip_logged:%d:%s:%d", sk.AccountID, sk.Reason, row.StoppedAt)
		if db.GetFlag(key) != "" {
			continue
		}
		_ = db.SetFlag(key, "1")
		_, _ = db.AddEvent("keepalive_skip", "保活跳过",
			fmt.Sprintf("%s %s，保活不拉起", name, label), int64Ptr(sk.AccountID), nil, time.Now().Unix())
	}
}

// checkThresholdAlarms mirrors Python _check_threshold_alarms: usage
// first crossing the fixed 80% line (and below the protection
// threshold) pushes once; recovering below 80% clears the flag.
// Already at/above the protection threshold: no alarm (the eviction
// path handles it), but set the flag so falling back to 80%+ does not
// immediately re-alarm. A threshold_alarm log event is written whether
// the toggle is on or off.
func checkThresholdAlarms(settings map[string]string, accounts []db.Account, n *notify.Notifier) {
	for _, a := range accounts {
		used := a.TrafficUsedGB
		quota := 200.0
		if a.QuotaGB != nil {
			quota = *a.QuotaGB
		} else if f, err := parseFloat(settings["quota_gb"]); err == nil {
			quota = f
		}
		if used == nil || quota == 0 {
			continue
		}
		rate := *used / quota * 100.0
		thr := 95.0
		if a.ProtectionThresholdPct != nil {
			thr = *a.ProtectionThresholdPct
		} else if f, err := parseFloat(settings["protection_threshold_pct"]); err == nil {
			thr = f
		}
		key := fmt.Sprintf("threshold_alarm:%d", a.ID)
		if rate < ThresholdAlarmPct {
			if db.GetFlag(key) != "" {
				_ = db.DeleteFlag(key)
			}
			continue
		}
		if rate >= thr {
			_ = db.SetFlag(key, "1")
			continue
		}
		if db.GetFlag(key) != "" {
			continue
		}
		_ = db.SetFlag(key, "1")
		title := "阈值报警"
		body := fmt.Sprintf("%s 使用率 %.2f%% 已达到 80%%，阈值 %.0f%%（已用 %.2f / %.0f G），请注意流量余量",
			a.Name, rate, thr, *used, quota)
		sent := n.Send("threshold_alarm", title, body, false)
		if len(sent) == 0 && len(n.LastErrors) > 0 {
			var parts []string
			for k, v := range n.LastErrors {
				parts = append(parts, k+"："+v)
			}
			sort.Strings(parts)
			_, _ = db.AddEvent("error", "通知发送失败", title+"："+strings.Join(parts, "; "), nil, nil, time.Now().Unix())
		}
		_, _ = db.AddEvent("threshold_alarm", title, body, int64Ptr(a.ID), nil, time.Now().Unix())
	}
}

func briefError(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, "RequestID"); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return strings.TrimSpace(msg)
}

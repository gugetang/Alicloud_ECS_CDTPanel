package scheduler

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/notify"
)

// ---- threshold recovery ----

type recoveredItem struct {
	account   db.Account
	view      engine.AccountView
	rate      float64
	threshold float64
	line      float64
	fallback  bool
}

// evaluateThresholdRecovery mirrors Python _evaluate_threshold_recovery
// (pure computation, no flags/events): for every previously evicted
// account, usage below the recovery line (threshold − 2%) recovers;
// between the line and the threshold, only the 24h fallback recovers
// (and only when the traffic sample is fresh — under 1h old — so a
// stale rate cannot trigger a false recovery); unknown traffic never
// recovers.
func evaluateThresholdRecovery(settings map[string]string, accounts []db.Account, now time.Time) []recoveredItem {
	cfg := engine.ConfigFromSettings(settings)
	views := map[int64]engine.AccountView{}
	groups, _ := db.ListGroups()
	for _, v := range toViews(accounts, settings, groups) {
		views[v.ID] = v
	}
	var out []recoveredItem
	for _, a := range accounts {
		evictedSinceRaw := db.GetFlag(fmt.Sprintf("evicted:%d", a.ID))
		if evictedSinceRaw == "" {
			continue
		}
		v, ok := views[a.ID]
		if !ok {
			continue
		}
		rate, ok := v.UsageRate()
		if !ok {
			continue
		}
		thr := effProtection(v, cfg)
		line := thr - engine.RecoveryHysteresisPct
		fallback := false
		switch {
		case rate < line:
			// Normal recovery.
		case rate < thr:
			since := parseFlagDT(evictedSinceRaw, now)
			if since == nil || now.Sub(*since) < 24*time.Hour {
				continue
			}
			latest, hasLatest := db.GetLatestTrafficSampleAt(a.ID)
			nowTS := now.Unix()
			if !hasLatest || nowTS-latest < 3600 {
				fallback = true
			} else {
				continue
			}
		default:
			continue
		}
		out = append(out, recoveredItem{account: a, view: v, rate: rate, threshold: thr, line: line, fallback: fallback})
	}
	return out
}

// persistThresholdRecovery mirrors Python _persist_threshold_recovery:
// clear evicted flags, log recovery events, and pull up (per
// threshold_recovery_action) unless the plan already started the
// instance. Accounts still evicted this round get their flag (re)written.
func (s *Scheduler) persistThresholdRecovery(settings map[string]string, accounts []db.Account, plan *engine.Plan, recovered []recoveredItem, startedByPlan map[int64]bool, now time.Time) []string {
	var done []string
	evictedNow := map[int64]bool{}
	for _, id := range plan.EvictedAccountIDs {
		evictedNow[id] = true
	}
	for _, a := range accounts {
		if evictedNow[a.ID] {
			key := fmt.Sprintf("evicted:%d", a.ID)
			if db.GetFlag(key) == "" {
				_ = db.SetFlag(key, now.Format(time.RFC3339))
			}
		}
	}
	for _, item := range recovered {
		a := item.account
		aid := a.ID
		v := item.view
		rate, thr, line := item.rate, item.threshold, item.line
		_ = db.DeleteFlag(fmt.Sprintf("evicted:%d", aid))
		lastRaw := db.GetFlag(fmt.Sprintf("recovered_at:%d", aid))
		last := parseFlagDT(lastRaw, now)
		withinHour := last != nil && now.Sub(*last) < time.Hour
		// B-02: only write the recovered_at flag when actually
		// recording/executing the recovery.
		if !withinHour {
			_ = db.SetFlag(fmt.Sprintf("recovered_at:%d", aid), now.Format(time.RFC3339))
		}
		var title, detail string
		if item.fallback {
			title = "超时兜底恢复，已重新加入 DDNS"
			detail = fmt.Sprintf("%s 被踢出已超 24 小时，使用率 %.1f%% 低于阈值 %.0f%%（未到恢复线 %.0f%%），兜底恢复",
				a.Name, rate, thr, line)
		} else {
			title = "流量更新，已自动重新加入 DDNS"
			detail = fmt.Sprintf("%s 使用率 %.1f%% < 恢复线 %.0f%%", a.Name, rate, line)
		}
		action := "start"
		if v.RecoveryAction != nil && *v.RecoveryAction != "" {
			action = strings.ToLower(strings.TrimSpace(*v.RecoveryAction))
		} else if s := strings.ToLower(strings.TrimSpace(settings["threshold_recovery_action"])); s != "" {
			action = s
		}
		if action != "start" && action != "keep_stopped" {
			action = "start"
		}
		if action == "keep_stopped" {
			msg := fmt.Sprintf("阈值恢复，已入池，保持停机：%s", a.Name)
			done = append(done, msg)
			if !withinHour {
				extra := ""
				if item.fallback {
					extra = "；超时兜底恢复"
				}
				_, _ = db.AddEvent("recovery", "阈值恢复，已入池，保持停机",
					fmt.Sprintf("%s（使用率 %.1f%% < 恢复线 %.0f%%）%s", a.Name, rate, line, extra),
					int64Ptr(aid), nil, now.Unix())
			}
			continue
		}
		if strings.TrimSpace(v.Status) == "Stopped" && !withinHour && !startedByPlan[aid] {
			if !engine.IsInDailyWindow(v, now) {
				msg := fmt.Sprintf("阈值恢复，已入池，定时关机窗口内暂不拉起：%s（使用率 %.1f%% < 恢复线 %.0f%%）", a.Name, rate, line)
				done = append(done, msg)
				_, _ = db.AddEvent("recovery", "阈值恢复，定时关机窗口内暂不拉起",
					fmt.Sprintf("%s 使用率 %.1f%% < 恢复线 %.0f%%；每日定时关机优先，待开机窗口再拉起", a.Name, rate, line),
					int64Ptr(aid), nil, now.Unix())
			} else {
				view := v
				var err error
				if s.Cloud != nil {
					err = s.Cloud.Start(&view)
				} else {
					err = fmt.Errorf("未配置云操作")
				}
				if err != nil {
					msg := fmt.Sprintf("%s 阈值恢复拉起失败：%s", a.Name, briefError(err))
					done = append(done, msg)
					_, _ = db.AddEvent("error", "阈值恢复拉起失败", msg, int64Ptr(aid), nil, now.Unix())
				} else {
					_ = db.ClearStopReason(aid)
					msg := fmt.Sprintf("阈值恢复，已拉起：%s（使用率 %.1f%% < 恢复线 %.0f%%）", a.Name, rate, line)
					done = append(done, msg)
					_, _ = db.AddEvent("recovery", title, msg, int64Ptr(aid), nil, now.Unix())
					s.notifier(settings).Send("instance_start", "实例启动",
						fmt.Sprintf("%s 已启动，原因：阈值恢复（使用率 %.1f%% < 恢复线 %.0f%%）", a.Name, rate, line), false)
				}
			}
		} else {
			msg := fmt.Sprintf("阈值恢复，已入池：%s（使用率 %.1f%% < 恢复线 %.0f%%）", a.Name, rate, line)
			done = append(done, msg)
			if !withinHour {
				_, _ = db.AddEvent("recovery", title, detail, int64Ptr(aid), nil, now.Unix())
			}
		}
	}
	return done
}

// ---- daily on/off ----

// applyDailySchedule mirrors Python _apply_daily_schedule: per-account
// daily on/off with a catch-up window of max(30min, refresh interval),
// once per day per account (flags daily_on_done / daily_off_done).
// Evicted accounts skip power-on without consuming the flag (B-03).
func (s *Scheduler) applyDailySchedule(settings map[string]string, now time.Time) []string {
	accounts, err := db.ListAccounts()
	if err != nil || len(accounts) == 0 {
		return nil
	}
	cfg := engine.ConfigFromSettings(settings)
	groups, _ := db.ListGroups()
	views := map[int64]engine.AccountView{}
	for _, v := range toViews(accounts, settings, groups) {
		views[v.ID] = v
	}
	window := time.Duration(maxInt(30, refreshMinutes(settings))) * time.Minute
	var done []string
	for _, a := range accounts {
		if a.DailyScheduleEnabled == 0 {
			continue
		}
		v, ok := views[a.ID]
		if !ok {
			continue
		}
		onH, onM := parseHHMM(a.DailyOnTime)
		if a.DailyOnTime == "" {
			onH, onM = 8, 0
		}
		offH, offM := parseHHMM(a.DailyOffTime)
		if a.DailyOffTime == "" {
			offH, offM = 20, 0
		}
		onDT := time.Date(now.Year(), now.Month(), now.Day(), onH, onM, 0, 0, now.Location())
		if onDT.After(now) {
			onDT = onDT.AddDate(0, 0, -1)
		}
		offDT := time.Date(onDT.Year(), onDT.Month(), onDT.Day(), offH, offM, 0, 0, now.Location())
		if !offDT.After(onDT) {
			offDT = offDT.AddDate(0, 0, 1)
		}
		// --- power on ---
		onKey := fmt.Sprintf("daily_on_done:%d:%s", a.ID, onDT.Format("2006-01-02"))
		if !onDT.After(now) && now.Before(onDT.Add(window)) && db.GetFlag(onKey) == "" {
			rate, rateOK := v.UsageRate()
			evicted := rateOK && rate >= effProtection(v, cfg)
			if evicted {
				msg := fmt.Sprintf("%s 定时开机已跳过（已跳出：使用率 %.1f%% ≥ 阈值 %.0f%%）",
					a.Name, rate, effProtection(v, cfg))
				done = append(done, msg)
				_, _ = db.AddEvent("schedule", "定时开机已跳过", msg, int64Ptr(a.ID), nil, now.Unix())
			} else {
				_ = db.SetFlag(onKey, now.Format(time.RFC3339))
				if strings.TrimSpace(v.Status) == "Stopped" {
					view := v
					var startErr error
					if s.Cloud != nil {
						startErr = s.Cloud.Start(&view)
					} else {
						startErr = fmt.Errorf("未配置云操作")
					}
					if startErr != nil {
						msg := fmt.Sprintf("%s 定时开机失败：%s", a.Name, briefError(startErr))
						done = append(done, msg)
						_, _ = db.AddEvent("error", "定时开机失败", msg, int64Ptr(a.ID), nil, now.Unix())
					} else {
						_ = db.ClearStopReason(a.ID)
						onTime := a.DailyOnTime
						if onTime == "" {
							onTime = "08:00"
						}
						msg := fmt.Sprintf("%s 定时开机已执行（每日 %s）", a.Name, onTime)
						done = append(done, msg)
						_, _ = db.AddEvent("schedule", "定时开机", msg, int64Ptr(a.ID), nil, now.Unix())
						s.notifier(settings).Send("instance_start", "实例启动",
							fmt.Sprintf("%s 已启动，原因：定时开机（每日 %s）", a.Name, onTime), false)
					}
				}
			}
		}
		// --- power off ---
		offKey := fmt.Sprintf("daily_off_done:%d:%s", a.ID, offDT.Format("2006-01-02"))
		if !offDT.After(now) && now.Before(offDT.Add(window)) && db.GetFlag(offKey) == "" {
			_ = db.SetFlag(offKey, now.Format(time.RFC3339))
			if strings.TrimSpace(v.Status) == "Running" {
				view := v
				var stopErr error
				if s.Cloud != nil {
					stopErr = s.Cloud.Stop(&view, false)
				} else {
					stopErr = fmt.Errorf("未配置云操作")
				}
				if stopErr != nil {
					msg := fmt.Sprintf("%s 定时关机失败：%s", a.Name, briefError(stopErr))
					done = append(done, msg)
					_, _ = db.AddEvent("error", "定时关机失败", msg, int64Ptr(a.ID), nil, now.Unix())
				} else {
					_ = db.SetStopReason(a.ID, "schedule", now.Unix())
					offTime := a.DailyOffTime
					if offTime == "" {
						offTime = "20:00"
					}
					msg := fmt.Sprintf("%s 定时关机已执行（每日 %s）", a.Name, offTime)
					done = append(done, msg)
					_, _ = db.AddEvent("schedule", "定时关机", msg, int64Ptr(a.ID), nil, now.Unix())
					s.notifier(settings).Send("instance_stop", "实例停机",
						fmt.Sprintf("%s 已停机（普通停机），原因：定时关机（每日 %s）", a.Name, offTime), false)
				}
			}
		}
	}
	return done
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ---- daily report ----

// defaultReportAccounts maps db rows to daily-report rows (evicted
// from flags, usage rate from traffic/quota). The api package's richer
// public view (status dots, queue ranks) is used when the caller
// injects ReportAccounts.
func defaultReportAccounts(accounts []db.Account, settings map[string]string) []notify.ReportAccount {
	evicted, _ := db.ListEvictedAccountIDs()
	out := make([]notify.ReportAccount, 0, len(accounts))
	for _, a := range accounts {
		ra := notify.ReportAccount{
			Name: a.Name, InstanceStatus: a.InstanceStatus, PublicIP: a.PublicIP,
			TrafficUsedGB: a.TrafficUsedGB, QuotaGB: a.QuotaGB,
			BillingMonthCost: a.BillingMonthCost, BillingCurrency: a.BillingCurrency,
			BillingBalance: a.BillingBalance, BillingBalanceCurrency: a.BillingBalanceCurrency,
			Evicted: evicted[a.ID],
		}
		if a.TrafficUsedGB != nil {
			quota := 200.0
			if a.QuotaGB != nil {
				quota = *a.QuotaGB
			} else if f, err := parseFloat(settings["quota_gb"]); err == nil {
				quota = f
			}
			if quota != 0 {
				r := *a.TrafficUsedGB / quota * 100
				ra.UsageRate = &r
			}
			if ra.QuotaGB == nil {
				q := quota
				ra.QuotaGB = &q
			}
		}
		out = append(out, ra)
	}
	return out
}

// maybeSendDailyReport mirrors Python _maybe_send_daily_report: push
// the daily report once per (date, configured time) per channel;
// per-channel success is persisted, failures retry each round.
func (s *Scheduler) maybeSendDailyReport(settings map[string]string, now time.Time) bool {
	hh, mm := parseHHMM(firstNonEmpty(settings["daily_report_time"], "00:00"))
	due := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
	today := now.Format("2006-01-02")
	timeKey := fmt.Sprintf("%02d:%02d", hh, mm)
	lastRaw := db.GetFlag("daily_report_last_check")
	timeSeen := db.GetFlag("daily_report_time_seen")
	touchLastCheck := func() {
		_ = db.SetFlag("daily_report_last_check", now.Format(time.RFC3339))
	}
	if settings["scheduler_paused"] == "1" || refreshMinutes(settings) == 0 {
		touchLastCheck()
		return false
	}
	if lastRaw == "" {
		touchLastCheck()
		return false
	}
	last := parseFlagDT(lastRaw, now)
	if last == nil {
		touchLastCheck()
		return false
	}
	if now.Before(due) {
		return false
	}
	timeChanged := timeSeen != "" && timeSeen != timeKey
	_ = db.SetFlag("daily_report_time_seen", timeKey)
	handledKey := fmt.Sprintf("daily_report_handled:%s:%s", today, timeKey)
	if db.GetFlag(handledKey) != "" && !last.Before(due) {
		return false
	}
	var enabled []string
	if settings["telegram_enabled"] == "1" {
		enabled = append(enabled, "telegram")
	}
	if settings["email_enabled"] == "1" {
		enabled = append(enabled, "email")
	}
	attempted := false
	for _, ch := range enabled {
		if db.GetFlag(fmt.Sprintf("daily_report_sent:%s:%s:%s", today, timeKey, ch)) != "" ||
			db.GetFlag(fmt.Sprintf("daily_report_fail_logged:%s:%s:%s", today, timeKey, ch)) != "" {
			attempted = true
		}
	}
	if !timeChanged && !attempted && !last.Before(due) {
		_ = db.SetFlag(handledKey, now.Format(time.RFC3339))
		touchLastCheck()
		return false
	}
	accounts, err := db.ListAccounts()
	if err != nil || len(accounts) == 0 {
		_ = db.SetFlag(handledKey, now.Format(time.RFC3339))
		touchLastCheck()
		return false
	}
	build := s.ReportAccounts
	if build == nil {
		build = defaultReportAccounts
	}
	pub := notify.FilterDailyReportAccounts(build(accounts, settings), settings, false)
	if len(pub) == 0 {
		_ = db.SetFlag(handledKey, now.Format(time.RFC3339))
		touchLastCheck()
		return false
	}
	n := s.notifier(settings)
	if !n.Enabled("daily_report") {
		_ = db.SetFlag(handledKey, now.Format(time.RFC3339))
		touchLastCheck()
		return false
	}
	if len(enabled) == 0 {
		_ = db.SetFlag(handledKey, now.Format(time.RFC3339))
		touchLastCheck()
		_, _ = db.AddEvent("daily_report", "每日财报未推送",
			fmt.Sprintf("%s 已到推送时间，但未启用任何通知渠道", today), nil, nil, now.Unix())
		return true
	}
	var pending []string
	for _, ch := range enabled {
		if db.GetFlag(fmt.Sprintf("daily_report_sent:%s:%s:%s", today, timeKey, ch)) == "" {
			pending = append(pending, ch)
		}
	}
	if len(pending) == 0 {
		return false
	}
	isRetry := len(pending) < len(enabled)
	touchLastCheck()
	var sent []string
	failed := map[string]string{}
	for _, ch := range pending {
		got := n.SendDailyReport(pub, today, false, true, ch)
		found := false
		for _, g := range got {
			if g == ch {
				found = true
			}
		}
		if found {
			_ = db.SetFlag(fmt.Sprintf("daily_report_sent:%s:%s:%s", today, timeKey, ch), now.Format(time.RFC3339))
			sent = append(sent, ch)
		} else {
			failed[ch] = n.LastErrors[ch]
		}
	}
	if len(sent) > 0 {
		title := "每日财报已推送"
		if isRetry {
			title = "每日财报已补推"
		}
		_, _ = db.AddEvent("daily_report", title,
			fmt.Sprintf("%s %s 共 %d 个账户，渠道：%s", today, timeKey, len(pub), strings.Join(sent, ",")),
			nil, nil, now.Unix())
	}
	if len(failed) > 0 {
		logDailyFail(today, timeKey, failed, now)
	}
	return true
}

func logDailyFail(today, timeKey string, errors map[string]string, now time.Time) {
	var newFail []string
	for ch := range errors {
		if db.GetFlag(fmt.Sprintf("daily_report_fail_logged:%s:%s:%s", today, timeKey, ch)) == "" {
			newFail = append(newFail, ch)
		}
	}
	if len(newFail) == 0 {
		return
	}
	sort.Strings(newFail)
	for _, ch := range newFail {
		_ = db.SetFlag(fmt.Sprintf("daily_report_fail_logged:%s:%s:%s", today, timeKey, ch), now.Format(time.RFC3339))
	}
	var parts []string
	for _, ch := range newFail {
		detail := errors[ch]
		if detail == "" {
			detail = "发送失败"
		}
		parts = append(parts, ch+"："+detail)
	}
	_, _ = db.AddEvent("error", "每日财报推送失败",
		fmt.Sprintf("%s %s 通知渠道失败：%s", today, timeKey, strings.Join(parts, "; ")),
		nil, nil, now.Unix())
}

// ---- daily cleanup ----

// maybeAutoBackupDaily is a NEW feature (no Python equivalent): once a
// day at auto_backup_time (default 02:00, in the panel's configured
// timezone), run the injected AutoBackup (full backup + WebDAV upload)
// and record an event. The auto_backup_done=<date> flag makes it
// once-a-day; without WebDAV configured the run is skipped with one
// event per day, and a failed upload is logged once per day too.
func (s *Scheduler) maybeAutoBackupDaily(settings map[string]string, now time.Time) bool {
	if settings["auto_backup_enabled"] != "1" {
		return false
	}
	today := now.Format("2006-01-02")
	if db.GetFlag("auto_backup_done") == today {
		return false
	}
	hh, mm := parseHHMM(db.NormAutoBackupTime(settings["auto_backup_time"]))
	if now.Hour() < hh || (now.Hour() == hh && now.Minute() < mm) {
		return false
	}
	_ = db.SetFlag("auto_backup_done", today)
	if strings.TrimSpace(settings["webdav_url"]) == "" {
		_, _ = db.AddEvent("backup", "自动备份已跳过",
			"已到自动备份时间，但未配置 WebDAV，跳过本次备份", nil, nil, now.Unix())
		log.Printf("scheduler: 自动备份已跳过（未配置 WebDAV）")
		return true
	}
	if s.AutoBackup == nil {
		return true
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := s.AutoBackup(ctx)
	if err != nil {
		_, _ = db.AddEvent("error", "自动备份失败",
			fmt.Sprintf("自动备份失败：%v", err), nil, nil, now.Unix())
		log.Printf("scheduler: 自动备份失败: %v", err)
		return true
	}
	size, _ := res["size"]
	_, _ = db.AddEvent("backup", "自动备份完成",
		fmt.Sprintf("自动备份已上传到云端（%v 字节）", size), nil, nil, now.Unix())
	log.Printf("scheduler: 自动备份完成（%v 字节）", size)
	return true
}

// maybeCleanupDaily mirrors Python _maybe_cleanup_daily: once a day at
// cleanup_time (default 03:00), flag cleanup_done=<date>.
func (s *Scheduler) maybeCleanupDaily(settings map[string]string, now time.Time) bool {
	today := now.Format("2006-01-02")
	if db.GetFlag("cleanup_done") == today {
		return false
	}
	hh, mm := parseHHMM(db.NormCleanupTime(settings["cleanup_time"]))
	if now.Hour() < hh || (now.Hour() == hh && now.Minute() < mm) {
		return false
	}
	result, err := db.RunCleanupAt(now.Unix(), now.Format("2006-01-02 15:04"))
	if err != nil {
		log.Printf("scheduler: 数据清理失败: %v", err)
	} else {
		log.Printf("scheduler: 数据清理：事件 %v 条、流量采样 %v 条、临时文件 %v 个",
			result["events_deleted"], result["traffic_samples_deleted"], result["temp_files_deleted"])
	}
	_ = db.SetFlag("cleanup_done", today)
	return true
}

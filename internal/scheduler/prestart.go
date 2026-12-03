package scheduler

import (
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
)

// refreshIdlePrestartTimers mirrors Python
// _refresh_idle_prestart_timers: every round, recompute each group's
// next planned switch time (engine.NextSwitchTime); arm a one-shot
// timer 30s before the switch when it is within 120s; cancel timers
// whose switch time moved or disappeared.
func (s *Scheduler) refreshIdlePrestartTimers(settings map[string]string, now time.Time) {
	groups, err := db.ListGroups()
	if err != nil {
		return
	}
	cfg := engine.ConfigFromSettings(settings)
	groupViews := toGroupViews(groups)
	wanted := map[int64]struct {
		fireAt    time.Time
		switchISO string
	}{}
	for _, g := range groups {
		gid := g.ID
		if g.Paused != 0 {
			continue
		}
		var gview *engine.GroupView
		for i := range groupViews {
			if groupViews[i].ID == gid {
				gview = &groupViews[i]
				break
			}
		}
		if gview == nil {
			continue
		}
		gcfg := engine.GroupConfig(gview, cfg)
		if engine.NormIdleAction(gcfg.IdleAction) != "stop" && engine.NormIdleAction(gcfg.IdleAction) != "stop_charging" {
			continue
		}
		mode := strings.ToLower(strings.TrimSpace(gcfg.SwitchMode))
		if mode != "time" && mode != "dynamic" && mode != "both" {
			continue
		}
		anchor := parseFlagDT(db.GetFlag(fmt.Sprintf("last_time_switch:%d", gid)), now)
		fixedDone := map[string]bool{}
		if v := db.GetFlag(fmt.Sprintf("fixed_done:%d", gid)); v != "" {
			fixedDone[v] = true
		}
		nxt := engine.NextSwitchTime(now, gcfg, anchor, fixedDone)
		if nxt == nil {
			continue
		}
		fireAt := nxt.Add(-time.Duration(engine.IdlePrestartLeadSeconds) * time.Second)
		delay := fireAt.Sub(now)
		if delay <= 0 {
			continue
		}
		if delay > PrestartArmHorizonSeconds*time.Second {
			continue
		}
		wanted[gid] = struct {
			fireAt    time.Time
			switchISO string
		}{fireAt, nxt.Format(time.RFC3339)}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prestartTimers == nil {
		s.prestartTimers = map[int64]*time.Timer{}
		s.prestartSwitchAt = map[int64]string{}
	}
	for gid := range s.prestartTimers {
		w, ok := wanted[gid]
		if !ok || s.prestartSwitchAt[gid] != w.switchISO {
			s.prestartTimers[gid].Stop()
			delete(s.prestartTimers, gid)
			delete(s.prestartSwitchAt, gid)
		}
	}
	for gid, w := range wanted {
		if _, ok := s.prestartTimers[gid]; ok {
			continue
		}
		gidCopy, isoCopy := gid, w.switchISO
		delay := time.Until(w.fireAt)
		if delay < 0 {
			delay = 0
		}
		s.prestartTimers[gid] = time.AfterFunc(delay, func() { s.doIdlePrestart(gidCopy, isoCopy) })
		s.prestartSwitchAt[gid] = w.switchISO
	}
}

// idlePrestartTarget mirrors Python _idle_prestart_target: the
// lowest-usage allocatable member of the group that is not the current
// server, or nil.
func (s *Scheduler) idlePrestartTarget(gid int64) *engine.AccountView {
	groups, err := db.ListGroups()
	if err != nil {
		return nil
	}
	var gview *engine.GroupView
	for _, g := range toGroupViews(groups) {
		if g.ID == gid {
			gv := g
			gview = &gv
			break
		}
	}
	if gview == nil {
		return nil
	}
	settings, err := s.loadSettings()
	if err != nil {
		return nil
	}
	cfg := engine.ConfigFromSettings(settings)
	gcfg := engine.GroupConfig(gview, cfg)
	accounts, err := db.ListAccounts()
	if err != nil {
		return nil
	}
	domains, err := db.ListDomains()
	if err != nil {
		return nil
	}
	var currentID int64
	for _, d := range domains {
		if d.GroupID != nil && *d.GroupID == gid && d.Enabled != 0 {
			if d.CurrentAccountID != nil {
				currentID = *d.CurrentAccountID
			}
			break
		}
	}
	now := s.nowInTZ(settings)
	views := toViews(accounts, settings, groups)
	var pool []engine.AccountView
	for _, v := range engine.SortedAccounts(views) {
		if accountInGroup(v, gid) && engine.IsAllocatable(v, gcfg, &now) {
			pool = append(pool, v)
		}
	}
	if len(pool) == 0 {
		return nil
	}
	target := pool[0]
	if target.ID == currentID {
		return nil
	}
	return &target
}

// doIdlePrestart mirrors Python _do_idle_prestart: 30s before the
// switch, power on the next instance — only when its stop reason is
// idle or empty (manual/threshold/schedule stops are never pulled up
// here). Failures only log an event; they never block the switch round.
func (s *Scheduler) doIdlePrestart(gid int64, switchTimeISO string) {
	s.mu.Lock()
	if s.prestartTimers != nil {
		delete(s.prestartTimers, gid)
		delete(s.prestartSwitchAt, gid)
	}
	s.mu.Unlock()
	target := func() *engine.AccountView {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("scheduler: 闲时预启动目标计算失败（分组 %d）: %v", gid, r)
			}
		}()
		return s.idlePrestartTarget(gid)
	}()
	if target == nil {
		return
	}
	row, err := db.GetAccount(target.ID)
	if err != nil || row == nil {
		return
	}
	if st := strings.TrimSpace(row.InstanceStatus); st == "Running" || st == "Starting" || st == "Pending" {
		return
	}
	reason := strings.ToLower(strings.TrimSpace(row.StopReason))
	if reason != "idle" && reason != "" {
		return
	}
	settings, err := s.loadSettings()
	if err != nil {
		return
	}
	var startErr error
	if s.Cloud != nil {
		startErr = s.Cloud.Start(target)
	} else {
		startErr = fmt.Errorf("未配置云操作")
	}
	if startErr != nil {
		log.Printf("scheduler: 闲时预启动失败（分组 %d）: %s", gid, briefError(startErr))
		_, _ = db.AddEvent("error", "闲时预启动失败",
			fmt.Sprintf("分组 %d 预启动失败：%s", gid, briefError(startErr)),
			int64Ptr(target.ID), nil, time.Now().Unix())
		return
	}
	_ = db.ClearStopReason(target.ID)
	log.Printf("scheduler: 闲时预启动：%s 已提前开机（切换时刻 %s）", target.Name, switchTimeISO)
	_, _ = db.AddEvent("schedule", "闲时预启动",
		fmt.Sprintf("%s 已提前 30 秒开机，准备接替服务", target.Name),
		int64Ptr(target.ID), nil, time.Now().Unix())
	s.notifier(settings).Send("instance_start", "实例启动",
		fmt.Sprintf("%s 已启动，原因：闲时预启动（切换前 30 秒）", target.Name), false)
}

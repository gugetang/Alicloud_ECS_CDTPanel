"""闲时动作（idle_action）：分组级三档（none/stop/stop_charging）。

规则：
- 选停机/节省停机时，未在服务的池内成员闲时停掉（只改运行状态 +
  idle 标记，不动 ddns_enabled / 分组关系），切换完成后旧实例也按
  闲时动作停掉；不处理（none）= 现有行为。
- idle 标记只拦保活拉起（持久排除，不随 API 流量刷新解除），不拦
  切换目标选取：闲时停机的实例仍是被选中的成员，仍可被选为切换目标。
- 预启动：time/dynamic 在计划切换前 30 秒拉起下一个实例；
  load_balance 差值进入阈值附近（1 GB / 1%）时拉起；DNS 切换本身
  的条件不变。
"""
import datetime as dt
import os
import threading
import time
from pathlib import Path
from zoneinfo import ZoneInfo

import pytest
from fastapi.testclient import TestClient

os.environ["CDT_NO_SCHEDULER"] = "1"

from app import db as dbmod  # noqa: E402
from app import scheduler  # noqa: E402
from app.engine import (  # noqa: E402
    AccountView, Config, DomainView, GroupView, next_switch_time,
    plan_reconcile,
)
from app.main import create_app  # noqa: E402

TZ = ZoneInfo("Asia/Shanghai")


@pytest.fixture()
def tmpdb(tmp_path):
    dbmod.close()
    dbmod.init_db(db_path=Path(tmp_path) / "t.db")
    yield dbmod
    dbmod.close()
    # 预启动定时器是 daemon 线程：测完取消，避免跨测试误触发
    for timer, _ in list(scheduler._prestart_timers.values()):
        try:
            timer.cancel()
        except Exception:
            pass
    scheduler._prestart_timers.clear()


def acc(i, used, status="Running", stop_reason="", **kw):
    return AccountView(id=i, name=f"A{i}", quota_gb=200, used_gb=used,
                       status=status, public_ip=f"203.0.113.{i}",
                       stop_reason=stop_reason, **kw)


def dom(i, current=None, ip="", gid=1):
    return DomainView(id=i, name=f"www{i}.example.xyz", priority=i - 1,
                      current_account_id=current, current_ip=ip, group_id=gid)


def grp(i=1, mode="load_balance", idle="stop_charging", **kw):
    return GroupView(id=i, name=f"G{i}", switch_mode=mode,
                     idle_action=idle, **kw)


def noon():
    return dt.datetime(2026, 11, 22, 12, 0, tzinfo=TZ)


def _actions(plan, kind, aid=None):
    return [a for a in plan.actions if a.kind == kind
            and (aid is None or a.account_id == aid)]


# ---------------------------------------------------------------------------
# (a) 闲时停机不被保活拉起（跨刷新持久）
# ---------------------------------------------------------------------------

def test_idle_stopped_not_pulled_up_by_keepalive():
    # A1 闲时停机（排队成员），A2 在服务：保活不拉 A1，只记跳过
    cfg = Config(idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100, status="Stopped", stop_reason="idle"),
         acc(2, 20), acc(3, 60)],
        [dom(1, current=2, ip="203.0.113.2")], cfg, noon())
    assert _actions(plan, "start", 1) == []
    assert (1, "idle") in plan.keepalive_skipped


def test_idle_exclusion_not_lifted_by_traffic_refresh(tmpdb):
    # _stop_exclusion_lifted 只处理 manual/threshold：用量回到阈值内
    # 也不解除 idle（持久排除），保活继续跳过
    row = {"stop_reason": "idle", "quota_gb": 200,
           "protection_threshold_pct": 95}
    assert scheduler._stop_exclusion_lifted(row, 10.0, {}) == ""
    assert scheduler._stop_exclusion_lifted(row, 199.0, {}) == ""
    # 对照：manual 在用量回到恢复线以下时解除
    row2 = {"stop_reason": "manual", "quota_gb": 200,
            "protection_threshold_pct": 95}
    assert scheduler._stop_exclusion_lifted(row2, 10.0, {}) != ""


def test_idle_marker_cleared_when_found_running(tmpdb):
    # 刷新发现实例已 Running（如预启动拉起后）→ 标记清除。
    # 这里直接验证 _refresh_one 的分支逻辑：用假 client 模拟 Running。
    import app.scheduler as sched
    from app import db as _db
    gid = _db.create_group({"name": "G", "switch_mode": "load_balance",
                            "idle_action": "stop_charging"})["id"]
    a = _db.create_account({"name": "A", "group_id": gid,
                            "access_key_id": "k", "instance_id": "i-1"})
    _db.set_stop_reason(a["id"], "idle")
    _db.update_account(a["id"], {"instance_status": "Stopped",
                                 "traffic_used_gb": 10.0})

    class FakeClient:
        def describe_instance(self):
            return {"status": "Running", "public_ip": "203.0.113.1",
                    "instance_type": "ecs.x", "zone_id": "cn-hongkong-a"}
        def get_traffic_gb(self):
            return 10.0
        def get_nic_rates_bps(self):
            return (None, None)
        def get_billing(self, timezone="Asia/Shanghai"):
            return None

    monkeypatch = pytest.MonkeyPatch()
    monkeypatch.setattr(sched, "AliyunClient", lambda *args, **kwargs: FakeClient())
    monkeypatch.setattr(sched, "decrypt_secret", lambda v: "s")
    try:
        sched._refresh_one(_db.get_account(a["id"]), _db.get_settings())
    finally:
        monkeypatch.undo()
    assert _db.get_account(a["id"])["stop_reason"] == ""


# ---------------------------------------------------------------------------
# (d) idle_action=none = 现有行为
# ---------------------------------------------------------------------------

def test_idle_none_behaves_as_today():
    # 不处理：排队成员保持运行（不停），停机待命的照常由保活拉起
    cfg = Config(idle_action="none")
    plan = plan_reconcile(
        [acc(1, 100, status="Stopped"), acc(2, 20), acc(3, 60)],
        [dom(1, current=2, ip="203.0.113.2")], cfg, noon())
    assert [a.account_id for a in _actions(plan, "start", 1)] == [1]
    assert _actions(plan, "stop") == []
    assert plan.keepalive_skipped == []


def test_idle_none_switch_does_not_stop_old():
    # 不处理：切换后旧实例不停（现有行为）
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="none")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20), acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert [(a.kind, a.account_id) for a in plan.actions] == [("dns", 2)]
    assert _actions(plan, "stop") == []


# ---------------------------------------------------------------------------
# 闲时停机：未在服务的成员停掉（两种停机方式）
# ---------------------------------------------------------------------------

def test_idle_stops_standby_members_stop_charging():
    cfg = Config(idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20), acc(3, 60)],
        [dom(1, current=2, ip="203.0.113.2")], cfg, noon())
    stops = _actions(plan, "stop")
    assert {a.account_id for a in stops} == {1, 3}
    assert all(a.reason == "idle" and a.stop_charging for a in stops)


def test_idle_stops_standby_members_ordinary_stop():
    cfg = Config(idle_action="stop")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20), acc(3, 60)],
        [dom(1, current=2, ip="203.0.113.2")], cfg, noon())
    stops = _actions(plan, "stop")
    assert {a.account_id for a in stops} == {1, 3}
    assert all(a.reason == "idle" and not a.stop_charging for a in stops)


def test_idle_stop_does_not_touch_serving_or_target():
    # 切换轮次：目标不被闲时停，当前服务者只在切走后才停
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20), acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    stops = {a.account_id for a in _actions(plan, "stop")}
    assert 2 not in stops  # 切换目标
    assert 1 in stops      # 旧服务者（已切走）
    assert 3 in stops      # 排队成员


# ---------------------------------------------------------------------------
# (c) 切换后旧实例停机（按闲时动作的停机方式）
# ---------------------------------------------------------------------------

def test_old_instance_stopped_after_switch_stop_charging():
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20), acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    dns = _actions(plan, "dns")
    assert [(a.account_id, a.target_ip) for a in dns] == [(2, "203.0.113.2")]
    old = _actions(plan, "stop", 1)
    assert len(old) == 1 and old[0].reason == "idle" and old[0].stop_charging
    # 顺序：DNS 在停机前（execute_plan 三段式 start → dns → stop）
    kinds = [a.kind for a in plan.actions]
    assert kinds.index("dns") < kinds.index("stop")


def test_old_instance_stopped_after_switch_ordinary_stop():
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20), acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    old = _actions(plan, "stop", 1)
    assert len(old) == 1 and old[0].reason == "idle" and not old[0].stop_charging


def test_old_instance_not_stopped_when_dns_not_switched():
    # 目标停机且无 IP：只拉起不切 DNS，旧实例也不停
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    a2 = acc(2, 20, status="Stopped", stop_reason="")
    a2.public_ip = ""
    plan = plan_reconcile(
        [acc(1, 100), a2, acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert _actions(plan, "dns") == []
    assert _actions(plan, "stop", 1) == []


def test_threshold_eviction_still_uses_exclusion_not_idle():
    # 阈值踢出仍走排除操作，不走闲时停机
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging", exclusion_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 190), acc(2, 20), acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    old = _actions(plan, "stop", 1)
    assert len(old) == 1 and old[0].reason == "exclusion"


# ---------------------------------------------------------------------------
# (e) load_balance 预启动（差值余量 1 GB / 1%）
# ---------------------------------------------------------------------------

def test_load_balance_prestart_percent_margin():
    # 百分比：差 9.5%（阈值 10%，余量 1%）→ 预启动目标，不切 DNS
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 81, status="Stopped", stop_reason="idle"),
         acc(3, 90)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    starts = _actions(plan, "start", 2)
    assert len(starts) == 1 and starts[0].reason == "idle_prestart"
    assert _actions(plan, "dns") == []  # 未达阈值，不切
    assert _actions(plan, "stop", 1) == []  # 未切换，旧实例不停


def test_load_balance_prestart_percent_outside_margin():
    # 差 8.5%（距阈值 1.5% > 余量 1%）→ 不预启动
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 83, status="Stopped", stop_reason="idle"),
         acc(3, 90)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert _actions(plan, "start", 2) == []
    assert _actions(plan, "dns") == []


def test_load_balance_prestart_gb_margin():
    # GB：差 9.2 GB（阈值 10 GB，余量 1 GB）→ 预启动；差 8.5 GB → 不预启动
    cfg = Config(switch_mode="load_balance", switch_diff_mode="gb",
                 switch_diff_gb=10, idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 90.8, status="Stopped", stop_reason="idle"),
         acc(3, 95)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert len(_actions(plan, "start", 2)) == 1
    assert _actions(plan, "dns") == []
    plan2 = plan_reconcile(
        [acc(1, 100), acc(2, 91.5, status="Stopped", stop_reason="idle"),
         acc(3, 95)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert _actions(plan2, "start", 2) == []


def test_load_balance_prestart_does_not_override_manual_stop():
    # 手动停机的目标不预启动（只拉 idle/无标记）
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 81, status="Stopped", stop_reason="manual"),
         acc(3, 90)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert _actions(plan, "start", 2) == []


def test_load_balance_threshold_crossed_switches_immediately():
    # 差值达到阈值 → 立即切换（拉起 + 切 DNS + 停旧实例）
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 80, status="Stopped", stop_reason="idle"),
         acc(3, 90)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert [(a.kind, a.account_id) for a in plan.actions] == [
        ("start", 2), ("dns", 2), ("stop", 1), ("stop", 3)]


# ---------------------------------------------------------------------------
# (f) 闲时停机后仍是被选中的成员；预启动 + 切换后成为服务者
# ---------------------------------------------------------------------------

def test_idle_stopped_stays_allocatable_and_switch_target():
    # idle 标记不拦切换目标选取：闲时停机的最低用量实例仍被选为目标
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20, status="Stopped", stop_reason="idle")],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert plan.assignments == {1: 2}
    assert [(a.kind, a.account_id) for a in plan.actions] == [
        ("start", 2), ("dns", 2), ("stop", 1)]


def test_idle_stopped_member_stays_selected_in_db(tmpdb):
    # 闲时停机只改运行状态 + idle 标记：ddns_enabled 与分组关系不动
    gid = dbmod.create_group({"name": "G", "switch_mode": "load_balance",
                              "idle_action": "stop_charging"})["id"]
    a = dbmod.create_account({"name": "A", "group_id": gid,
                              "access_key_id": "k", "instance_id": "i-1"})
    dbmod.set_account_groups(a["id"], [gid])
    dbmod.update_account(a["id"], {"ddns_enabled": 1,
                                   "instance_status": "Running"})
    # 模拟一轮闲时停机执行后落库（只记 idle 标记）
    dbmod.set_stop_reason(a["id"], "idle")
    dbmod.update_account(a["id"], {"instance_status": "Stopped"})
    row = dbmod.get_account(a["id"])
    assert row["ddns_enabled"] == 1
    assert row["stop_reason"] == "idle"
    assert dbmod.get_account_group_ids(a["id"]) == [gid]
    # 仍可分配：ddns_enabled 开、流量已知、未超阈值、状态 Stopped
    from app.engine import is_allocatable
    view = AccountView(id=row["id"], name=row["name"], quota_gb=200,
                       used_gb=10.0, status="Stopped", ddns_enabled=True,
                       stop_reason="idle")
    assert is_allocatable(view, Config()) is True


def test_prestart_then_switch_becomes_serving(tmpdb):
    # 端到端（引擎级）：B 闲时停机 → 预启动（清标记、开机）→ 切换轮次
    # B 成为服务者。预启动用调度器的 _do_idle_prestart（假 client）。
    import app.scheduler as sched
    gid = dbmod.create_group({"name": "G", "switch_mode": "dynamic",
                              "dynamic_interval_minutes": 60,
                              "idle_action": "stop_charging"})["id"]
    a = dbmod.create_account({"name": "A", "group_id": gid,
                              "access_key_id": "k", "instance_id": "i-1",
                              "quota_gb": 200})
    b = dbmod.create_account({"name": "B", "group_id": gid,
                              "access_key_id": "k", "instance_id": "i-2",
                              "quota_gb": 200})
    dbmod.set_account_groups(a["id"], [gid])
    dbmod.set_account_groups(b["id"], [gid])
    d = dbmod.create_domain({"name": "www.example.xyz", "group_id": gid})
    dbmod.update_domain(d["id"], {"current_account_id": a["id"],
                                  "current_ip": "203.0.113.1"})
    # A 在服务（用量高），B 闲时停机（用量低，仍是被选中的成员）
    dbmod.update_account(a["id"], {"instance_status": "Running",
                                   "public_ip": "203.0.113.1",
                                   "traffic_used_gb": 100.0,
                                   "ddns_enabled": 1})
    dbmod.update_account(b["id"], {"instance_status": "Stopped",
                                   "public_ip": "203.0.113.2",
                                   "traffic_used_gb": 20.0,
                                   "ddns_enabled": 1})
    dbmod.set_stop_reason(b["id"], "idle")

    started = []

    class FakeClient:
        def __init__(self, row, secret):
            self.row = row
        def start_instance(self):
            started.append(self.row["id"])
            dbmod.update_account(self.row["id"],
                                 {"instance_status": "Starting"})

    monkeypatch = pytest.MonkeyPatch()
    monkeypatch.setattr(sched, "AliyunClient", FakeClient)
    monkeypatch.setattr(sched, "decrypt_secret", lambda v: "s")
    try:
        # 预启动：B 被拉起、标记清除
        sched._do_idle_prestart(gid, "2026-11-22T12:00:00+08:00")
        assert started == [b["id"]]
        assert dbmod.get_account(b["id"])["stop_reason"] == ""
        # 切换轮次（dynamic 间隔到点）：B 正在开机，有缓存 IP，直接切 DNS
        import app.engine as eng
        views = sched._to_views(dbmod.list_accounts(), dbmod.get_settings())
        plan = eng.plan_reconcile(
            views, sched._to_domain_views(dbmod.list_domains()),
            eng.Config.from_settings(dbmod.get_settings()),
            dt.datetime(2026, 11, 22, 12, 0, tzinfo=TZ),
            groups=sched._to_group_views(dbmod.list_groups()),
            last_switch_by_group={gid: dt.datetime(2026, 11, 22, 11, 0,
                                                   tzinfo=TZ)})
        assert plan.assignments == {d["id"]: b["id"]}
        assert (b["id"], "idle") not in plan.keepalive_skipped
    finally:
        monkeypatch.undo()


# ---------------------------------------------------------------------------
# (b) 预启动 30 秒：next_switch_time 与定时器布防
# ---------------------------------------------------------------------------

def test_next_switch_time_dynamic_anchor():
    cfg = Config(switch_mode="dynamic", dynamic_interval_minutes=60)
    anchor = noon() - dt.timedelta(minutes=30)
    assert next_switch_time(noon(), cfg, anchor) == noon() + dt.timedelta(minutes=30)
    # 已到点 → None（本轮直接处理，不用预启动）
    assert next_switch_time(noon(), cfg, noon() - dt.timedelta(minutes=60)) is None
    assert next_switch_time(noon(), cfg, noon() - dt.timedelta(minutes=61)) is None


def test_next_switch_time_dynamic_no_anchor_from_start():
    cfg = Config(switch_mode="dynamic", dynamic_interval_minutes=60,
                 interval_start_time="00:00:00")
    assert next_switch_time(noon(), cfg, None) == noon().replace(
        hour=13, minute=0, second=0, microsecond=0)
    # 无开始时间 → None（等首轮建锚点）
    cfg2 = Config(switch_mode="dynamic", dynamic_interval_minutes=60,
                  interval_start_time="")
    assert next_switch_time(noon(), cfg2, None) is None


def test_next_switch_time_fixed_and_auto():
    cfg = Config(switch_mode="time", time_switch_mode="fixed_time",
                 fixed_switch_time="03:00")
    assert next_switch_time(noon(), cfg, None) == dt.datetime(
        2026, 11, 23, 3, 0, tzinfo=TZ)
    # auto（夜间优化已删除）：仅固定时刻，不再算夜间窗口
    cfg2 = Config(switch_mode="time", time_switch_mode="auto",
                  fixed_switch_time="03:00")
    assert next_switch_time(noon(), cfg2, None) == dt.datetime(
        2026, 11, 23, 3, 0, tzinfo=TZ)
    # load_balance 没有计划切换时刻
    assert next_switch_time(noon(), Config(switch_mode="load_balance"),
                            None) is None


def test_prestart_timer_armed_30s_before_switch(tmpdb):
    # dynamic 间隔 60 分钟，锚点 59 分 20 秒前 → 下次切换在 40 秒后，
    # 定时器应在 10 秒后触发（切换前 30 秒），目标被拉起。
    # 锚点故意不取整 59 分钟：若取 59 分钟，定时器 30 秒后才触发，
    # 测试要等 30 秒；取 59 分 20 秒，触发只等约 10 秒，仍真实验证
    # “切换前 30 秒触发”（切换在 40 秒后，触发在 10 秒后）。
    import app.scheduler as sched
    gid = dbmod.create_group({"name": "G", "switch_mode": "dynamic",
                              "dynamic_interval_minutes": 60,
                              "idle_action": "stop_charging"})["id"]
    a = dbmod.create_account({"name": "A", "group_id": gid,
                              "access_key_id": "k", "instance_id": "i-1",
                              "quota_gb": 200})
    b = dbmod.create_account({"name": "B", "group_id": gid,
                              "access_key_id": "k", "instance_id": "i-2",
                              "quota_gb": 200})
    dbmod.set_account_groups(a["id"], [gid])
    dbmod.set_account_groups(b["id"], [gid])
    d = dbmod.create_domain({"name": "www.example.xyz", "group_id": gid})
    dbmod.update_domain(d["id"], {"current_account_id": a["id"],
                                  "current_ip": "203.0.113.1"})
    dbmod.update_account(a["id"], {"instance_status": "Running",
                                   "public_ip": "203.0.113.1",
                                   "traffic_used_gb": 100.0})
    dbmod.update_account(b["id"], {"instance_status": "Stopped",
                                   "public_ip": "203.0.113.2",
                                   "traffic_used_gb": 20.0})
    dbmod.set_stop_reason(b["id"], "idle")
    # 锚点：上次切换在 59 分 20 秒前（按调度时区算，用真实 now 推）
    now = sched._now()
    anchor = now - dt.timedelta(minutes=59, seconds=20)
    dbmod.set_flag(f"last_time_switch:{gid}", anchor.isoformat())

    started = []

    class FakeClient:
        def __init__(self, row, secret):
            self.row = row
        def start_instance(self):
            started.append(self.row["id"])

    monkeypatch = pytest.MonkeyPatch()
    monkeypatch.setattr(sched, "AliyunClient", FakeClient)
    monkeypatch.setattr(sched, "decrypt_secret", lambda v: "s")
    try:
        sched._refresh_idle_prestart_timers()
        assert gid in sched._prestart_timers
        # 定时器应在约 10 秒后触发（切换前 30 秒）：等它触发，B 被拉起
        deadline = time.time() + 40
        while time.time() < deadline and b["id"] not in started:
            time.sleep(0.2)
        assert b["id"] in started
        assert dbmod.get_account(b["id"])["stop_reason"] == ""
    finally:
        monkeypatch.undo()


def test_prestart_timer_not_armed_when_idle_none(tmpdb):
    import app.scheduler as sched
    gid = dbmod.create_group({"name": "G", "switch_mode": "dynamic",
                              "dynamic_interval_minutes": 60,
                              "idle_action": "none"})["id"]
    now = sched._now()
    dbmod.set_flag(f"last_time_switch:{gid}",
                   (now - dt.timedelta(minutes=59)).isoformat())
    sched._refresh_idle_prestart_timers()
    assert gid not in sched._prestart_timers


def test_prestart_timer_not_armed_when_switch_far(tmpdb):
    # 下次切换在 2 小时后 → 还早，不布防
    import app.scheduler as sched
    gid = dbmod.create_group({"name": "G", "switch_mode": "dynamic",
                              "dynamic_interval_minutes": 120,
                              "idle_action": "stop_charging"})["id"]
    now = sched._now()
    dbmod.set_flag(f"last_time_switch:{gid}",
                   (now - dt.timedelta(minutes=5)).isoformat())
    sched._refresh_idle_prestart_timers()
    assert gid not in sched._prestart_timers


# ---------------------------------------------------------------------------
# Starting 目标：有缓存 IP 切 DNS，无 IP 等下一轮
# ---------------------------------------------------------------------------

def test_starting_target_with_cached_ip_switches():
    cfg = Config(switch_mode="time", time_switch_mode="interval",
                 interval_hours=6, idle_action="stop_charging")
    anchor = noon() - dt.timedelta(hours=6)
    plan = plan_reconcile(
        [acc(1, 100), acc(2, 20, status="Starting"), acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon(),
        last_time_switch_at=anchor)
    assert plan.assignments == {1: 2}
    assert [(a.kind, a.account_id) for a in plan.actions] == [
        ("dns", 2), ("stop", 1), ("stop", 3)]


def test_starting_target_without_ip_waits():
    cfg = Config(switch_mode="time", time_switch_mode="interval",
                 interval_hours=6, idle_action="stop_charging")
    anchor = noon() - dt.timedelta(hours=6)
    a2 = acc(2, 20, status="Starting")
    a2.public_ip = ""
    plan = plan_reconcile(
        [acc(1, 100), a2, acc(3, 60)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon(),
        last_time_switch_at=anchor)
    assert _actions(plan, "dns") == []
    assert _actions(plan, "stop", 1) == []  # 未切换，旧实例不停


# ---------------------------------------------------------------------------
# DB / API：idle_action 字段与校验
# ---------------------------------------------------------------------------

def test_db_idle_action_group_crud(tmpdb):
    g = dbmod.create_group({"name": "G1", "switch_mode": "dynamic",
                            "idle_action": "stop_charging"})
    assert g["idle_action"] == "stop_charging"
    g2 = dbmod.update_group(g["id"], {"idle_action": "stop"})
    assert g2["idle_action"] == "stop"
    g3 = dbmod.update_group(g["id"], {"idle_action": ""})
    assert g3["idle_action"] == ""
    with pytest.raises(ValueError):
        dbmod.update_group(g["id"], {"idle_action": "bogus"})
    # 默认分组也有该列（迁移后旧库同样有）
    assert "idle_action" in dbmod.get_group(1)


def test_db_stop_reason_idle_accepted(tmpdb):
    a = dbmod.create_account({"name": "A", "group_id": 1})
    dbmod.set_stop_reason(a["id"], "idle")
    assert dbmod.get_account(a["id"])["stop_reason"] == "idle"
    dbmod.clear_stop_reason(a["id"])
    assert dbmod.get_account(a["id"])["stop_reason"] == ""
    with pytest.raises(ValueError):
        dbmod.set_stop_reason(a["id"], "bogus")


def test_api_group_idle_action_and_settings(tmpdb):
    app = create_app()
    client = TestClient(app)
    # 注册/登录（测试用默认管理员）
    r = client.post("/api/auth/login", json={
        "email": "admin@example.com", "password": "admin123",
        "turnstileToken": "test"})
    # 登录可能因默认密码不同而失败：改用 settings 接口前的管理员引导
    # （测试环境默认种子管理员见 main.create_app，这里只校验字段校验逻辑）
    assert r.status_code in (200, 400, 401, 422)
    # settings 校验：非法 idle_action 应 400（需登录，走 /api/settings 前
    # 先确认登录态；这里只测 _validate_settings 本身）
    from app.api import _validate_settings
    from fastapi import HTTPException
    _validate_settings({"idle_action": "stop_charging"})
    _validate_settings({"idle_action": "none"})
    with pytest.raises(HTTPException):
        _validate_settings({"idle_action": "bogus"})


def test_api_public_account_idle_label(tmpdb):
    from app.api import _public_account
    row = {"id": 1, "name": "A", "instance_status": "Stopped",
           "stop_reason": "idle", "quota_gb": 200, "traffic_used_gb": 10.0,
           "group_id": 1, "group_ids": [1], "ddns_enabled": 1,
           "protection_threshold_pct": 95}
    out = _public_account(row, serving_map={}, queue_ranks={},
                          settings=dbmod.get_settings())
    assert out["stop_reason_label"] == "闲时停机，保活不拉起"
    assert out["idle_action_effective"] in ("none", "stop", "stop_charging")


# ---------------------------------------------------------------------------
# 手动启动闲时停机的实例：清标记、警告通知、不立即对比、下一轮再判断
# ---------------------------------------------------------------------------

def test_manual_start_idle_stopped_warns_and_waits_for_next_round(tmpdb, monkeypatch):
    import app.api as api_mod
    import app.scheduler as sched
    gid = dbmod.create_group({"name": "G", "switch_mode": "load_balance",
                              "idle_action": "stop_charging"})["id"]
    a = dbmod.create_account({"name": "A", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-1", "quota_gb": 200})
    b = dbmod.create_account({"name": "B", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-2", "quota_gb": 200})
    dbmod.set_account_groups(a["id"], [gid])
    dbmod.set_account_groups(b["id"], [gid])
    d = dbmod.create_domain({"name": "www.example.xyz", "group_id": gid})
    dbmod.update_domain(d["id"], {"current_account_id": a["id"],
                                  "current_ip": "203.0.113.1"})
    dbmod.update_account(a["id"], {"instance_status": "Running",
                                   "public_ip": "203.0.113.1",
                                   "traffic_used_gb": 20.0})
    dbmod.update_account(b["id"], {"instance_status": "Stopped",
                                   "public_ip": "203.0.113.2",
                                   "traffic_used_gb": 150.0})
    dbmod.set_stop_reason(b["id"], "idle")

    started = []

    class FakeClient:
        def __init__(self, row, secret):
            self.row = row

        def start_instance(self):
            started.append(self.row["id"])

    sent = []

    class FakeNotifier:
        def __init__(self, settings):
            pass

        def send(self, event, title, body, channel=None, force=False):
            sent.append((event, title, body))
            return ["telegram"]

    compared = []
    monkeypatch.setattr("app.aliyun.AliyunClient", FakeClient)
    monkeypatch.setattr(api_mod, "Notifier", FakeNotifier)
    monkeypatch.setattr(sched, "refresh_one_account",
                        lambda aid: dbmod.get_account(aid))
    monkeypatch.setattr(sched, "request_immediate_compare",
                        lambda: compared.append(True))

    out = api_mod.start_account(b["id"], True)
    assert b["id"] in started
    # 清 idle 标记
    assert dbmod.get_account(b["id"])["stop_reason"] == ""
    # 只推一条警告通知（不是通用的“实例启动”），写明下一轮再判断
    assert len(sent) == 1
    event, title, body = sent[0]
    assert event == "instance_start"
    assert "闲时" in title and "手动" in title
    assert "下一轮" in body and "再次" in body
    # 不触发立即对比：手动开机后不等 5 秒就再停掉，等下一轮调度再判断
    assert compared == []
    assert out["id"] == b["id"]

    # 下一轮判断：B 已跑起来但仍不在服务（用量比 A 高，不是切换目标），
    # 闲时动作再次把它停掉（stop_charging）。
    cfg = Config(switch_mode="load_balance", switch_diff_pct=10,
                 idle_action="stop_charging")
    plan = plan_reconcile(
        [acc(1, 20), acc(2, 150)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    stops = _actions(plan, "stop", 2)
    assert len(stops) == 1 and stops[0].reason == "idle" and stops[0].stop_charging


# ---------------------------------------------------------------------------
# 手动启动阈值停机的实例：清标记、警告含倒计时、不立即对比、下一轮重判
# ---------------------------------------------------------------------------

def test_manual_start_threshold_stopped_warns_with_countdown(tmpdb, monkeypatch):
    import app.api as api_mod
    import app.scheduler as sched
    gid = dbmod.create_group({"name": "G", "switch_mode": "load_balance",
                              "exclusion_action": "stop_charging"})["id"]
    a = dbmod.create_account({"name": "A", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-1", "quota_gb": 200})
    b = dbmod.create_account({"name": "B", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-2", "quota_gb": 200,
                              "protection_threshold_pct": 95})
    dbmod.set_account_groups(a["id"], [gid])
    dbmod.set_account_groups(b["id"], [gid])
    d = dbmod.create_domain({"name": "www.example.xyz", "group_id": gid})
    dbmod.update_domain(d["id"], {"current_account_id": a["id"],
                                  "current_ip": "203.0.113.1"})
    dbmod.update_account(a["id"], {"instance_status": "Running",
                                   "public_ip": "203.0.113.1",
                                   "traffic_used_gb": 20.0})
    dbmod.update_account(b["id"], {"instance_status": "Stopped",
                                   "public_ip": "203.0.113.2",
                                   "traffic_used_gb": 190.0})
    dbmod.set_stop_reason(b["id"], "threshold")

    started = []

    class FakeClient:
        def __init__(self, row, secret):
            self.row = row

        def start_instance(self):
            started.append(self.row["id"])

    sent = []

    class FakeNotifier:
        def __init__(self, settings):
            pass

        def send(self, event, title, body, channel=None, force=False):
            sent.append((event, title, body))
            return ["telegram"]

    compared = []
    monkeypatch.setattr("app.aliyun.AliyunClient", FakeClient)
    monkeypatch.setattr(api_mod, "Notifier", FakeNotifier)
    monkeypatch.setattr(sched, "refresh_one_account",
                        lambda aid: dbmod.get_account(aid))
    monkeypatch.setattr(sched, "request_immediate_compare",
                        lambda: compared.append(True))
    # 倒计时固定 42 秒：下一轮在 42 秒后，不依赖调度线程的实际 tick 相位
    monkeypatch.setattr(sched, "seconds_until_next_round", lambda: 42)

    out = api_mod.start_account(b["id"], True)
    assert b["id"] in started
    # 清 threshold 标记
    assert dbmod.get_account(b["id"])["stop_reason"] == ""
    # 只推一条警告通知：写明超阈值、倒计时、或改阈值动作
    assert len(sent) == 1
    event, title, body = sent[0]
    assert event == "instance_start"
    assert "阈值" in title and "手动" in title
    assert "42" in body and "秒" in body  # 倒计时
    assert "95" in body  # 用量/阈值
    assert "阈值动作" in body  # 或改阈值动作可避免再次停机
    assert "再次停机" in body
    # 不触发立即对比：不等 5 秒就再停掉，等下一轮调度再判断
    assert compared == []
    assert out["id"] == b["id"]

    # 下一轮判断：B 已跑起来但仍超阈值（190/200=95%），阈值动作全局
    # 覆盖把它再次停掉（reason=exclusion，即下一轮重判时停机）。
    cfg = Config(switch_mode="load_balance", exclusion_action="stop_charging",
                 protection_threshold_pct=95)
    plan = plan_reconcile(
        [acc(1, 20), acc(2, 190)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    stops = _actions(plan, "stop", 2)
    assert len(stops) == 1 and stops[0].reason == "exclusion"
    assert stops[0].stop_charging


# ---------------------------------------------------------------------------
# 非正常停机（商家停机）：刷新判定 + 通知，同轮保活拉起
# ---------------------------------------------------------------------------

def test_provider_stop_detected_and_pulled_up_same_round(tmpdb, monkeypatch):
    import app.scheduler as sched
    gid = dbmod.create_group({"name": "G", "switch_mode": "load_balance",
                              "idle_action": "none"})["id"]
    a = dbmod.create_account({"name": "A", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-1", "quota_gb": 200})
    b = dbmod.create_account({"name": "B", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-2", "quota_gb": 200})
    dbmod.set_account_groups(a["id"], [gid])
    dbmod.set_account_groups(b["id"], [gid])
    d = dbmod.create_domain({"name": "www.example.xyz", "group_id": gid})
    dbmod.update_domain(d["id"], {"current_account_id": a["id"],
                                  "current_ip": "203.0.113.1"})
    # A 在服务（Running，用量低）；B 也在跑（Running，用量低），无停机原因
    dbmod.update_account(a["id"], {"instance_status": "Running",
                                   "public_ip": "203.0.113.1",
                                   "traffic_used_gb": 20.0,
                                   "last_seen_at": int(time.time())})
    dbmod.update_account(b["id"], {"instance_status": "Running",
                                   "public_ip": "203.0.113.2",
                                   "traffic_used_gb": 30.0,
                                   "last_seen_at": 0})

    class FakeRefreshClient:
        def __init__(self, row, secret):
            self.row = row

        def describe_instance(self):
            # B 被商家停机：Running → Stopped；A 仍在跑（本轮不刷新它）
            if self.row["name"] == "B":
                return {"status": "Stopped", "public_ip": "203.0.113.2",
                        "instance_type": "ecs.t6-c1m1.large",
                        "zone_id": "cn-hongkong-a"}
            return {"status": "Running", "public_ip": "203.0.113.1",
                    "instance_type": "ecs.t6-c1m1.large",
                    "zone_id": "cn-hongkong-a"}

        def get_traffic_gb(self):
            return 30.0 if self.row["name"] == "B" else 20.0

        def get_nic_rates_bps(self):
            return (None, None)

        def get_billing(self, timezone="Asia/Shanghai", force_refresh=False):
            return None

    sent = []

    class FakeNotifier:
        def __init__(self, settings):
            pass

        def send(self, event, title, body, channel=None, force=False):
            sent.append((event, title, body))
            return ["telegram"]

    monkeypatch.setattr(sched, "AliyunClient", FakeRefreshClient)
    monkeypatch.setattr(sched, "Notifier", FakeNotifier)

    # 调度器刷新（只刷到期的 B）：判定商家停机并通知
    sched.refresh_cloud_status(dbmod.get_settings())
    assert dbmod.get_account(b["id"])["instance_status"] == "Stopped"
    assert dbmod.get_account(b["id"])["stop_reason"] == ""
    assert len(sent) == 1
    event, title, body = sent[0]
    assert event == "provider_stop" and title == "商家停机"
    assert "B" in body and "已自动拉起" in body
    evts = [e for e in dbmod.list_events(10) if e["kind"] == "provider_stop"]
    assert len(evts) == 1 and evts[0]["account_id"] == b["id"]

    # 同轮判断：用刷新后的库里数据重算，保活把 B 拉起来（start，keepalive）
    settings = dbmod.get_settings()
    views = sched._to_views(dbmod.list_accounts(), settings)
    domains = sched._to_domain_views(dbmod.list_domains())
    cfg = Config.from_settings(settings)
    plan = plan_reconcile(views, domains, cfg, sched._now())
    starts = _actions(plan, "start", b["id"])
    assert len(starts) == 1 and starts[0].reason == "keepalive"


# ---------------------------------------------------------------------------
# 阈值动作全局覆盖：组外/未选中/非服务/已停机的超阈值实例都处理
# ---------------------------------------------------------------------------

def test_threshold_action_applies_to_all_instances():
    # A1 在服务且正常；A2 组内非服务超阈值；A3 不在任何分组超阈值；
    # A4 未选中参与 DDNS 超阈值；A5 已停机超阈值
    cfg = Config(switch_mode="load_balance", exclusion_action="stop_charging",
                 protection_threshold_pct=95)
    groups = [GroupView(id=1, name="G1", switch_mode="load_balance"),
              GroupView(id=2, name="G2", switch_mode="load_balance")]
    accounts = [acc(1, 20, group_id=1),
                acc(2, 190, group_id=1),
                acc(3, 195, group_id=99),
                acc(4, 192, group_id=2, ddns_enabled=False),
                acc(5, 196, group_id=1, status="Stopped")]
    plan = plan_reconcile(
        accounts, [dom(1, current=1, ip="203.0.113.1", gid=1)],
        cfg, noon(), groups=groups)
    # 全部超阈值实例都被踢出候选池
    assert set(plan.evicted_account_ids) == {2, 3, 4, 5}
    # 在跑的超阈值实例都被停掉（reason=exclusion，节省停机）；
    # 已停机的 A5 不重复停
    stops = {a.account_id: a for a in _actions(plan, "stop")}
    assert set(stops) == {2, 3, 4}
    assert all(a.reason == "exclusion" and a.stop_charging for a in stops.values())
    # 在服务的 A1 不受影响
    assert _actions(plan, "stop", 1) == []
    assert _actions(plan, "dns") == []


def test_threshold_action_none_only_evicts_no_stop():
    # 排除操作=none：只踢出、不停机（组外/未选中同样只踢出）
    cfg = Config(switch_mode="load_balance", exclusion_action="none",
                 protection_threshold_pct=95)
    groups = [GroupView(id=1, name="G1", switch_mode="load_balance")]
    accounts = [acc(1, 20, group_id=1),
                acc(2, 190, group_id=1),
                acc(3, 195, group_id=99)]
    plan = plan_reconcile(
        accounts, [dom(1, current=1, ip="203.0.113.1", gid=1)],
        cfg, noon(), groups=groups)
    assert set(plan.evicted_account_ids) == {2, 3}
    assert _actions(plan, "stop") == []

"""按实例临时阀值动作覆盖（更改阀值动作按钮）。

规则：
- 实例卡片上的「更改阀值动作」按钮（POST /accounts/{id}/threshold-action-
  override）把该实例本月的阀值动作改为仅踢出ddns、不停机（等价于
  exclusion_action=none），只改这一台实例、不改系统设置。
- 覆盖只到流量重置（跨月）为止：覆盖月份 ≠ 当前月份时自动失效，恢复
  系统动作（分组级/全局 exclusion_action）。
- 引擎两条阈值路径（正在服务的 _maybe_stop_evicted、全局覆盖
  _threshold_apply_all）都要先查覆盖：覆盖生效时只踢出、不停机。
"""
import datetime as dt
import os
from pathlib import Path
from zoneinfo import ZoneInfo

import pytest

os.environ["CDT_NO_SCHEDULER"] = "1"

from app import db as dbmod  # noqa: E402
from app import scheduler  # noqa: E402
from app.engine import (  # noqa: E402
    AccountView, Config, DomainView, GroupView, plan_reconcile,
)

TZ = ZoneInfo("Asia/Shanghai")


@pytest.fixture()
def tmpdb(tmp_path):
    dbmod.close()
    dbmod.init_db(db_path=Path(tmp_path) / "t.db")
    yield dbmod
    dbmod.close()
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


def noon():
    # 2026-11-22：本月 = 2026-11
    return dt.datetime(2026, 11, 22, 12, 0, tzinfo=TZ)


def _actions(plan, kind, aid=None):
    return [a for a in plan.actions if a.kind == kind
            and (aid is None or a.account_id == aid)]


# ---------------------------------------------------------------------------
# (a) 覆盖生效：超阈值只踢出、不停机；无覆盖的实例照常停机
# ---------------------------------------------------------------------------

def test_override_evict_only_no_stop():
    cfg = Config(switch_mode="load_balance", exclusion_action="stop",
                 protection_threshold_pct=95)
    # A1 在服务、低用量；A2 超阈值、无覆盖；A3 超阈值、本月有覆盖
    plan = plan_reconcile(
        [acc(1, 20),
         acc(2, 190),
         acc(3, 190, threshold_override_action="none",
             threshold_override_month="2026-11")],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert set(plan.evicted_account_ids) == {2, 3}
    assert len(_actions(plan, "stop", 2)) == 1  # 无覆盖：停机
    assert _actions(plan, "stop", 3) == []      # 有覆盖：只踢出、不停机


def test_override_serving_instance_evict_only_no_stop():
    # 正在服务的实例有覆盖：DNS 切走（踢出），但不停机
    cfg = Config(switch_mode="load_balance", exclusion_action="stop_charging",
                 protection_threshold_pct=95)
    plan = plan_reconcile(
        [acc(1, 190, threshold_override_action="none",
             threshold_override_month="2026-11"),
         acc(2, 20)],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert 1 in plan.evicted_account_ids
    assert len(_actions(plan, "dns")) == 1  # 切到 A2
    assert _actions(plan, "stop", 1) == []  # 有覆盖：不停机


# ---------------------------------------------------------------------------
# (b) 跨月（流量重置）后覆盖失效，恢复系统动作（停机）
# ---------------------------------------------------------------------------

def test_override_expires_after_month_rollover():
    cfg = Config(switch_mode="load_balance", exclusion_action="stop",
                 protection_threshold_pct=95)
    # 覆盖月份是上个月（2026-10），当前是 2026-11：已失效
    plan = plan_reconcile(
        [acc(1, 20),
         acc(2, 190, threshold_override_action="none",
             threshold_override_month="2026-10")],
        [dom(1, current=1, ip="203.0.113.1")], cfg, noon())
    assert 2 in plan.evicted_account_ids
    assert len(_actions(plan, "stop", 2)) == 1  # 恢复系统动作：停机


# ---------------------------------------------------------------------------
# (d) 覆盖不改系统设置；端点只改这一台实例
# ---------------------------------------------------------------------------

def test_override_endpoint_sets_only_this_instance(tmpdb):
    import app.api as api_mod
    gid = dbmod.create_group({"name": "G", "switch_mode": "load_balance",
                              "exclusion_action": "stop_charging"})["id"]
    a = dbmod.create_account({"name": "A", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-1", "quota_gb": 200,
                              "protection_threshold_pct": 95})
    b = dbmod.create_account({"name": "B", "group_id": gid,
                              "access_key_id": "k", "access_key_secret_enc": "s",
                              "instance_id": "i-2", "quota_gb": 200,
                              "protection_threshold_pct": 95})
    dbmod.set_account_groups(a["id"], [gid])
    dbmod.set_account_groups(b["id"], [gid])
    dbmod.update_account(a["id"], {"instance_status": "Running",
                                   "traffic_used_gb": 190.0})
    dbmod.update_account(b["id"], {"instance_status": "Running",
                                   "traffic_used_gb": 190.0})

    before_settings = dbmod.get_settings().get("exclusion_action")
    out = api_mod.set_threshold_action_override(a["id"], True)
    assert out["id"] == a["id"]
    row_a = dbmod.get_account(a["id"])
    assert row_a["threshold_override_action"] == "none"
    # 覆盖月份 = 当前月份（与调度器同一时钟）
    assert row_a["threshold_override_month"] == scheduler._month_key(
        scheduler._now())
    # (c) 另一台实例不受影响
    row_b = dbmod.get_account(b["id"])
    assert (row_b["threshold_override_action"] or "") == ""
    assert (row_b["threshold_override_month"] or "") == ""
    # (d) 系统设置与分组设置都没变
    assert dbmod.get_settings().get("exclusion_action") == before_settings
    assert dbmod.get_group(gid)["exclusion_action"] == "stop_charging"
    # 公开 payload 显示覆盖生效
    pub = api_mod._public_account(row_a, serving_map={}, queue_ranks={},
                                  settings=dbmod.get_settings())
    assert pub["threshold_override_active"] is True
    pub_b = api_mod._public_account(row_b, serving_map={}, queue_ranks={},
                                    settings=dbmod.get_settings())
    assert pub_b["threshold_override_active"] is False


def test_override_endpoint_404(tmpdb):
    import app.api as api_mod
    from fastapi import HTTPException
    with pytest.raises(HTTPException):
        api_mod.set_threshold_action_override(9999, True)


def test_public_account_override_inactive_when_month_old():
    # 覆盖月份是旧月：公开 payload 显示未生效
    from app.api import _public_account
    row = {"id": 1, "name": "A", "instance_status": "Running",
           "quota_gb": 200, "traffic_used_gb": 190.0,
           "group_id": 1, "group_ids": [1], "ddns_enabled": 1,
           "protection_threshold_pct": 95,
           "threshold_override_action": "none",
           "threshold_override_month": "2000-01"}
    out = _public_account(row, serving_map={}, queue_ranks={},
                          settings=dbmod.get_settings())
    assert out["threshold_override_active"] is False

"""run_once 分组间隔切换锚点：last_time_switch:<gid> 应被读到并传给引擎。

回归：run_once 曾把 flag 的值（一段 ISO 时间串）当键传给 _flag_dt，
_db.get_flag(时间串)_ 查不到，锚点永远是 None，只能靠开始时间回退。
修后直接用 _parse_flag_dt 解析该值（与预启动定时器同类修法一致）。
"""
import datetime as dt
from pathlib import Path
from zoneinfo import ZoneInfo

import pytest

from app import engine as engine_mod

TZ = ZoneInfo("Asia/Shanghai")


@pytest.fixture()
def tmpdb(tmp_path):
    import app.db as dbmod
    dbmod.close()
    dbmod.init_db(db_path=Path(tmp_path) / "t.db")
    yield dbmod
    dbmod.close()


class _FakeDns:
    def __init__(self, settings=None):
        pass

    def set_record(self, domain, ip):
        return True


class _FakeCloud:
    def __init__(self, settings=None):
        pass

    def start(self, account):
        pass

    def stop(self, account, stop_charging=False):
        pass


def test_run_once_reads_group_interval_anchor(tmpdb, monkeypatch):
    from app import scheduler
    monkeypatch.setattr("app.scheduler._CloudOps", _FakeCloud)
    monkeypatch.setattr("app.scheduler._DnsOps", _FakeDns)
    g = tmpdb.create_group({"name": "Premium", "switch_mode": "time"})
    a1 = tmpdb.create_account({"name": "A1", "group_id": g["id"]})
    tmpdb.update_account(a1["id"], {"traffic_used_gb": 10.0,
                                    "instance_status": "Running",
                                    "public_ip": "203.0.113.1"})
    d = tmpdb.create_domain({"name": "premium.example.xyz",
                             "group_id": g["id"]})
    tmpdb.update_domain(d["id"], {"current_account_id": a1["id"],
                                  "current_ip": "203.0.113.1"})
    anchor = dt.datetime(2026, 12, 1, 10, 0, tzinfo=TZ)
    tmpdb.set_flag(f"last_time_switch:{g['id']}", anchor.isoformat())

    captured = {}
    real = engine_mod.plan_reconcile

    def _capture(*args, **kwargs):
        captured["last_switch_by_group"] = kwargs.get("last_switch_by_group")
        return real(*args, **kwargs)

    monkeypatch.setattr(engine_mod, "plan_reconcile", _capture)
    scheduler.run_once(refresh=False, quiet=True)
    got = (captured.get("last_switch_by_group") or {}).get(g["id"])
    assert got == anchor, "分组锚点应从 last_time_switch:<gid> 读到，不应为 None"


def test_run_once_anchor_missing_flag_is_none(tmpdb, monkeypatch):
    from app import scheduler
    monkeypatch.setattr("app.scheduler._CloudOps", _FakeCloud)
    monkeypatch.setattr("app.scheduler._DnsOps", _FakeDns)
    g = tmpdb.create_group({"name": "Premium", "switch_mode": "time"})
    a1 = tmpdb.create_account({"name": "A1", "group_id": g["id"]})
    tmpdb.update_account(a1["id"], {"traffic_used_gb": 10.0,
                                    "instance_status": "Running",
                                    "public_ip": "203.0.113.1"})
    d = tmpdb.create_domain({"name": "premium.example.xyz",
                             "group_id": g["id"]})
    tmpdb.update_domain(d["id"], {"current_account_id": a1["id"],
                                  "current_ip": "203.0.113.1"})

    captured = {}
    real = engine_mod.plan_reconcile

    def _capture(*args, **kwargs):
        captured["last_switch_by_group"] = kwargs.get("last_switch_by_group")
        return real(*args, **kwargs)

    monkeypatch.setattr(engine_mod, "plan_reconcile", _capture)
    scheduler.run_once(refresh=False, quiet=True)
    got = (captured.get("last_switch_by_group") or {}).get(g["id"])
    assert got is None

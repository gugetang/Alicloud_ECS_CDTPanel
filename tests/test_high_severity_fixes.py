"""高危修复 H1–H4 的回归测试。

H1：非法 fixed_switch_time 不应入库、不应让调度崩溃；
H2：DNS 同步失败不应落库为“已切换”，下轮应继续重试；
H3：损坏的 master.key 先用 master.key.bak 自动恢复；备份也没有时
生成新密钥继续启动，旧的加密 AK 标记失效、可重新录入，不再拒绝
启动；备份恢复先写密钥、失败回滚。
H4 是部署配置（保留 docker.sock 与在线更新、镜像固定到 v2.9.2），
无代码可测，由 release 核查覆盖（最新正式 release v2.9.2，见 PR 描述）。
"""
import base64
import os
import tempfile
from pathlib import Path

import pytest

tmp = tempfile.mkdtemp()
os.environ["CDT_DATA_DIR"] = tmp
os.environ["CDT_NO_SCHEDULER"] = "1"

from app import db as dbmod  # noqa: E402
from app.api import _validate_settings  # noqa: E402
from app.ddns import DDNSResult  # noqa: E402
from app.engine import _parse_hhmm  # noqa: E402
from fastapi import HTTPException  # noqa: E402


@pytest.fixture()
def tmpdb(tmp_path):
    dbmod.close()
    dbmod.init_db(db_path=Path(tmp_path) / "t.db")
    yield dbmod
    dbmod.close()


# ---------------------------------------------------------------------------
# H1
# ---------------------------------------------------------------------------

def test_parse_hhmm_invalid_falls_back_to_midnight():
    assert _parse_hhmm("03:00") == (3, 0)
    assert _parse_hhmm("23:59") == (23, 59)
    assert _parse_hhmm("") == (0, 0)
    assert _parse_hhmm(None) == (0, 0)
    # 旧写法对这些值抛 ValueError，整轮调度崩掉
    assert _parse_hhmm("25:99") == (0, 0)
    assert _parse_hhmm("garbage") == (0, 0)
    assert _parse_hhmm("03:00:00") == (0, 0)


def test_norm_fixed_switch_time():
    assert dbmod.norm_fixed_switch_time("03:00") == "03:00"
    assert dbmod.norm_fixed_switch_time(" 03:00 ") == "03:00"
    assert dbmod.norm_fixed_switch_time("") == ""
    assert dbmod.norm_fixed_switch_time(None) is None
    for bad in ("25:99", "garbage", "None", "03:00:00", "3:00"):
        with pytest.raises(ValueError):
            dbmod.norm_fixed_switch_time(bad)


def test_validate_settings_rejects_bad_fixed_switch_time():
    _validate_settings({"fixed_switch_time": ""})
    _validate_settings({"fixed_switch_time": "03:00"})
    # 旧 bug：PUT /settings 传 null 会被 str() 成 "None" 入库；
    # 现在 "None" 字符串本身也被校验拒绝
    with pytest.raises(HTTPException):
        _validate_settings({"fixed_switch_time": "None"})
    with pytest.raises(HTTPException):
        _validate_settings({"fixed_switch_time": "25:99"})


def test_create_group_rejects_invalid_fixed_switch_time(tmpdb):
    with pytest.raises(ValueError):
        tmpdb.create_group({"name": "G-bad", "fixed_switch_time": "25:99"})
    assert "G-bad" not in [g["name"] for g in tmpdb.list_groups()]


def test_update_group_rejects_invalid_fixed_switch_time(tmpdb):
    g = tmpdb.create_group({"name": "G-ok", "fixed_switch_time": "03:00"})
    with pytest.raises(ValueError):
        tmpdb.update_group(g["id"], {"fixed_switch_time": "garbage"})
    assert tmpdb.get_group(g["id"])["fixed_switch_time"] == "03:00"


def test_backup_restore_rejects_invalid_fixed_switch_time(tmpdb):
    from app import backup

    g = tmpdb.create_group({"name": "Keep-Me"})
    bad_settings = {"version": 1, "settings": {"fixed_switch_time": "25:99"},
                    "flags": {}}
    with pytest.raises(ValueError):
        backup.restore_backup(bad_settings)
    # 校验在写库之前：原有分组还在，什么都没被替换
    assert tmpdb.get_group(g["id"]) is not None
    bad_groups = {"version": 1, "settings": {},
                  "flags": {},
                  "groups": [{"id": 9, "name": "G9",
                              "fixed_switch_time": "garbage"}]}
    with pytest.raises(ValueError):
        backup.restore_backup(bad_groups)
    assert tmpdb.get_group(g["id"]) is not None
    assert tmpdb.get_group(9) is None


# ---------------------------------------------------------------------------
# H2
# ---------------------------------------------------------------------------

class _FakeCloud:
    def __init__(self, settings=None):
        pass

    def start(self, account):
        pass

    def stop(self, account, stop_charging=False):
        pass


class _FailingDns:
    def __init__(self, settings=None):
        pass

    def set_record(self, domain, ip):
        raise RuntimeError("dns failed for test")


class _OkDns:
    def __init__(self, settings=None):
        pass

    def set_record(self, domain, ip):
        return True


def _two_account_setup(tmpdb):
    g = tmpdb.create_group({"name": "Premium", "switch_mode": "load_balance"})
    a1 = tmpdb.create_account({"name": "A1", "group_id": g["id"]})
    tmpdb.update_account(a1["id"], {"traffic_used_gb": 190.0,
                                    "instance_status": "Running",
                                    "public_ip": "203.0.113.1"})
    a2 = tmpdb.create_account({"name": "A2", "group_id": g["id"]})
    tmpdb.update_account(a2["id"], {"traffic_used_gb": 20.0,
                                    "instance_status": "Running",
                                    "public_ip": "203.0.113.2"})
    d = tmpdb.create_domain({"name": "premium.example.xyz",
                             "group_id": g["id"]})
    tmpdb.update_domain(d["id"], {"current_account_id": a1["id"],
                                  "current_ip": "203.0.113.1"})
    return g, a1, a2, d


def test_dns_set_record_raises_on_failure(tmpdb, monkeypatch):
    from app import scheduler
    from app.engine import DomainView

    monkeypatch.setattr(scheduler.db, "add_event", lambda *a, **k: None)
    dom = DomainView(id=1, name="www.example.xyz")
    # 无 Token：旧写法返回 False，调用方分不清失败与“本来就对”
    with pytest.raises(RuntimeError):
        scheduler._DnsOps({}).set_record(dom, "203.0.113.2")
    # 同步失败：旧写法同样返回 False
    ops = scheduler._DnsOps({"cloudflare_token": "x"})
    monkeypatch.setattr(
        ops.cf, "sync",
        lambda *a, **k: DDNSResult(status="failed", detail="boom"))
    with pytest.raises(RuntimeError):
        ops.set_record(dom, "203.0.113.2")
    # 本来就对：仍返回 False，不抛错
    monkeypatch.setattr(
        ops.cf, "sync",
        lambda *a, **k: DDNSResult(status="unchanged"))
    assert ops.set_record(dom, "203.0.113.2") is False
    # 真改了：返回 True
    monkeypatch.setattr(
        ops.cf, "sync",
        lambda *a, **k: DDNSResult(status="synced", changed=True,
                                   zone_id="z", record_id="r"))
    assert ops.set_record(dom, "203.0.113.2") is True


def test_run_once_skips_dns_failed_domain(tmpdb, monkeypatch):
    from app import scheduler

    monkeypatch.setattr("app.scheduler._CloudOps", _FakeCloud)
    monkeypatch.setattr("app.scheduler._DnsOps", _FailingDns)
    _, a1, a2, d = _two_account_setup(tmpdb)
    scheduler.run_once(refresh=False, quiet=True)
    row = tmpdb.get_domain(d["id"])
    # DNS 失败：域名仍指向旧实例，下轮继续重试，不写成“已切到 A2”
    assert row["current_account_id"] == a1["id"]
    assert row["current_ip"] == "203.0.113.1"


def test_run_once_updates_domain_when_dns_succeeds(tmpdb, monkeypatch):
    from app import scheduler

    monkeypatch.setattr("app.scheduler._CloudOps", _FakeCloud)
    monkeypatch.setattr("app.scheduler._DnsOps", _OkDns)
    _, a1, a2, d = _two_account_setup(tmpdb)
    scheduler.run_once(refresh=False, quiet=True)
    row = tmpdb.get_domain(d["id"])
    assert row["current_account_id"] == a2["id"]
    assert row["current_ip"] == "203.0.113.2"


# ---------------------------------------------------------------------------
# H3（用户决定：自动备份恢复 + 无备份重建启动，两种都保留）
# ---------------------------------------------------------------------------

def test_get_master_key_restores_from_backup_when_corrupt(monkeypatch, tmp_path):
    from app import security

    security.reset_master_key_status()
    key_path = tmp_path / "master.key"
    good_key = os.urandom(32)
    key_path.write_bytes(good_key)
    monkeypatch.setattr(security.settings, "MASTER_KEY_PATH", key_path)
    monkeypatch.setattr(security.settings, "ensure_dirs", lambda: None)
    # 第一次读到有效密钥：自动同步备份
    assert security.get_master_key() == good_key
    backup_path = tmp_path / "master.key.bak"
    assert backup_path.read_bytes() == good_key
    import stat as _stat
    assert _stat.S_IMODE(backup_path.stat().st_mode) == 0o600
    # 主文件损坏：用备份恢复，正常启动，不抛错
    key_path.write_bytes(b"short")
    assert security.get_master_key() == good_key
    assert key_path.read_bytes() == good_key
    assert len(list(tmp_path.glob("master.key.corrupt-*"))) == 1
    assert security.get_master_key_status()["status"] == "restored_from_backup"


def test_get_master_key_regenerates_and_starts_when_no_backup(monkeypatch, tmp_path):
    from app import security
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM

    security.reset_master_key_status()
    key_path = tmp_path / "master.key"
    monkeypatch.setattr(security.settings, "MASTER_KEY_PATH", key_path)
    monkeypatch.setattr(security.settings, "ensure_dirs", lambda: None)
    # 用旧密钥直接造一个密文（不经过 encrypt_secret，避免顺手写出备份）
    old_key = os.urandom(32)
    nonce = os.urandom(12)
    ct = AESGCM(old_key).encrypt(nonce, b"old-secret", None)
    enc = "aesgcm$" + base64.b64encode(nonce + ct).decode()
    # 主文件损坏且无备份：不拒绝启动，生成新密钥
    key_path.write_bytes(b"short")
    new_key = security.get_master_key()
    assert len(new_key) == 32
    assert key_path.read_bytes() == new_key
    assert len(list(tmp_path.glob("master.key.corrupt-*"))) == 1
    assert security.get_master_key_status()["status"] == "regenerated"
    # 旧密文解不开，明确标记需重新录入；重新录入后能正常加解密
    assert security.secret_needs_reentry(enc) is True
    assert security.decrypt_secret(enc) == ""
    assert security.decrypt_secret(security.encrypt_secret("new-secret")) == "new-secret"


def test_get_master_key_missing_main_restores_from_backup(monkeypatch, tmp_path):
    from app import security

    security.reset_master_key_status()
    key_path = tmp_path / "master.key"
    good_key = os.urandom(32)
    (tmp_path / "master.key.bak").write_bytes(good_key)
    monkeypatch.setattr(security.settings, "MASTER_KEY_PATH", key_path)
    monkeypatch.setattr(security.settings, "ensure_dirs", lambda: None)
    # 主文件缺失（误删/数据目录重建），备份有效：用备份恢复，不生成新密钥
    assert security.get_master_key() == good_key
    assert key_path.read_bytes() == good_key
    assert security.get_master_key_status()["status"] == "restored_from_backup"


def test_secret_needs_reentry_only_for_undecryptable(monkeypatch, tmp_path):
    from app import security
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM

    security.reset_master_key_status()
    key_path = tmp_path / "master.key"
    monkeypatch.setattr(security.settings, "MASTER_KEY_PATH", key_path)
    monkeypatch.setattr(security.settings, "ensure_dirs", lambda: None)
    assert security.secret_needs_reentry("") is False
    assert security.secret_needs_reentry("plain-secret") is False
    enc = security.encrypt_secret("s3cr3t")
    assert security.secret_needs_reentry(enc) is False
    # 另一把密钥加密的密文：解不开，标记失效
    other_key = os.urandom(32)
    nonce = os.urandom(12)
    ct = AESGCM(other_key).encrypt(nonce, b"x", None)
    other_enc = "aesgcm$" + base64.b64encode(nonce + ct).decode()
    assert security.secret_needs_reentry(other_enc) is True


def test_get_master_key_creates_new_key_with_0600(monkeypatch, tmp_path):
    import stat

    from app import security

    security.reset_master_key_status()
    key_path = tmp_path / "master.key"
    monkeypatch.setattr(security.settings, "MASTER_KEY_PATH", key_path)
    monkeypatch.setattr(security.settings, "ensure_dirs", lambda: None)
    key = security.get_master_key()
    assert len(key) == 32
    assert key_path.read_bytes() == key
    assert stat.S_IMODE(key_path.stat().st_mode) == 0o600
    # 新密钥创建时同步写出备份（0600），与主密钥同一把
    backup_path = tmp_path / "master.key.bak"
    assert backup_path.read_bytes() == key
    assert stat.S_IMODE(backup_path.stat().st_mode) == 0o600
    # 第二次读到同一把，不会重新生成
    assert security.get_master_key() == key


def test_backup_restore_db_failure_restores_old_key(tmpdb, tmp_path, monkeypatch):
    import base64 as _b64

    from app import backup

    key_path = tmp_path / "master.key"
    old_key = os.urandom(32)
    key_path.write_bytes(old_key)
    monkeypatch.setattr(backup.cfg, "MASTER_KEY_PATH", key_path)
    monkeypatch.setattr("app.security.settings.ensure_dirs", lambda: None)
    new_key = os.urandom(32)
    # groups.switch_mode 有 CHECK 约束：非法值会让 DB 事务失败
    data = {"version": 1, "settings": {}, "flags": {},
            "master_key_b64": _b64.b64encode(new_key).decode(),
            "groups": [{"id": 1, "name": "G", "switch_mode": "bogus"}]}
    with pytest.raises(Exception):
        backup.restore_backup(data)
    # DB 事务回滚了，主密钥也还原了：不是新密钥
    assert key_path.read_bytes() == old_key


def test_backup_restore_writes_key_before_commit(tmpdb, tmp_path, monkeypatch):
    import base64 as _b64

    from app import backup

    key_path = tmp_path / "master.key"
    monkeypatch.setattr(backup.cfg, "MASTER_KEY_PATH", key_path)
    monkeypatch.setattr("app.security.settings.ensure_dirs", lambda: None)
    new_key = os.urandom(32)
    data = {"version": 1, "settings": {}, "flags": {},
            "master_key_b64": _b64.b64encode(new_key).decode()}
    counts = backup.restore_backup(data)
    assert counts["settings"] == 0
    assert key_path.read_bytes() == new_key

"""流量来源（traffic_source）+ 网卡实时流量（月累计）。

只用 tmpdb 隔离库 + monkeypatch 假客户端，不碰真实阿里云接口。
"""
import json
from pathlib import Path

import pytest
from fastapi.testclient import TestClient


@pytest.fixture()
def tmpdb(tmp_path):
    import app.db as dbmod
    dbmod.close()
    dbmod.init_db(db_path=Path(tmp_path) / "t.db")
    yield dbmod
    dbmod.close()


@pytest.fixture()
def client(tmp_path, monkeypatch):
    import app.api as apimod
    import app.db as dbmod
    dbmod.close()
    dbmod.init_db(db_path=Path(tmp_path) / "t.db")
    monkeypatch.setattr(apimod, "DATA_DIR", Path(tmp_path))
    from app.main import create_app
    yield TestClient(create_app())
    dbmod.close()


def test_default_traffic_source_is_cdt(tmpdb):
    assert tmpdb.get_settings()["traffic_source"] == "cdt"


def test_traffic_source_normalized():
    import app.scheduler as sched
    assert sched._traffic_source({}) == "cdt"
    assert sched._traffic_source({"traffic_source": "nic"}) == "nic"
    assert sched._traffic_source({"traffic_source": "CDT"}) == "cdt"
    assert sched._traffic_source({"traffic_source": "bogus"}) == "cdt"
    assert sched._traffic_source({"traffic_source": ""}) == "cdt"


def test_put_settings_rejects_bad_traffic_source(client):
    r = client.put("/api/settings", json={"traffic_source": "bogus"})
    assert r.status_code == 400
    r = client.put("/api/settings", json={"traffic_source": "nic"})
    assert r.status_code == 200
    assert r.json()["traffic_source"] == "nic"
    r = client.put("/api/settings", json={"traffic_source": "cdt"})
    assert r.status_code == 200
    assert r.json()["traffic_source"] == "cdt"


def _mk_client():
    from app.aliyun import AliyunClient
    return AliyunClient({"access_key_id": "x", "region": "cn-hongkong",
                         "instance_id": "i-nic123"}, "y")


def test_nic_rates_parse_latest_datapoint(monkeypatch):
    # Datapoints 是 JSON 字符串；取时间戳最新的一个点；只读出方向。
    c = _mk_client()
    payload = {"Datapoints": json.dumps([
        {"timestamp": 1000, "InternetOutRate": 1000.0},
        {"timestamp": 2000, "InternetOutRate": 8000000.0},
    ])}
    monkeypatch.setattr(c, "_common",
                        lambda *a, **k: json.dumps(payload))
    assert c.get_nic_out_rate_bps() == 8000000.0


def test_nic_rates_falls_back_to_average_key(monkeypatch):
    # 有的返回里值在 Average 键下，不在指标名键下。
    c = _mk_client()
    payload = {"Datapoints": json.dumps([
        {"timestamp": 1000, "Average": 1234.0},
    ])}
    monkeypatch.setattr(c, "_common",
                        lambda *a, **k: json.dumps(payload))
    assert c.get_nic_out_rate_bps() == 1234.0


def test_nic_rates_swas_returns_none():
    from app.aliyun import AliyunClient
    c = AliyunClient({"access_key_id": "x", "region": "cn-hongkong",
                      "instance_id": "3eeeb2fb03b743c78617168126bf6c6f"},
                     "y")
    assert c.get_nic_out_rate_bps() is None


def test_nic_rates_failure_returns_none(monkeypatch):
    # 云监控失败（无权限/网络错）：返回 None，不抛错。
    c = _mk_client()

    def _fail(*a, **k):
        raise Exception("HTTP Status: 403 Forbidden")

    monkeypatch.setattr(c, "_common", _fail)
    assert c.get_nic_out_rate_bps() is None


def test_nic_rates_uses_cms_endpoint(monkeypatch):
    # 出方向单值方法只调一次 InternetOutRate。
    c = _mk_client()
    seen = []

    def _ok(domain, version, action, region, params):
        seen.append((domain, action, params["MetricName"]))
        return json.dumps({"Datapoints": "[]"})

    monkeypatch.setattr(c, "_common", _ok)
    c.get_nic_out_rate_bps()
    assert seen == [("metrics.cn-hongkong.aliyuncs.com",
                     "DescribeMetricList", "InternetOutRate")]


def test_nic_rates_returns_both_directions(monkeypatch):
    # 出、入各调一次 DescribeMetricList；各取时间戳最新的点。
    c = _mk_client()
    seen = []

    def _ok(domain, version, action, region, params):
        seen.append(params["MetricName"])
        if params["MetricName"] == "InternetOutRate":
            return json.dumps({"Datapoints": json.dumps([
                {"timestamp": 1000, "InternetOutRate": 1000.0},
                {"timestamp": 2000, "InternetOutRate": 8000000.0},
            ])})
        return json.dumps({"Datapoints": json.dumps([
            {"timestamp": 1000, "InternetInRate": 500.0},
            {"timestamp": 2000, "InternetInRate": 4000000.0},
        ])})

    monkeypatch.setattr(c, "_common", _ok)
    assert c.get_nic_rates_bps() == (8000000.0, 4000000.0)
    assert seen == ["InternetOutRate", "InternetInRate"]


def test_nic_rates_swas_returns_none_tuple():
    from app.aliyun import AliyunClient
    c = AliyunClient({"access_key_id": "x", "region": "cn-hongkong",
                      "instance_id": "3eeeb2fb03b743c78617168126bf6c6f"},
                     "y")
    assert c.get_nic_rates_bps() == (None, None)


def test_nic_rates_failure_returns_none_tuple(monkeypatch):
    # 云监控失败：两个方向都返回 None，不抛错。
    c = _mk_client()

    def _fail(*a, **k):
        raise Exception("HTTP Status: 403 Forbidden")

    monkeypatch.setattr(c, "_common", _fail)
    assert c.get_nic_rates_bps() == (None, None)


def test_accumulate_nic_first_sample_uses_60s(tmpdb):
    import app.scheduler as sched
    a = tmpdb.create_account({"name": "N1"})
    month = "2026-11"
    now = 1700000000
    # 8,000,000 bit/s × 60 秒 / 8 = 60,000,000 字节；入方向 4,000,000 bit/s 同理
    out, in_gb = sched._accumulate_nic(a, 8000000.0, 4000000.0, now, month)
    assert out == pytest.approx(60000000 / (1024 ** 3))
    assert in_gb == pytest.approx(30000000 / (1024 ** 3))
    row = tmpdb.get_account(a["id"])
    assert row["nic_used_month"] == month
    assert row["nic_sampled_at"] == now
    assert row["nic_in_used_gb"] == pytest.approx(30000000 / (1024 ** 3))


def test_accumulate_nic_uses_elapsed_interval(tmpdb):
    import app.scheduler as sched
    a = tmpdb.create_account({"name": "N1"})
    month = "2026-11"
    now = 1700000000
    sched._accumulate_nic(a, 8000000.0, 4000000.0, now, month)
    # 第二轮隔 300 秒（5 分钟刷新间隔）：按 300 秒算，不是 60 秒
    # （每轮都要传库里最新的行，旧字典里的累计和采样时间是过期的）
    a = tmpdb.get_account(a["id"])
    out, in_gb = sched._accumulate_nic(a, 8000000.0, 4000000.0, now + 300, month)
    assert out == pytest.approx(60000000 / (1024 ** 3)
                                + 8000000.0 * 300 / 8 / (1024 ** 3))
    assert in_gb == pytest.approx(30000000 / (1024 ** 3)
                                  + 4000000.0 * 300 / 8 / (1024 ** 3))


def test_accumulate_nic_cross_month_resets(tmpdb):
    import app.scheduler as sched
    a = tmpdb.create_account({"name": "N1"})
    sched._accumulate_nic(a, 8000000.0, 4000000.0, 1700000000, "2026-11")
    row = tmpdb.get_account(a["id"])
    assert row["nic_used_gb"] > 0
    assert row["nic_in_used_gb"] > 0
    # 跨月：从 0 起累，不带上月的数（出、入都归零）
    out, in_gb = sched._accumulate_nic(a, 8000000.0, 4000000.0,
                                      1700000000 + 86400, "2026-12")
    assert out == pytest.approx(60000000 / (1024 ** 3))
    assert in_gb == pytest.approx(30000000 / (1024 ** 3))
    assert tmpdb.get_account(a["id"])["nic_used_month"] == "2026-12"


def test_accumulate_nic_none_rate_keeps_previous(tmpdb):
    import app.scheduler as sched
    a = tmpdb.create_account({"name": "N1"})
    sched._accumulate_nic(a, 8000000.0, 4000000.0, 1700000000, "2026-11")
    prev = tmpdb.get_account(a["id"])["nic_used_gb"]
    prev_in = tmpdb.get_account(a["id"])["nic_in_used_gb"]
    a = tmpdb.get_account(a["id"])
    out, in_gb = sched._accumulate_nic(a, None, None, 1700000000 + 60, "2026-11")
    assert out == prev
    assert in_gb == prev_in
    # 采样时间不动（本轮没读到，不算一次采样）
    assert tmpdb.get_account(a["id"])["nic_sampled_at"] == 1700000000


def test_accumulate_nic_elapsed_capped_at_1h(tmpdb):
    import app.scheduler as sched
    a = tmpdb.create_account({"name": "N1"})
    sched._accumulate_nic(a, 8000000.0, 4000000.0, 1700000000, "2026-11")
    # 停机一天后回来：间隔按 3600 秒封顶，不按一整天算
    a = tmpdb.get_account(a["id"])
    out, in_gb = sched._accumulate_nic(a, 8000000.0, 4000000.0,
                                      1700000000 + 86400, "2026-11")
    assert out == pytest.approx(60000000 / (1024 ** 3)
                                + 8000000.0 * 3600 / 8 / (1024 ** 3))
    assert in_gb == pytest.approx(30000000 / (1024 ** 3)
                                  + 4000000.0 * 3600 / 8 / (1024 ** 3))


def test_accumulate_nic_partial_none_keeps_that_direction(tmpdb):
    # 某方向读不到：该方向累计不动，另一方向继续累；采样时间照常更新。
    import app.scheduler as sched
    a = tmpdb.create_account({"name": "N1"})
    month = "2026-11"
    sched._accumulate_nic(a, 8000000.0, 4000000.0, 1700000000, month)
    prev_out = tmpdb.get_account(a["id"])["nic_used_gb"]
    prev_in = tmpdb.get_account(a["id"])["nic_in_used_gb"]
    # 出方向读不到、入方向读到：出不动，入继续累
    a = tmpdb.get_account(a["id"])
    out, in_gb = sched._accumulate_nic(a, None, 4000000.0, 1700000060, month)
    assert out == prev_out
    assert in_gb == pytest.approx(prev_in + 4000000.0 * 60 / 8 / (1024 ** 3))
    # 反过来：入读不到、出读到
    a = tmpdb.get_account(a["id"])
    out, in_gb = sched._accumulate_nic(a, 8000000.0, None, 1700000120, month)
    assert out == pytest.approx(prev_out + 8000000.0 * 60 / 8 / (1024 ** 3))
    assert in_gb == pytest.approx(prev_in + 4000000.0 * 60 / 8 / (1024 ** 3))


def test_accumulate_nic_cross_month_none_resets_both(tmpdb):
    # 跨月且两方向都读不到：出、入都归零到 0.0。
    import app.scheduler as sched
    a = tmpdb.create_account({"name": "N1"})
    sched._accumulate_nic(a, 8000000.0, 4000000.0, 1700000000, "2026-11")
    a = tmpdb.get_account(a["id"])
    out, in_gb = sched._accumulate_nic(a, None, None, 1700000000 + 86400,
                                      "2026-12")
    assert out == 0.0
    assert in_gb == 0.0
    row = tmpdb.get_account(a["id"])
    assert row["nic_used_gb"] == 0.0
    assert row["nic_in_used_gb"] == 0.0
    assert row["nic_used_month"] == "2026-12"


class _FakeNic:
    """假客户端：CDT 流量 + 网卡出/入方向速率都可控。"""
    rate = 8000000.0
    in_rate = 4000000.0
    traffic = 100.0

    def __init__(self, account, secret):
        pass

    def describe_instance(self):
        return {"status": "Running", "public_ip": "1.2.3.4",
                "instance_type": "ecs.e-c4m1.large"}

    def get_traffic_gb(self):
        return self.traffic

    def get_nic_out_rate_bps(self):
        return self.rate

    def get_nic_rates_bps(self):
        return self.rate, self.in_rate

    def get_billing(self, timezone="Asia/Shanghai", force_refresh=False):
        return None


def _mk_account(tmpdb, monkeypatch, rate=None, traffic=100.0, in_rate=None):
    import app.scheduler as sched
    fake = _FakeNic
    fake.rate = rate if rate is not None else 8000000.0
    fake.in_rate = in_rate if in_rate is not None else 4000000.0
    fake.traffic = traffic
    monkeypatch.setattr(sched, "AliyunClient", fake)
    monkeypatch.setattr(sched, "decrypt_secret", lambda enc: "secret")
    a = tmpdb.create_account({
        "name": "N1", "group_id": 1, "access_key_id": "LTAI-x",
        "access_key_secret_enc": "enc", "instance_id": "i-nic1",
        "quota_gb": 200})
    return tmpdb.get_account(a["id"])


def test_refresh_cdt_source_uses_cdt_value(tmpdb, monkeypatch):
    import app.scheduler as sched
    a = _mk_account(tmpdb, monkeypatch)
    sched._refresh_one(a, tmpdb.get_settings())
    row = tmpdb.get_account(a["id"])
    # 默认 cdt：显示和判断都用 CDT 接口值 100
    assert row["traffic_used_gb"] == 100.0
    # 但网卡月累计也在后台累（切过去不用等数据）
    assert row["nic_used_gb"] is not None and row["nic_used_gb"] > 0


def test_refresh_nic_source_uses_nic_cumulative(tmpdb, monkeypatch):
    import app.scheduler as sched
    tmpdb.set_settings({"traffic_source": "nic"})
    a = _mk_account(tmpdb, monkeypatch)
    # _refresh_one 用 time.time() 算采样间隔：测试里用可控时钟，
    # 两轮之间隔 60 秒（和真实调度轮次一致）。
    clock = {"t": 1700000000}
    monkeypatch.setattr(sched.time, "time", lambda: clock["t"])
    sched._refresh_one(a, tmpdb.get_settings())
    row = tmpdb.get_account(a["id"])
    # nic：显示网卡月累计（首轮 60 秒折算），不是 CDT 的 100
    assert row["traffic_used_gb"] == pytest.approx(60000000 / (1024 ** 3))
    assert row["nic_used_gb"] == row["traffic_used_gb"]
    # 第二轮继续累
    clock["t"] += 60
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    row2 = tmpdb.get_account(a["id"])
    assert row2["traffic_used_gb"] > row["traffic_used_gb"]


def test_refresh_switch_takes_effect_immediately(tmpdb, monkeypatch):
    import app.scheduler as sched
    a = _mk_account(tmpdb, monkeypatch)
    # 先按 cdt 刷一轮（网卡累计已在后台累）
    sched._refresh_one(a, tmpdb.get_settings())
    assert tmpdb.get_account(a["id"])["traffic_used_gb"] == 100.0
    # 切到 nic：下一轮立即用网卡累计，不用等数据
    tmpdb.set_settings({"traffic_source": "nic"})
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    row = tmpdb.get_account(a["id"])
    assert row["traffic_used_gb"] == pytest.approx(row["nic_used_gb"])
    assert row["traffic_used_gb"] != 100.0
    # 切回 cdt：立即回到 CDT 值
    tmpdb.set_settings({"traffic_source": "cdt"})
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    assert tmpdb.get_account(a["id"])["traffic_used_gb"] == 100.0


def test_refresh_nic_failure_does_not_block(tmpdb, monkeypatch):
    import app.scheduler as sched

    class _FailNic(_FakeNic):
        def get_nic_rates_bps(self):
            return None, None

    monkeypatch.setattr(sched, "AliyunClient", _FailNic)
    monkeypatch.setattr(sched, "decrypt_secret", lambda enc: "secret")
    a = tmpdb.create_account({
        "name": "N1", "group_id": 1, "access_key_id": "LTAI-x",
        "access_key_secret_enc": "enc", "instance_id": "i-nic1",
        "quota_gb": 200})
    # cdt 来源：网卡失败不影响，CDT 值照常用
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    row = tmpdb.get_account(a["id"])
    assert row["traffic_used_gb"] == 100.0
    # nic 来源且从未读到过：用量记未知（None），不报错、不阻断
    tmpdb.set_settings({"traffic_source": "nic"})
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    row = tmpdb.get_account(a["id"])
    assert row["traffic_used_gb"] is None


def test_refresh_nic_failure_keeps_last_cumulative(tmpdb, monkeypatch):
    import app.scheduler as sched
    tmpdb.set_settings({"traffic_source": "nic"})
    a = _mk_account(tmpdb, monkeypatch)
    sched._refresh_one(a, tmpdb.get_settings())
    prev = tmpdb.get_account(a["id"])["nic_used_gb"]
    prev_in = tmpdb.get_account(a["id"])["nic_in_used_gb"]
    assert prev is not None and prev > 0
    assert prev_in is not None and prev_in > 0
    # 下一轮网卡读不到（出、入都失败）：出、入累计都不动，显示仍用上次累计值
    _FakeNic.rate = None
    _FakeNic.in_rate = None
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    row = tmpdb.get_account(a["id"])
    assert row["traffic_used_gb"] == prev
    assert row["nic_used_gb"] == prev
    assert row["nic_in_used_gb"] == prev_in


def test_refresh_stores_nic_in_and_uses_out_only(tmpdb, monkeypatch):
    # 入站同样累计进库，但生效值（显示/判断）只用出站累计，不含入站。
    import app.scheduler as sched
    tmpdb.set_settings({"traffic_source": "nic"})
    a = _mk_account(tmpdb, monkeypatch)
    clock = {"t": 1700000000}
    monkeypatch.setattr(sched.time, "time", lambda: clock["t"])
    sched._refresh_one(a, tmpdb.get_settings())
    row = tmpdb.get_account(a["id"])
    assert row["nic_used_gb"] == pytest.approx(60000000 / (1024 ** 3))
    assert row["nic_in_used_gb"] == pytest.approx(30000000 / (1024 ** 3))
    assert row["traffic_used_gb"] == pytest.approx(60000000 / (1024 ** 3))
    assert row["traffic_used_gb"] != pytest.approx(
        60000000 / (1024 ** 3) + 30000000 / (1024 ** 3))


def test_public_account_rounds_nic_in(tmpdb):
    import app.api as apimod
    a = tmpdb.create_account({"name": "N1"})
    tmpdb.update_account(a["id"], {"nic_in_used_gb": 75.3949,
                                   "traffic_used_gb": 10.0, "quota_gb": 200})
    out = apimod._public_account(tmpdb.get_account(a["id"]))
    assert out["nic_in_used_gb"] == 75.39


def test_public_status_settings_has_traffic_source(tmpdb):
    # 公开概览也要带流量来源，前端据此决定流量格格式（网卡时 ↓入站 ↑出站）。
    import app.api as apimod
    tmpdb.set_settings({"traffic_source": "nic"})
    assert apimod.public_status()["settings"]["traffic_source"] == "nic"
    tmpdb.set_settings({"traffic_source": "cdt"})
    assert apimod.public_status()["settings"]["traffic_source"] == "cdt"


def test_refresh_stores_zone_id(tmpdb, monkeypatch):
    # 刷新把 DescribeInstances 的 ZoneId 写库，前端据此显示区域+区字母。
    import app.scheduler as sched

    class _ZoneNic(_FakeNic):
        def describe_instance(self):
            return {"status": "Running", "public_ip": "1.2.3.4",
                    "instance_type": "ecs.e-c4m1.large",
                    "zone_id": "cn-hongkong-b"}

    monkeypatch.setattr(sched, "AliyunClient", _ZoneNic)
    monkeypatch.setattr(sched, "decrypt_secret", lambda enc: "secret")
    a = tmpdb.create_account({
        "name": "N1", "group_id": 1, "access_key_id": "LTAI-x",
        "access_key_secret_enc": "enc", "instance_id": "i-nic1",
        "quota_gb": 200})
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    assert tmpdb.get_account(a["id"])["zone_id"] == "cn-hongkong-b"


def test_refresh_missing_zone_id_keeps_previous(tmpdb, monkeypatch):
    # 某轮读不到 ZoneId（SWAS）时不覆盖库里已有的值。
    import app.scheduler as sched
    a = _mk_account(tmpdb, monkeypatch)
    tmpdb.update_account(a["id"], {"zone_id": "cn-hongkong-d"})
    sched._refresh_one(tmpdb.get_account(a["id"]), tmpdb.get_settings())
    assert tmpdb.get_account(a["id"])["zone_id"] == "cn-hongkong-d"


def test_public_account_includes_zone_id(tmpdb):
    import app.api as apimod
    a = tmpdb.create_account({"name": "N1"})
    tmpdb.update_account(a["id"], {"zone_id": "cn-hongkong-d",
                                   "traffic_used_gb": 10.0, "quota_gb": 200})
    out = apimod._public_account(tmpdb.get_account(a["id"]))
    assert out["zone_id"] == "cn-hongkong-d"

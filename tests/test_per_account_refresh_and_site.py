"""单账户 API 刷新时间 + 站点 logo/简介 + 页脚 GitHub 地址。

只用 tmpdb 隔离库 + monkeypatch 假客户端/临时目录，不碰真实阿里云接口。
"""
import base64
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


# 1x1 透明 PNG（68 字节）
PNG_1X1 = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")


def test_account_refresh_minutes_persisted_and_normalized(tmpdb):
    # 自定义分钟数持久化；None/0/非法 = 跟随全局（存 NULL）
    a = tmpdb.create_account({"name": "R1", "api_refresh_minutes": 10})
    assert a["api_refresh_minutes"] == 10
    b = tmpdb.create_account({"name": "R2"})
    assert b["api_refresh_minutes"] is None
    c = tmpdb.create_account({"name": "R3", "api_refresh_minutes": 0})
    assert c["api_refresh_minutes"] is None
    d = tmpdb.create_account({"name": "R4", "api_refresh_minutes": "abc"})
    assert d["api_refresh_minutes"] is None
    tmpdb.update_account(a["id"], {"api_refresh_minutes": None})
    assert tmpdb.get_account(a["id"])["api_refresh_minutes"] is None
    tmpdb.update_account(a["id"], {"api_refresh_minutes": "30"})
    assert tmpdb.get_account(a["id"])["api_refresh_minutes"] == 30


def test_refresh_cloud_status_only_due_accounts(tmpdb, monkeypatch):
    import time

    import app.scheduler as sched
    now = int(time.time())
    # 实例级刷新时间已取消、全部强制跟随全局（默认 5 分钟）：实例上存的
    # api_refresh_minutes 不再起作用；A/B 都是 10 分钟前刷新 -> 到期，
    # C 是 2 分钟前刷新 -> 未到期
    a = tmpdb.create_account({"name": "A"})
    b = tmpdb.create_account({"name": "B", "api_refresh_minutes": 60})
    c = tmpdb.create_account({"name": "C", "api_refresh_minutes": 1})
    tmpdb.update_account(a["id"], {"last_seen_at": now - 600})
    tmpdb.update_account(b["id"], {"last_seen_at": now - 600})
    tmpdb.update_account(c["id"], {"last_seen_at": now - 120})
    seen = []
    monkeypatch.setattr(sched, "_refresh_one",
                        lambda acc, s: seen.append(acc["id"]))
    sched.refresh_cloud_status(tmpdb.get_settings())
    assert sorted(seen) == sorted([a["id"], b["id"]])


def test_eff_refresh_minutes_fallback(tmpdb):
    import app.scheduler as sched
    settings = tmpdb.get_settings()
    # 实例级刷新时间已取消：不管实例上存的是多少，一律返回全局间隔（默认 5）
    assert sched._eff_refresh_minutes({"api_refresh_minutes": None}, settings) == 5
    assert sched._eff_refresh_minutes({"api_refresh_minutes": 30}, settings) == 5
    assert sched._eff_refresh_minutes({"api_refresh_minutes": "abc"}, settings) == 5
    assert sched._eff_refresh_minutes({"api_refresh_minutes": 0}, settings) == 5
    assert sched._is_refresh_due({"api_refresh_minutes": None, "last_seen_at": 0},
                                 settings, 10 ** 9) is True


@pytest.fixture()
def client(tmp_path, monkeypatch):
    import app.api as apimod
    import app.db as dbmod
    dbmod.close()
    dbmod.init_db(db_path=Path(tmp_path) / "t.db")
    # logo 写进临时目录，不污染真实数据目录
    monkeypatch.setattr(apimod, "DATA_DIR", Path(tmp_path))
    from app.main import create_app
    yield TestClient(create_app())
    dbmod.close()


def test_site_logo_upload_serve_delete(client):
    r = client.post("/api/settings/logo",
                    files={"file": ("logo.png", PNG_1X1, "image/png")})
    assert r.status_code == 200
    assert r.json()["logo"] == "site_logo.png"
    # 读取是公开的（<img> 标签不带鉴权头），内容原样返回
    r = client.get("/api/settings/logo")
    assert r.status_code == 200
    assert r.content == PNG_1X1
    assert "image/png" in r.headers["content-type"]
    # 设置里带 logo 文件名
    assert client.get("/api/settings").json()["site_logo"] == "site_logo.png"
    # 登录页用的 auth/status 也带 site_logo 标记（有 logo 才显示）
    assert client.get("/api/auth/status").json()["site_logo"] is True
    # 删除已上传的 logo 后回落到仓库默认 logo（不是 404），默认文件本身还在
    import app.api as apimod
    r = client.delete("/api/settings/logo")
    assert r.status_code == 200
    assert apimod.DEFAULT_LOGO.is_file()
    r = client.get("/api/settings/logo")
    assert r.status_code == 200
    assert r.content == apimod.DEFAULT_LOGO.read_bytes()
    assert "image/svg+xml" in r.headers["content-type"]
    assert client.get("/api/settings").json()["site_logo"] == ""
    assert client.get("/api/settings").json()["site_logo_default"] is True
    # 登录页用的 auth/status 也带 site_logo 标记（默认 logo 存在也显示）
    assert client.get("/api/auth/status").json()["site_logo"] is True


def test_site_logo_rejects_non_image_and_oversize(client):
    r = client.post("/api/settings/logo",
                    files={"file": ("x.txt", b"hello", "text/plain")})
    assert r.status_code == 400
    r = client.post("/api/settings/logo",
                    files={"file": ("x.exe", b"x", "application/octet-stream")})
    assert r.status_code == 400


def test_site_logo_default_served_when_no_upload(client):
    # 没上传过 logo 时，读取接口直接回落到仓库默认 logo（新部署不用手动传就有 logo）
    import app.api as apimod
    assert apimod.DEFAULT_LOGO.is_file()
    r = client.get("/api/settings/logo")
    assert r.status_code == 200
    assert r.content == apimod.DEFAULT_LOGO.read_bytes()
    assert "image/svg+xml" in r.headers["content-type"]
    s = client.get("/api/settings").json()
    assert s["site_logo"] == ""
    assert s["site_logo_default"] is True
    assert client.get("/api/auth/status").json()["site_logo"] is True
    assert client.get("/api/public/status").json()["settings"]["site_logo"] is True


def test_site_logo_404_when_no_default(client, tmp_path, monkeypatch):
    # 默认 logo 文件也不存在时（比如被删了），读取接口才 404，各标记都是假
    import app.api as apimod
    monkeypatch.setattr(apimod, "DEFAULT_LOGO", Path(tmp_path) / "nope.svg")
    assert client.get("/api/settings/logo").status_code == 404
    assert client.get("/api/settings").json()["site_logo_default"] is False
    assert client.get("/api/auth/status").json()["site_logo"] is False
    assert client.get("/api/public/status").json()["settings"]["site_logo"] is False


def test_site_logo_upload_takes_precedence_over_default(client):
    # 上传了自定义 logo 就用上传的，不用默认；site_logo_default 为假
    r = client.post("/api/settings/logo",
                    files={"file": ("logo.png", PNG_1X1, "image/png")})
    assert r.status_code == 200
    r = client.get("/api/settings/logo")
    assert r.status_code == 200
    assert r.content == PNG_1X1
    assert "image/png" in r.headers["content-type"]
    s = client.get("/api/settings").json()
    assert s["site_logo"] == "site_logo.png"
    assert s["site_logo_default"] is False


def test_site_logo_default_frontend_and_dockerfile():
    # 前端：页眉与设置页预览在没上传时也显示默认 logo（site_logo_default），
    # 删除按钮只在已上传自定义 logo 时出现；Dockerfile 把 logo/ 打进镜像。
    from pathlib import Path
    root = Path(__file__).resolve().parent.parent
    tsx = (root / "web" / "src" / "App.tsx").read_text(encoding="utf-8")
    # 页眉：已上传或默认存在都显示
    assert "settings?.site_logo || settings?.site_logo_default" in tsx
    # 设置页：预览用 hasDisplayLogo（上传或默认），删除按钮只认已上传的 hasLogo
    assert "const hasDisplayLogo = hasLogo || Boolean(settings?.site_logo_default);" in tsx
    assert "{hasDisplayLogo && (" in tsx
    logo = tsx.split('t("站点 logo")')[1].split('t("站点简介")')[0]
    assert "{hasLogo && (<>" in logo
    # Dockerfile 把仓库 logo/ 拷进镜像，否则容器里没有默认 logo 文件
    dockerfile = (root / "Dockerfile").read_text(encoding="utf-8")
    assert "COPY logo ./logo" in dockerfile


def test_site_intro_setting(client):
    r = client.put("/api/settings", json={"site_intro": "我的 CDT 面板"})
    assert r.status_code == 200
    assert client.get("/api/settings").json()["site_intro"] == "我的 CDT 面板"


def test_frontend_site_and_refresh_and_footer():
    from pathlib import Path
    root = Path(__file__).resolve().parent.parent
    tsx = (root / "web" / "src" / "App.tsx").read_text(encoding="utf-8")
    i18n = (root / "web" / "src" / "i18n.ts").read_text(encoding="utf-8")
    # 全局 API 刷新时间（参数设置里，5/10/30/自定义/不刷新；0=不刷新=关闭调度）；
    # 实例表单里的“API 刷新时间（跟随全局/固定/自定义）”已取消，实例强制跟随全局
    assert 't("API 刷新时间 *（分钟）")' in tsx
    assert '{ value: "0", label: t("不刷新")' in tsx
    assert 't("跟随全局")' not in tsx
    assert "api_refresh_minutes: refresh ===" not in tsx
    # 站点设置：站点信息卡片（logo 上传/删除 + 简介）
    assert "<SiteInfoCard" in tsx
    assert 't("站点信息")' in tsx
    assert 't("上传 logo")' in tsx
    assert 't("删除 logo")' in tsx
    assert 't("站点简介")' in tsx
    assert '"/api/settings/logo"' in tsx
    # 页眉：有 logo 时显示在标题左边；简介非空时替代默认副标题
    assert '<img src="/api/settings/logo"' in tsx
    assert "settings?.site_intro" in tsx
    # 页脚：AlicloudECS_CDT © 2026 | 版本号 + 项目地址超链 + TG 超链，联系邮箱已删；
    # 页脚抽成了 SiteFooter 组件（登录页/首次设置页共用，不带版本号；主页面传 version）；
    # 页脚只显示已发布的版本标签（如 v2.8.6，releaseTag 从当前版本里只取 vX.Y.Z）；
    # 带提交后缀（v2.8.6-2-gXXXX）、纯 SHA、dev 一律不显示版本号，未加载也不回退；
    # 页脚三项文字都是黑色字体（var(--text)），TG 是超链指向 @AliLang_AgentBot，
    # 但只显示“Telegram”四个字，不显示 @AliLang_AgentBot（那是后台配置）
    assert 'AlicloudECS_CDT © 2026{version ? ` | ${version}` : ""}' in tsx
    # 主页面传 version：已登录时只显示已发布版本标签（releaseTag），未登录（公开概览）不显示版本号
    assert '<SiteFooter version={authState === "authed" ? releaseTag(upd?.current_version) || undefined : undefined} />' in tsx
    assert "https://github.com/gugetang/Alicloud_ECS_CDTPanel" in tsx
    assert 't("项目地址")' in tsx
    assert "https://t.me/AliLang_AgentBot" in tsx
    assert "Telegram @AliLang_AgentBot" not in tsx
    assert "\n          Telegram\n" in tsx  # SiteFooter 里 Telegram 独占一行（只显示四个字）
    # 三项文字都是黑色字体（var(--text)，亮色下近黑、夜间可读）；当前费用卡片的
    # 日期（只显示 2026-11-30，“截至”二字已取消）也是同款黑色不加粗，所以一共 4 处
    assert tsx.count('style={{ color: "var(--text)", fontSize: 13') == 4
    # TG 超链是黑色字体（var(--text)，亮色下近黑、夜间可读），与项目地址同款
    # 图标在前文字在后；它本来就是 <a> 超链
    assert 'href="https://t.me/AliLang_AgentBot" target="_blank" rel="noreferrer" style={{ color: "var(--text)"' in tsx
    assert 't("联系邮箱")' not in tsx
    assert "alicloudadmin@gmail.com" not in tsx
    assert "mailto:" not in tsx
    assert "GitHub: gugetang/Alicloud_ECS_CDTPanel" not in tsx
    for k in ("站点信息", "站点 logo", "上传 logo", "删除 logo", "站点简介",
              "上传失败", "删除失败"):
        assert k in i18n


def test_footer_links_no_underline():
    # 页脚两个超链（项目地址、TG）不带下划线
    from pathlib import Path
    root = Path(__file__).resolve().parent.parent
    tsx = (root / "web" / "src" / "App.tsx").read_text(encoding="utf-8")
    import re
    for m in re.finditer(r'<a href="(?:https://github\.com/gugetang/Alicloud_ECS_CDTPanel|https://t\.me/AliLang_AgentBot)"[^>]*>', tsx):
        assert 'textDecoration: "none"' in m.group(0), m.group(0)


def test_footer_version_shows_tag_not_sha():
    # 页脚只显示已发布的版本标签（如 v2.8.6）：带提交后缀（v2.8.6-2-gXXXX）、
    # 纯 SHA、dev 一律不显示版本号（2026-11-29 用户要求“脚页只显示已发布的版本，
    # 不要版本号”）。铃铛的当前/最新版本仍走 shortVersion 完整显示
    #（标签版完整、SHA 截 7 位，2026-11-24 用户问“不是应该显示 v1.1.0？”）。
    from pathlib import Path
    root = Path(__file__).resolve().parent.parent
    tsx = (root / "web" / "src" / "App.tsx").read_text(encoding="utf-8")
    assert 'const shortVersion' in tsx
    assert 'v.startsWith("v") ? v : v.slice(0, 7)' in tsx
    # 页脚走 releaseTag：只取 vX.Y.Z 标签，SHA/dev/带后缀一律不显示，不再回退 v1.0.0
    assert 'const releaseTag' in tsx
    assert '/^v\\d+\\.\\d+\\.\\d+/' in tsx
    assert 'releaseTag(upd?.current_version)' in tsx
    assert 'shortVersion(upd.current_version)' not in tsx
    assert '"v1.0.0"' not in tsx
    assert 'String(upd.current_version).slice(0, 7)' not in tsx
    assert '(upd.current_version || "").slice(0, 7)' not in tsx
    # 铃铛的当前/最新版本仍走 shortVersion 完整显示；
    # 最新版本现在是已发布版本的 tag（如 v2.8.0），也走 shortVersion 完整显示；
    # 只有 tag 缺失退回 SHA 时才截 7 位（铃铛常驻后菜单可能在 upd 为空时
    # 打开，这里用 upd?. 做空安全）
    assert 'shortVersion(upd?.current_version)' in tsx
    assert 'shortVersion(upd?.latest_version)' in tsx
    assert '(upd?.latest_version || "").slice(0, 7)' not in tsx


def test_site_logo_buttons_right_icons():
    # 站点 logo 的上传/删除按钮移到最右边、改成图标按钮（上传=上传箭头图标，
    # 删除=垃圾桶图标红色），悬停提示仍是“上传 logo”/“删除 logo”。
    from pathlib import Path
    root = Path(__file__).resolve().parent.parent
    tsx = (root / "web" / "src" / "App.tsx").read_text(encoding="utf-8")
    logo = tsx.split('t("站点 logo")')[1].split('t("站点简介")')[0]
    # 两个按钮之间隔一个 spacer，推到最右边（logo 图在左，按钮在右）
    assert '<span className="spacer" />' in logo
    assert logo.index('<span className="spacer" />') < logo.index('title={t("上传 logo")}')
    # 上传是图标按钮（icon-btn + 上传箭头 SVG），不再是文字按钮
    assert '<button className="icon-btn" title={t("上传 logo")}' in logo
    assert '<polyline points="17 8 12 3 7 8" />' in logo
    assert '>{t("上传 logo")}</button>' not in logo
    # 删除是红色图标按钮（icon-btn danger + 垃圾桶 SVG，与域名/指纹删除同款）
    assert '<button className="icon-btn danger" title={t("删除 logo")}' in logo
    assert '<polyline points="3 6 5 6 21 6" />' in logo
    assert '>{t("删除 logo")}</button>' not in logo
    # 删除按钮只在已有 logo 时显示，上传按钮始终显示
    assert logo.count('title={t("删除 logo")}') == 1
    assert logo.count('title={t("上传 logo")}') == 1


def test_login_screen_shows_logo_when_set():
    # 登录页显示站点 logo：已添加才显示（居中在标题上方），没添加不显示
    # （不直接渲染 <img src="/api/settings/logo">，否则没 logo 时会 404 破图）。
    # 后端 /api/auth/status 带 site_logo 标记，LoginScreen 用 info.site_logo 判断。
    from pathlib import Path
    root = Path(__file__).resolve().parent.parent
    tsx = (root / "web" / "src" / "App.tsx").read_text(encoding="utf-8")
    # 注意：SetupScreen 在 LoginScreen 之前定义，旧的 split("function SetupScreen")
    # 截不到头，login 会一直延伸到文件末尾（含页脚），旧断言 textAlign:"center"
    # 实际命中的是页脚的内联样式，不是登录 logo；页脚改固定定位去掉内联样式后
    # 它就失效了。这里改以 GroupCard（LoginScreen 后第一个顶层函数）为界。
    login = tsx.split("function LoginScreen")[1].split("function GroupCard")[0]
    assert '(info.site_logo as boolean) ? (' in login
    assert '<img src="/api/settings/logo" alt="logo"' in login
    # logo 在标题左边同一行（flex 行里，auth-title 之前），不再居中独占一行
    assert login.index('info.site_logo') < login.index('auth-title')
    assert '<div style={{ display: "flex", alignItems: "center", gap: 10, marginBottom: 12 }}>' in login

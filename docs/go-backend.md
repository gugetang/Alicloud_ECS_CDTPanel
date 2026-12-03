# CDT 面板 Go 后端重写 — 说明

> 状态：2026-12-03，核心骨架 + 全部 12 个模块已移植完成，可编译、可启动、测试全过。
> 分支：`go-backend`（基于 main `81e69c73`，即 PR #83 合并后的主线）。
> 本分支已是**纯 Go 版**：Python 后端（`app/`、`tests/`、`requirements.txt`）已删除，Go 是唯一后端；前端 React 不变，API/数据库/`master.key` 与 Python 版兼容，旧数据目录可直接沿用。

## 选型

| 选型 | 选择 | 理由 |
|---|---|---|
| 语言/版本 | Go 1.23 | 单二进制、启动快、内存小、goroutine 适合调度循环 |
| 路由 | chi v5 | 轻量、标准库风格、与 net/http 完全兼容；Gin 更重且有自己的上下文模型 |
| SQLite | modernc.org/sqlite v1.34.3 | 纯 Go、**无 CGO**，交叉编译和 Docker 构建无需 gcc；与 `database/sql` 标准接口兼容 |
| 加密 | 标准库 crypto/aes、crypto/cipher、golang.org/x/crypto/pbkdf2 | 与 Python 端格式逐字节兼容（见下） |
| 阿里云 | 手写 HMAC-SHA1 RPC 签名（stdlib） | 官方 Go SDK 体积大、依赖多；面板只用 ECS/VPC/BSS/CMS 少量接口，手写签名可控且无额外依赖 |
| Cloudflare | 手写 HTTP 客户端 | 同上，只有 DNS 记录 CRUD |

## 目录结构

```
cmd/server/            入口：chi 路由挂载、静态文件、调度器/bot 启动、接线适配器（wiring.go）
internal/config/       环境变量 + 57 个默认设置
internal/db/           11 张表 schema + CRUD（settings/flags/events/cleanup/分组/账户/域名/DNS/流量/jobs/webauthn）
internal/security/     master.key（H3-both）、AES-GCM、PBKDF2 口令、会话、登录锁定
internal/engine/       调度计划纯函数（阈值/恢复/切换/定时/闲时）
internal/scheduler/    60 秒调度循环、刷新、每日开关机、清理、闲时预启动
internal/aliyun/       ECS/BSS/CMS（实例、CDT 流量、NIC 速率、账单、EIP）
internal/ddns/         Cloudflare DNS 同步
internal/notify/       Telegram + SMTP 通知、日报
internal/bot/          Telegram 机器人（长轮询、命令与内联回调）
internal/backup/       JSON 备份导出/恢复（含 master_key_b64）
internal/update/       GitHub releases 检查 + Docker 在线更新
internal/oauth/        Google/GitHub OAuth
internal/webdav/       WebDAV 备份上传/下载
internal/api/          70 条路由（chi），与前端契约一致
Dockerfile             多阶段构建：Go 单二进制 + node 前端 + debian slim，端口 1999
```

## API 契约（70 条路由，路径与返回字段与 Python 版一致）

| 分组 | 路由 |
|---|---|
| 健康/公开 | `GET /api/health`、`GET /api/public/status`、`GET /api/settings/logo` |
| 认证 | `GET /api/auth/status`、`POST /api/auth/setup`、`POST /api/auth/login`、`POST /api/auth/logout`、`POST /api/auth/change-password`；OAuth `GET /api/auth/oauth/{provider}/login|callback`、`POST /api/auth/oauth/{provider}/unbind`；WebAuthn `POST /api/auth/webauthn/{register,authenticate}/{begin,finish}`、`GET /api/auth/webauthn/list`、`DELETE /api/auth/webauthn/{credential_id}` |
| 状态 | `GET /api/status`、`GET /api/logs`、`GET /api/jobs/{job_id}`、`GET /api/timezones`、`GET /api/notify` |
| 分组 | `GET/POST /api/groups`、`PUT/DELETE /api/groups/{gid}`、`POST /api/groups/reorder`、`POST /api/groups/{gid}/bind-domain` |
| 账户 | `GET/POST /api/accounts`、`PUT/DELETE /api/accounts/{aid}`、`POST /api/accounts/reorder`、`POST /api/accounts/{aid}/{refresh,start,stop,restart,replace-eip,threshold-action-override}` |
| 域名 | `GET/POST /api/domains`、`PUT/DELETE /api/domains/{did}`、`POST /api/domains/reorder` |
| 设置 | `GET/PUT /api/settings`、`POST/DELETE /api/settings/logo` |
| 调度 | `POST /api/schedule/{run,dry-run,pause}`、`POST /api/cloud/status`、`POST /api/maintenance/cleanup` |
| 阿里云 | `POST /api/aliyun/{regions,discover-regions,find-instance-region}` |
| 通知 | `POST /api/notify/{test,test-daily,send-daily}`、`GET /api/notify/{daily-preview,telegram-check}` |
| 备份/WebDAV | `GET /api/backup/export`、`POST /api/backup/restore`、`GET /api/backup/webdav/status`、`POST /api/backup/webdav/{test,upload,download}` |
| 更新 | `GET /api/update/status`、`POST /api/update/{check,run}` |

认证方式与 Python 一致：Cookie `cdt_session` 或 Bearer token；未设置管理员密码/OAuth 绑定时首次设置放行；登录 5 次失败锁定 15 分钟。

## 兼容性（硬要求兑现情况）

| 项 | 状态 |
|---|---|
| SQLite 表结构 | 不变：11 张表、字段、默认值与 Python 版一致；`InitDB` 对旧库做完整迁移（补列、回填 `account_groups`、重建 groups 表、NULL 规范化），与 Python `init_db` 一致；`GetSettings` 叠加默认值 |
| master.key 格式 | 不变：`DATA_DIR/master.key`，32 字节原始密钥，0600 权限 |
| 加密格式 | 不变：`aesgcm$` + base64(nonce 12B + 密文 + GCM tag 16B)；非 `aesgcm$` 值按旧明文透传；解密失败返回 `""` |
| 口令格式 | 不变：`pbkdf2_sha256$260000$b64(salt)$b64(hash)`，260,000 轮 |
| 会话 | 内存 token，14 天有效，重启丢失（与 Python 一致） |
| API 路径/字段 | 不变：70 条路由全部注册（chi.Walk 计数测试）；前端 `web/src` 不改 |
| 端口/目录/环境变量 | 不变：1999、`/data`、`CDT_DATA_DIR`、`CDT_LISTEN_HOST`、`CDT_LISTEN_PORT`、`TZ`、`CDT_PROXY_ONLY`、`CDT_NO_SCHEDULER`、`CDT_VERSION`/`CDT_COMMIT_SHA` |
| 管理员密码存储位置 | 与 Python 一致：**flags 表**（`admin_password_hash`/`admin_name`），不是 settings 表；`GET /api/settings` 永不返回口令哈希 |
| H1 | `fixed_switch_time` 正则 `^([01]\d|2[0-3]):[0-5]\d$`，空串合法，null 按空串，非法 400，调度不崩 |
| H2 | DNS 同步失败抛错不落库，下轮重试（`engine.ExecutePlan` 失败记录 + `run_once` 落库过滤 dns/dns_fallback） |
| H3（两种都保留） | 损坏的 master.key 先自动备份到 `master.key.bak`、损坏文件归档为 `master.key.corrupt-<时间戳>`；能从备份恢复就恢复；无有效备份时生成新密钥**继续启动**，旧加密 AK 标记为需重新录入（`SecretDecryptable`），调度跳过这些账户并提示 |
| H4 | 在线更新保留，Docker socket 不动；镜像固定 `v2.9.2`（与 PR #83 一致） |

## 尚未在真机上验证的兼容项（不要当作已验证）

- **数据库互通已实测通过（2026-12-03，/tmp 测试数据）**：Python 生成的库 Go 能读能解密，Go 加密的 Python 能解密，PBKDF2 双向一致，H3 四场景全过。部署前仍建议在备份的真实数据目录上跑一次：启动 Go 版，确认旧 AK 能解密、账户列表/流量/域名与 Python 版一致。
- **未真实调用阿里云/Cloudflare/Telegram/SMTP**：相关代码是按 Python 调用逐项移植的，单元测试用的是 fake HTTP 客户端。第一次上线建议先 dry-run 再开调度。
- **Dockerfile 未实际构建**：本机无 Docker；多阶段构建（Go 单二进制 + node 前端）在仓库 CI/有 Docker 的机器上验证。
- **`CDT_PUBLIC_ORIGIN`**：OAuth `redirect_uri` 默认取监听地址，反向代理后需显式设置该环境变量（Python 版用请求 Host 推导）。

## 测试结果（2026-12-03，`go test ./...`，全部通过）

| 包 | 通过 | 覆盖重点 |
|---|---|---|
| aliyun | 14 | RPC 签名、带宽回退 5000→2000→1000→200、账单解析 |
| api | 2（约 15 个断言场景） | 70 路由注册计数、健康检查、setup/login、设置校验、公开状态脱敏、日志上限 |
| backup | 4（含 11 个非法备份子测试） | 导出/恢复、非法备份拒绝 |
| bot | 7 | 命令分发、未绑定 chat 忽略、开机回调、定时 HH:MM 校验 |
| ddns | 11 | 记录同步、冲突、裸域 zone 推导 |
| engine | 24 | 时间解析、阈值/恢复滞后、切换边界、定时一日一次、执行顺序与单点失败容忍 |
| notify | 8 | 日报分条与 IP 打码、开关与 LOG_ONLY、429 重试、CheckTelegram |
| scheduler | 11 | 阈值恢复线、每日开关机、H2 落库过滤、dry-run、商家停机判定 |
| security | 5 | 密钥创建/往返、损坏从备份恢复、无备份轮换启动、口令往返、会话 |
| update | 3 | 版本检查、缓存、更新触发 |
| **合计** | **89** | **0 失败** |

另有冒烟验证（真实启动 + curl）：健康检查、setup/login/change-password、用户名校验、设置脱敏（不含口令哈希）、`fixed_switch_time` 非法 400 / null 存空串、调度 run/dry-run、通知无渠道报错、备份导出——全部符合预期。集成时修复的 3 个问题：路由 `/api` 前缀挂了两次导致全部 404；`GET /api/settings` 泄露 `admin_password_hash`；`change-password` 不认 Python 的 `current_password` 字段。

## 已知未完成 / 差异

1. **WebAuthn 是 501 桩**：begin/finish 在依赖未注入时返回 501；Go 的 WebAuthn 需要 webauthn 库接入，未选型（Python 用 `webauthn` 库）。注册/登录走口令 + OAuth 可用。
2. **OAuth `redirect_uri`**：见上，需 `CDT_PUBLIC_ORIGIN`（反向代理场景）。
3. **`ListRegions` 返回对象数组**：无凭据/查询失败时返回内置对象数组并走 502 + `fallback_regions`，与 Python 一致（68b0d33 已修 N4）。
4. **EIP 更换的 DNS 切换**：Go 版换 EIP 后立即切属于该账户的域名；若 DNS 失败，EIP 已换但域名下轮由调度重试（Python 是一次性流程，失败回滚 EIP——此处行为有差异，见 `cmd/server/wiring.go` 的 ReplaceEIP）。
5. **日报账户行**：调度器默认用 db 行简易映射；前端展示的完整公开行（状态点/排队位次）由 api 层拼，日报走简化行。
6. **SMTP 代理握手**：按端口选握手（465 隐式 TLS / 587 STARTTLS / 25 明文），代理只做 CONNECT 隧道（与 Python 代理路径一律包 TLS 的行为不同，是 M-后端-11 的修复）。
7. **清理测试**：Python 全量套件的 `test_cleanup_runs_only_after_time` 失败是测试本身的时间炸弹（与 Go 无关），已在 Python 分支修过，Go 的清理逻辑按模拟时间实现。

## 公开状态 / 分组 / logo（与 Python 对齐，PR #85）

- **公开状态**：`GET /api/public/status` 返回与 Python 相同的完整形状——每账户 `traffic_used_gb`、`billing_month_cost`/`billing_currency`、`quota_gb`、`usage_rate`、`status_dot`/`status_label`/`status_detail`、`queue_rank`，汇总 `total_used_gb`、`total_cost`（按币种）、`accounts_total`/`accounts_known`，以及 `scheduler` 块（`api_refresh_minutes` / `check_interval_minutes` / `last_run` / `paused`）和 `month`、`settings` 块。状态判定整套按 Python `_public_account`：服务中=在线（绿）、池内排队=排队中（黄）、已停机=已停机（红）、未被任何分组选中=离队（灰），另含驱逐/排除/阈值分支；圆点、标签、说明、汇总计数都由同一套逻辑算出。
- **API 频率**：前端显示的是 `scheduler.api_refresh_minutes`（后端刷新间隔，库里是 1 分钟）；`check_interval_minutes` 是另一字段（默认 5 分钟，调度轮次间隔），前端不显示它。之前公开接口不返回 `scheduler` 块，前端 fallback 写死 5 分钟，才对不上。
- **费用**：刷新逻辑（`internal/scheduler/refresh.go`）在 `billing_enabled=1` 时把账单快照（BSS 查询，6 小时缓存）写库；公开接口只返回库里已有的账单数据，不现场拉取。
- **踢出分组成员**：`PUT /api/accounts/{id} {group_ids}` 经 `SetAccountGroups` 替换关系，`accounts.group_id` 跟随首个剩余分组、无分组时置 NULL；不存在的分组返回 400；成员变化后调度器 5 秒后立即重算。`DELETE /api/groups/{id}`：有绑定域名时拒绝（400），成员主分组顺延，删默认分组记 `default_group_removed`，并清理 `fixed_done:<gid>` / `last_time_switch:<gid>`。
- **默认 logo**：`logo/cdt-logo.svg` 以 `go:embed` 编进二进制（`internal/api/assets/default-logo.svg`，与仓库文件逐字节一致，有测试防漂移）；未上传 logo 时 `GET /api/settings/logo` 返回默认 logo（200，`image/svg+xml`），`auth/status` 与公开 `settings` 的 `site_logo` 为 true，管理端 `GET /api/settings` 另有 `site_logo_default`；上传的 logo 仍优先，删除后回落到默认。

## 构建 / 运行

```bash
go build ./...            # 编译全部
go vet ./...              # 静态检查
go test ./...             # 106 个测试
go build -o cdt-server ./cmd/server
CDT_DATA_DIR=/data CDT_LISTEN_PORT=1999 ./cdt-server
# CDT_NO_SCHEDULER=1  # 只跑 API，不启动调度与机器人
```

Docker：`docker build -t cdt-go .`（多阶段：Go 构建 → node 前端 → debian slim 运行镜像；`CDT_VERSION`/`CDT_COMMIT_SHA` 构建参数；健康检查 `/api/health`）。

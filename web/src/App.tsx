import { Fragment, useEffect, useLayoutEffect, useRef, useState, type DragEvent as ReactDragEvent, type MutableRefObject, type PointerEvent as ReactPointerEvent, type ReactNode } from "react";
import { get, post, put, del, getToken, setToken, getRememberedUsername, setRememberedUsername } from "./api";
import { getLang, translate, trStatus, useI18n } from "./i18n";
import { groupMemberDot } from "./memberDot";
import { menuShouldFlipLeft } from "./menuFlip";
import { isDragHandleTarget, shouldCommitDrag, shouldSaveOnTap, clampModalPos } from "./modalDrag";
import { formatTimeInput } from "./timeInput";
import { shouldReloadUpdate, UPDATE_COUNTDOWN_SECONDS } from "./updateCountdown";

type Tab = "dash" | "accounts" | "groups" | "domains" | "config";
type SubTab = "settings" | "account" | "notify" | "other" | "logs";
type Any = Record<string, any>;

// 已配置的密钥一律显示 * 掩码（密码框里显示为圆点），不显示明文；
// 掩码本身不是新密钥，保存时跳过。点进框清空以便重填，失焦留空则恢复掩码。
const SECRET_MASK = "****************";
const secretFocus = (e: { target: HTMLInputElement }) => { if (e.target.value === SECRET_MASK) e.target.value = ""; };
const secretBlurRestore = (e: { target: HTMLInputElement }, configured: boolean) => { if (!e.target.value && configured) e.target.value = SECRET_MASK; };

const TABS: [Tab, string][] = [
  ["dash", "运行概览"], ["accounts", "实例管理"],
  ["groups", "分组管理"], ["domains", "域名管理"], ["config", "系统设置"],
];

// 设置页内的子标签（从左到右）：全局设置、账号设置、站点设置、通知设置、日志统计
const SUB_TABS: [SubTab, string][] = [
  ["settings", "全局设置"], ["account", "账号设置"], ["other", "站点设置"], ["notify", "通知设置"], ["logs", "日志统计"],
];

const BUILTIN_REGIONS: { region_id: string; local_name: string }[] = [
  { region_id: "cn-hongkong", local_name: "中国香港" },
  { region_id: "cn-beijing", local_name: "北京" },
  { region_id: "cn-shanghai", local_name: "上海" },
  { region_id: "cn-shenzhen", local_name: "深圳" },
  { region_id: "cn-hangzhou", local_name: "杭州" },
  { region_id: "cn-chengdu", local_name: "成都" },
  { region_id: "cn-guangzhou", local_name: "广州" },
  { region_id: "cn-nanjing", local_name: "南京" },
  { region_id: "cn-wuhan", local_name: "武汉" },
  { region_id: "cn-xian", local_name: "西安" },
  { region_id: "cn-chongqing", local_name: "重庆" },
  { region_id: "cn-tianjin", local_name: "天津" },
  { region_id: "cn-qingdao", local_name: "青岛" },
  { region_id: "cn-zhengzhou", local_name: "郑州" },
  { region_id: "cn-heyuan", local_name: "河源" },
  { region_id: "cn-fuzhou", local_name: "福州" },
  { region_id: "ap-southeast-1", local_name: "新加坡" },
  { region_id: "ap-southeast-2", local_name: "悉尼" },
  { region_id: "ap-southeast-3", local_name: "吉隆坡" },
  { region_id: "ap-southeast-5", local_name: "雅加达" },
  { region_id: "ap-southeast-6", local_name: "马尼拉" },
  { region_id: "ap-southeast-7", local_name: "曼谷" },
  { region_id: "ap-northeast-1", local_name: "东京" },
  { region_id: "ap-northeast-2", local_name: "首尔" },
  { region_id: "ap-south-1", local_name: "孟买" },
  { region_id: "ap-south-2", local_name: "海得拉巴" },
  { region_id: "ap-east-1", local_name: "香港" },
  { region_id: "us-east-1", local_name: "弗吉尼亚" },
  { region_id: "us-west-1", local_name: "硅谷" },
  { region_id: "eu-west-1", local_name: "都柏林" },
  { region_id: "eu-central-1", local_name: "法兰克福" },
  { region_id: "eu-west-3", local_name: "巴黎" },
  { region_id: "eu-north-1", local_name: "斯德哥尔摩" },
  { region_id: "me-east-1", local_name: "迪拜" },
  { region_id: "me-central-1", local_name: "阿布扎比" },
  { region_id: "sa-east-1", local_name: "圣保罗" },
  { region_id: "af-south-1", local_name: "开普敦" },
];

// 区域英文缩写：列表与卡片里只显示缩写（如 cn-hongkong → HK、ap-northeast-2 → SEL）。
// 未收录的区域回退显示完整 region_id，不丢信息。
const REGION_ABBR: Record<string, string> = {
  "cn-hongkong": "HK", "cn-beijing": "BJ", "cn-shanghai": "SH", "cn-shenzhen": "SZ",
  "cn-hangzhou": "HZ", "cn-chengdu": "CD", "cn-guangzhou": "GZ", "cn-nanjing": "NJ",
  "cn-wuhan": "WH", "cn-xian": "XA", "cn-chongqing": "CQ", "cn-tianjin": "TJ",
  "cn-qingdao": "QD", "cn-zhengzhou": "ZZ", "cn-heyuan": "HY", "cn-fuzhou": "FZ",
  "ap-southeast-1": "SG", "ap-southeast-2": "SYD", "ap-southeast-3": "KUL",
  "ap-southeast-5": "JKT", "ap-southeast-6": "MNL", "ap-southeast-7": "BKK",
  "ap-northeast-1": "TYO", "ap-northeast-2": "SEL", "ap-south-1": "BOM",
  "ap-south-2": "HYD", "ap-east-1": "HK",
  "us-east-1": "VA", "us-west-1": "CA",
  "eu-west-1": "DUB", "eu-central-1": "FRA", "eu-west-3": "PAR", "eu-north-1": "STO",
  "me-east-1": "DXB", "me-central-1": "AUH", "sa-east-1": "SAO", "af-south-1": "CPT",
};
const regionAbbr = (r: string | null | undefined): string => {
  if (!r) return "—";
  return REGION_ABBR[r] ?? r;
};

// 时区下拉内置回退列表（与后端 GET /api/timezones 同款；接口加载失败时用它）。
const TZ_FALLBACK = [
  { value: "Asia/Shanghai", label: "上海 Asia/Shanghai" },
  { value: "Asia/Hong_Kong", label: "香港 Asia/Hong_Kong" },
  { value: "Asia/Taipei", label: "台北 Asia/Taipei" },
  { value: "Asia/Singapore", label: "新加坡 Asia/Singapore" },
  { value: "Asia/Tokyo", label: "东京 Asia/Tokyo" },
  { value: "Asia/Seoul", label: "首尔 Asia/Seoul" },
  { value: "UTC", label: "UTC 协调世界时" },
  { value: "Europe/London", label: "伦敦 Europe/London" },
  { value: "Europe/Berlin", label: "柏林 Europe/Berlin" },
  { value: "Europe/Paris", label: "巴黎 Europe/Paris" },
  { value: "America/New_York", label: "纽约 America/New_York" },
  { value: "America/Chicago", label: "芝加哥 America/Chicago" },
  { value: "America/Denver", label: "丹佛 America/Denver" },
  { value: "America/Los_Angeles", label: "洛杉矶 America/Los_Angeles" },
  { value: "Australia/Sydney", label: "悉尼 Australia/Sydney" },
];

// 按键式选择（全站统一）：滑动圆角矩形指示器（与一级导航同款，不是胶囊），
// 指示器是 70% 主题色填充，选中项白字加粗，未选是默认文字色；指示器位置按
// 选中按钮的 offsetLeft/width 量，见 styles.css 的 .slide-seg。
// value 为 "" 时表示“未选/跟随系统”，不显示指示器（分组新建时无默认选中）。
function Seg({ value, options, onChange }: {
  value: string;
  // sub：选项的第二行小字（如“自定义”按钮下面显示已填数值“5 分钟”）；
  // 只在该选项被选中且有值时传，平时不显示
  options: { value: string; label: string; title?: string; sub?: string }[];
  onChange: (v: string) => void;
}) {
  const ref = useRef<HTMLDivElement | null>(null);
  const [ind, setInd] = useState<{ left: number; width: number } | null>(null);
  // 选项文案签名：选项增减或“自定义”数值变化会改按钮宽度，要重算指示器；
  // 直接依赖 options 数组会在每次渲染都触发（调用方每次传新数组），用签名字符串才稳定。
  const sig = options.map((o) => `${o.value}|${o.label}|${o.sub || ""}`).join(";");
  const layout = () => {
    const el = ref.current;
    if (!el) return;
    const btn = el.querySelector<HTMLButtonElement>("button.slide-on");
    if (btn) setInd({ left: btn.offsetLeft, width: btn.offsetWidth });
    else setInd(null);
  };
  useLayoutEffect(layout, [value, sig]);
  useEffect(() => {
    window.addEventListener("resize", layout);
    return () => window.removeEventListener("resize", layout);
  }, []);
  return (
    <div className="slide-seg" ref={ref}>
      {ind && <span className="slide-ind" style={{ left: ind.left, width: ind.width }} />}
      {options.map((o) => (
        <button key={o.value} type="button" className={value === o.value ? "slide-on" : ""} title={o.title} onClick={() => onChange(o.value)}>
          {o.label}
          {o.sub ? <span className="seg-sub">{o.sub}</span> : null}
        </button>
      ))}
    </div>
  );
}

// 自定义值对话框：点“自定义”弹出；保存后隐藏对话框，再点“自定义”又弹出。
// 保存有三处：点确定、点弹窗内非编辑区、点弹窗外（后两者都是保存并退出）；
// 点取消只隐藏不保存。标题/标签/按钮文字由调用方传已翻译好的文案。
function CustomValueDialog({ title, label, cancel, ok, onSave, onClose, children }: {
  title: string; label: string; cancel: string; ok: string;
  onSave: () => void; onClose: () => void; children: ReactNode;
}) {
  const { t } = useI18n();
  return (
    <div className="modal-overlay" onClick={onSave}>
      <div className="modal" onClick={(e) => { e.stopPropagation(); if (isDragHandleTarget(e.target as HTMLElement)) onSave(); }}>
        <h3>{title}</h3>
        <div style={{ marginTop: 12 }}>
          <label className="lbl">{label}</label>
          {children}
        </div>
        <div className="row" style={{ justifyContent: "flex-end", marginTop: 16 }}>
          <button className="btn ghost" onClick={onClose} title={t("取消，不保存并关闭对话框")}>{cancel}</button>
          <button className="btn" onClick={onSave} title={t("确定并保存")}>{ok}</button>
        </div>
      </div>
    </div>
  );
}

// 单台操作图标（内联 SVG）：刷新 / 启动 / 重启 / 节省停机。
function Ico({ label, children }: { label: string; children: any }) {
  return (
    <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor"
      strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" role="img" aria-label={label}>{children}</svg>
  );
}

// 主题图标：亮色=太阳，暗色=月亮，跟随系统=显示器。
function ThemeIcon({ theme, size = 18 }: { theme: string; size?: number }) {
  if (theme === "dark") {
    return (<svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z" /></svg>);
  }
  if (theme === "system") {
    return (<svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><rect x="2" y="3" width="20" height="14" rx="2" /><line x1="8" y1="21" x2="16" y2="21" /><line x1="12" y1="17" x2="12" y2="21" /></svg>);
  }
  return (<svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><circle cx="12" cy="12" r="4" /><line x1="12" y1="1" x2="12" y2="3" /><line x1="12" y1="21" x2="12" y2="23" /><line x1="4.22" y1="4.22" x2="5.64" y2="5.64" /><line x1="18.36" y1="18.36" x2="19.78" y2="19.78" /><line x1="1" y1="12" x2="3" y2="12" /><line x1="21" y1="12" x2="23" y2="12" /><line x1="4.22" y1="19.78" x2="5.64" y2="18.36" /><line x1="18.36" y1="5.64" x2="19.78" y2="4.22" /></svg>);
}

// 主题风格：5 种配色（用户 2026-12-08 定，70% 不透明，只改按钮与边框，
// 磨砂底色与亮/暗主题不变）；系统设置里“主题风格”滑动选择用。
const ACCENTS = [
  { id: "emerald", zh: "森之韵", en: "Emerald", gradient: "linear-gradient(135deg,rgba(76,175,80,0.35),rgba(76,175,80,0.7))" },
  { id: "deepblue", zh: "深海谧", en: "Deep Blue", gradient: "linear-gradient(135deg,rgba(33,150,243,0.35),rgba(33,150,243,0.7))" },
  { id: "warmsun", zh: "暖阳橘", en: "Warm Sun", gradient: "linear-gradient(135deg,rgba(255,152,0,0.35),rgba(255,152,0,0.7))" },
  { id: "nebula", zh: "紫微星", en: "Nebula", gradient: "linear-gradient(135deg,rgba(156,39,176,0.35),rgba(156,39,176,0.7))" },
  { id: "crimson", zh: "绯红月", en: "Crimson", gradient: "linear-gradient(135deg,rgba(244,67,54,0.35),rgba(244,67,54,0.7))" },
];

// 消息铃铛图标（面板更新通知）：只有有更新时才显示。
function BellIcon({ size = 18 }: { size?: number }) {
  return (<svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><path d="M18 8A6 6 0 0 0 6 8c0 7-3 9-3 9h18s-3-2-3-9" /><path d="M13.73 21a2 2 0 0 1-3.46 0" /></svg>);
}

// 流量显示保留 2 位小数；IP 只显示 A.B 段，C.D 段用 * 代替。
const fmtGb = (v: number | null | undefined) =>
  v == null ? "—" : (Math.round(v * 100) / 100).toFixed(2);
// 总额显示：整数不带小数（如 1000），非整数保留 2 位小数。
const fmtNum = (v: number) => Number.isInteger(v) ? String(v) : v.toFixed(2);
// 费用显示保留 2 位小数；未知/空值显示 —。
const fmtCost = (v: number | string | null | undefined) => {
  if (v === null || v === undefined || v === "") return "—";
  const n = Number(v);
  return Number.isFinite(n) ? n.toFixed(2) : String(v);
};
// 流量“已用 / 额度 G”后面加的百分比（用后端已算好的 usage_rate，2 位小数；
// 流量未知、usage_rate 为 null 时不加括号）。
const trafficPct = (a: Any) => a.usage_rate != null ? ` (${Number(a.usage_rate).toFixed(2)}%)` : "";
// 流量格：网卡来源时同时显示入站/出站（↓入站 ↑出站），入站只显示、不计入用量；
// 百分比仍按出站/额度（后端 usage_rate 只按 traffic_used_gb 算）。CDT 来源保持单值。
// 两个数值都算已用值，都加粗；配额/单位/百分比不加粗。
const trafficCell = (a: Any, isNic: boolean) => isNic ? (
  <><b>↓{fmtGb(a.nic_in_used_gb)}</b> <b>↑{fmtGb(a.traffic_used_gb)}</b> / {a.quota_gb ?? 200} G{trafficPct(a)}</>
) : (
  <><b>{fmtGb(a.traffic_used_gb)}</b> / {a.quota_gb ?? 200} G{trafficPct(a)}</>
);
// 版本号显示：标签版（如 v1.1.0、v1.1.0-2-g53f14a3）完整显示；
// 提交 SHA（十六进制，不以 v 开头）只取前 7 位；"dev" 原样显示。
const shortVersion = (v: string | null | undefined) => {
  if (!v) return "";
  return v.startsWith("v") ? v : v.slice(0, 7);
};
// 页脚只显示已发布的版本标签（如 v2.8.6）：
// 带提交后缀（v2.8.6-2-gXXXX）、纯 SHA、dev 一律不显示版本号。
const releaseTag = (v: string | null | undefined) => {
  if (!v) return "";
  const m = /^v\d+\.\d+\.\d+/.exec(v);
  return m ? m[0] : "";
};
const maskIp = (ip: string | null | undefined) => {
  if (!ip) return "—";
  const parts = String(ip).split(".");
  return parts.length === 4 ? `${parts[0]}.${parts[1]}.*.*` : String(ip);
};
// 实例 ID 脱敏：只显示前 6 位，后面用 *** 代替。ECS 是 i- + 6 位
//（如 i-j6ccop***），SWAS 等非 i- 开头的 ID 只显示前 6 位。
const maskInstanceId = (id: string | null | undefined, chars = 6): string => {
  if (!id) return "—";
  // i- 开头显示 "i-" + 前 chars 位，其余显示前 chars 位，后面 ***。
  // 概览页只显示前 4 位（idChars={4}），实例管理页保持默认 6 位。
  return id.startsWith("i-") ? `${id.slice(0, 2 + chars)}***` : `${id.slice(0, chars)}***`;
};
// 日志详情里的数字用主题色显示：按数字分段，数字段包一层主题色 span，其余文字不动。
const accentNums = (s: string) => String(s ?? "").split(/(\d+)/g).map((p, i) =>
  /^\d+$/.test(p) ? <span key={i} style={{ color: "var(--accent)" }}>{p}</span> : <Fragment key={i}>{p}</Fragment>);

// 滑动开关（通知设置等开关类按钮统一用滑动形式）：开=蓝底白圆点，关=灰底。
function Toggle({ checked, onChange, label }: {
  checked: boolean;
  onChange: (v: boolean) => void;
  label: string;
}) {
  return (
    <button type="button" role="switch" aria-checked={checked} aria-label={label} title={label}
      className={checked ? "switch on" : "switch"}
      onClick={() => onChange(!checked)}>
      <span className="switch-knob" />
    </button>
  );
}

// WebAuthn（指纹登录）用的 base64url / ArrayBuffer 互转。
const b64urlToBuf = (s: string): ArrayBuffer => {
  const bin = atob(s.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (s.length % 4)) % 4));
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  return bytes.buffer;
};
const bufToB64url = (buf: ArrayBuffer): string => {
  const bytes = new Uint8Array(buf);
  let bin = "";
  bytes.forEach((b) => { bin += String.fromCharCode(b); });
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
};
const credentialToJSON = (cred: any) => {
  const resp: Any = {
    clientDataJSON: bufToB64url(cred.response.clientDataJSON),
  };
  if (cred.response.attestationObject) resp.attestationObject = bufToB64url(cred.response.attestationObject);
  if (cred.response.authenticatorData) resp.authenticatorData = bufToB64url(cred.response.authenticatorData);
  if (cred.response.signature) resp.signature = bufToB64url(cred.response.signature);
  if (cred.response.userHandle) resp.userHandle = bufToB64url(cred.response.userHandle);
  if (cred.response.getTransports) resp.transports = cred.response.getTransports();
  return {
    id: cred.id,
    rawId: bufToB64url(cred.rawId),
    type: cred.type,
    response: resp,
    clientExtensionResults: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {},
  };
};

// 实例配置表单：服务器名排在最上面；分组不出现（新建默认进第一个已建分组，
// 编辑保持原分组；不要再把 1 硬编码为默认分组——库里未必有 id=1 的分组，
// 新建发 group_id=1 会直接 400“分组 1 不存在”）；必填项标签加粗（label.req）。
// 站点/阈值动作/恢复方式/日报参与都用按键式选择。
function InstanceForm({ account, settings, count, groups, onDone, onCancel, onAutoSaved, flushRef }: {
  account: Any | null; settings: Any; count: number; groups: Any[];
  onDone: () => void; onCancel: () => void; onAutoSaved?: () => void;
  // 弹窗外点击时先刷掉待保存的改动再退出：父级通过 flushRef 调 flushSave，
  // 返回 saved（已保存）/ skipped（没东西可存）/ error（校验或保存失败，弹窗保持打开）。
  flushRef?: MutableRefObject<(() => Promise<"saved" | "skipped" | "error">) | null>;
}) {
  const { t } = useI18n();
  const isNew = !account;
  const [name, setName] = useState((account?.name as string) || "");
  const [akId, setAkId] = useState((account?.access_key_id as string) || "");
  const [akSecret, setAkSecret] = useState(account?.has_secret ? SECRET_MASK : "");
  const [instanceId, setInstanceId] = useState((account?.instance_id as string) || "");
  const [site, setSite] = useState((account?.site as string) || "global");
  const [region, setRegion] = useState((account?.region as string) || "cn-hongkong");
  const [regionCustom, setRegionCustom] = useState(false);
  const [regionCustomVal, setRegionCustomVal] = useState("");
  // 参数设置：跟随系统 / 自定义。初始模式按原始值判断：阈值不为空，
  // 或额度与全局值不同时算自定义，否则算跟随系统（现有额度=200 且
  // 全局也是 200 的实例不会无故变自定义，有效值不变）。公开接口的
  // quota_gb / protection_threshold_pct 是生效值，原始值在 *_raw 里。
  const _globalQuota = Number((settings as Any)?.quota_gb ?? 200) || 200;
  const _globalThreshold = Number((settings as Any)?.protection_threshold_pct ?? 95) || 95;
  const _rawQuota = (account as Any)?.quota_gb_raw;
  const _rawThreshold = (account as Any)?.protection_threshold_pct_raw;
  const _isCustom = _rawThreshold != null
    || (_rawQuota != null && Number(_rawQuota) !== _globalQuota);
  const [paramMode, setParamMode] = useState(_isCustom ? "custom" : "follow");
  const [quota, setQuota] = useState(String(_rawQuota ?? _globalQuota));
  const [threshold, setThreshold] = useState(String(_rawThreshold ?? _globalThreshold));
  const [schedEnabled, setSchedEnabled] = useState(Boolean(account?.daily_schedule_enabled));
  const [onTime, setOnTime] = useState((account?.daily_on_time as string) || "08:00");
  const [offTime, setOffTime] = useState((account?.daily_off_time as string) || "20:00");
  const [regions, setRegions] = useState<{ region_id: string; local_name: string }[]>(BUILTIN_REGIONS);
  const [ownedIds, setOwnedIds] = useState<Set<string>>(new Set());
  const [formMsg, setFormMsg] = useState("");
  const [formBusy, setFormBusy] = useState(false);

  const loadRegions = async (withAk: boolean) => {
    // 优先调发现接口（已有实例所在区域分组 + 全部可用区域）；失败回退 POST 列表，再失败用内置列表
    try {
      const body: Any = { site };
      if (account?.id) body.account_id = account.id;
      else if (withAk && akId && akSecret) { body.access_key_id = akId; body.access_key_secret = akSecret; }
      else throw new Error("no-credentials");
      const r = await post("/api/aliyun/discover-regions", body) as Any;
      const all = (r.all as Any[]) || [];
      const owned = (r.owned as Any[]) || [];
      setRegions((all.length ? all : BUILTIN_REGIONS) as { region_id: string; local_name: string }[]);
      setOwnedIds(new Set(owned.map((x: Any) => x.region_id)));
    } catch {
      try {
        // 回退接口同样走 POST + JSON body：临时 AK 不再放 URL 查询参数里（会进访问日志）
        const body: Any = { site };
        if (account?.id) body.account_id = account.id;
        else if (akId && akSecret) { body.access_key_id = akId; body.access_key_secret = akSecret; }
        else throw new Error("no-credentials");
        const r = await post("/api/aliyun/regions", body) as Any;
        setRegions(((r.regions as Any[]) || BUILTIN_REGIONS) as { region_id: string; local_name: string }[]);
        setOwnedIds(new Set());
      } catch {
        setRegions(BUILTIN_REGIONS);
        setOwnedIds(new Set());
      }
    }
  };

  useEffect(() => { loadRegions(false); /* eslint-disable-next-line react-hooks/exhaustive-deps */ }, [site, account?.id]);

  const autoDiscover = async () => {
    if (!instanceId.trim()) { setFormMsg(t("请先填写实例 ID")); return; }
    setFormBusy(true); setFormMsg("");
    try {
      const body: Any = { instance_id: instanceId.trim(), site };
      if (account?.id) body.account_id = account.id;
      else if (akId && akSecret) { body.access_key_id = akId; body.access_key_secret = akSecret; }
      else throw new Error(t("请先填写 AccessKey ID 与 Secret，或先保存账户"));
      const r = await post("/api/aliyun/find-instance-region", body) as Any;
      setRegion(r.region_id as string);
      setRegionCustom(false);
      setFormMsg(t("已发现实例所在区域：{local}（{region}）", { local: t(r.local_name as string), region: r.region_id }));
    } catch (e) { setFormMsg(String((e as Error).message)); }
    finally { setFormBusy(false); }
  };

  // 脏标记：只有字段改过且未成功保存时才存。快照对比，不用每个 onChange
  // 单独打标记（自动发现、参数模式切换这类程序改值也能覆盖到）；保存成功后
  // 快照更新为当前值，之后再点按/失焦不再重复保存、不重复弹成功提示。
  const savedSnapRef = useRef<string | null>(null);
  const snap = () => JSON.stringify([name, akId, akSecret, instanceId, site, region, regionCustom, regionCustomVal, paramMode, quota, threshold, schedEnabled, onTime, offTime]);
  // 首次渲染时把快照记为初始值（挂载后用户再改才算脏；不能等第一次保存时
  // 再记快照，那会把已经改过的值当成初始值，改动就丢了）。
  if (savedSnapRef.current == null) savedSnapRef.current = snap();
  const isDirty = () => snap() !== savedSnapRef.current;

  // 实例表单保存：点按弹窗内非编辑区即存（见 flushSave），点弹窗外先存
  // 再退出（见 closeInstModalWithSave）。失焦不再自动存。没填完不存、
  // 不报错；编辑已有账户存完不关闭表单；新建账户填完必填项后点按保存
  // 即创建并关闭。没改过不存。
  const autoTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const savingRef = useRef(false);
  useEffect(() => () => { if (autoTimer.current) clearTimeout(autoTimer.current); }, []);
  const saveAutoNow = async (ov?: { mode?: string; quota?: string; threshold?: string }): Promise<"saved" | "skipped" | "error"> => {
    if (savingRef.current) { autoTimer.current = setTimeout(() => { void saveAutoNow(); }, 300); return "saved"; }
    if (!isDirty()) return "skipped";
    if (!name.trim() || !akId.trim() || !instanceId.trim()) return "skipped";
    const mode = ov?.mode ?? paramMode;
    const quotaVal = ov?.quota ?? quota;
    const thresholdVal = ov?.threshold ?? threshold;
    // 跟随系统时额度/阈值都不要求；自定义时额度必须 >0、阈值必须在 (0,100] 内，
    // 否则显示中文错误、不保存。
    if (mode === "custom") {
      const q = Number(quotaVal);
      if (!quotaVal || !(q > 0)) { setFormMsg(t("流量额度必须大于 0")); return "error"; }
      const th = Number(thresholdVal);
      if (!thresholdVal || !(th > 0 && th <= 100)) { setFormMsg(t("流量保护阈值必须在 0 到 100 之间")); return "error"; }
    }
    if (schedEnabled && onTime === offTime) return "skipped";
    const finalRegion = regionCustom ? regionCustomVal.trim() : region;
    if (!finalRegion) return "skipped";
    savingRef.current = true;
    const payload: Any = {
      name: name.trim(), access_key_id: akId.trim(), instance_id: instanceId.trim(),
      site, region: finalRegion,
      // 跟随系统存 NULL（后端按全局值生效）；自定义存填入的数值。
      quota_gb: mode === "custom" ? Number(quotaVal) : null,
      protection_threshold_pct: mode === "custom" ? Number(thresholdVal) : null,
      // 新建默认进第一个已建分组（不是硬编码 1）；编辑保持原分组。
      // 后端 create_account 对不存在的分组也会再兜底一次。
      group_id: account?.group_id ?? (groups[0]?.id ?? 1),
      daily_schedule_enabled: schedEnabled ? 1 : 0, daily_on_time: onTime,
      daily_off_time: offTime,
      // 阈值动作/恢复已移到分组卡片：实例级不再保存这两个字段。
      // 参与日报推送已取消：实例级不再保存，全部跟随系统开关。
      // 实例级刷新时间已取消：强制跟随系统，存 null 清掉旧的自定义值。
      api_refresh_minutes: null,
    };
    if (akSecret && akSecret !== SECRET_MASK) payload.access_key_secret = akSecret;  // 掩码不是新密钥，留空/掩码都保持不变，绝不清空
    try {
      if (isNew) { payload.priority = count; await post("/api/accounts", payload); }
      else { await put(`/api/accounts/${account.id}`, payload); }
      savedSnapRef.current = snap();
      if (isNew) onDone();
      else onAutoSaved?.();
      return "saved";
    } catch (e) {
      // 自动保存失败要让用户看见（之前静默吞掉，400“分组不存在”这类错
      // 表单看着像没反应，用户无从得知）。后端 detail 已是中文提示。
      setFormMsg(String((e as Error).message || t("保存失败")));
      return "error";
    }
    finally { savingRef.current = false; }
  };
  // 弹窗外点击/点按保存时调用：正在保存时等它落定（最多 2 秒）；仍在
  // 保存视为已在保存，允许关闭。
  const flushSave = async (): Promise<"saved" | "skipped" | "error"> => {
    if (autoTimer.current) { clearTimeout(autoTimer.current); autoTimer.current = null; }
    for (let i = 0; i < 20 && savingRef.current; i++) await new Promise((r) => setTimeout(r, 100));
    if (savingRef.current) return "saved";
    return saveAutoNow();
  };
  useEffect(() => { if (flushRef) flushRef.current = flushSave; });

  // 参数模式切换：选跟随系统即把额度/阈值置 NULL（两个输入框不显示）；
  // 从跟随系统切到自定义时，先把全局值填入两个输入框，不留空。
  // 只改状态，不立即存；保存等点按弹窗内非编辑区（或点弹窗外退出时）。
  const changeParamMode = (v: string) => {
    if (v === paramMode) return;
    if (v === "follow") { setParamMode("follow"); return; }
    const q = String(_globalQuota);
    const th = String(_globalThreshold);
    setQuota(q); setThreshold(th); setParamMode("custom");
  };

  const regionKnown = regions.some((r) => r.region_id === region);
  const ownedOptions = regions.filter((r) => ownedIds.has(r.region_id));
  const allOptions = regions.filter((r) => !ownedIds.has(r.region_id));

  return (
    <div className="instance-form">
      <div className="form2">
        <div><label className="req">{t("服务器名 *")}</label><input value={name} onChange={(e) => setName(e.target.value)} placeholder={t("如 AliCloud-HK-1")} /></div>
        <div><label className="req">{t("实例 ID *")}</label><input value={instanceId} onChange={(e) => setInstanceId(e.target.value)} placeholder="i-..." /></div>
        <div><label className="req">{t("AccessKey ID *")}</label><input value={akId} onChange={(e) => setAkId(e.target.value)} placeholder="LTAI..." /></div>
        <div><label className="req">{t("AccessKey Secret *")}</label><input type="password" value={akSecret} onChange={(e) => setAkSecret(e.target.value)} onFocus={() => { if (akSecret === SECRET_MASK) setAkSecret(""); }} onBlur={() => { if (!akSecret && account?.has_secret) setAkSecret(SECRET_MASK); }} placeholder={account?.has_secret ? t("已配置（留空保持不变）") : t("未配置，请填写")} /></div>
        <div><label className="req">{t("站点类型 *")}</label>
          <Seg value={site} options={[
            { value: "global", label: t("国际站（USD）") },
            { value: "cn", label: t("国内站（CNY）") },
          ]} onChange={setSite} /></div>
        <div><label className="req">{t("区域 *")}</label>
          <div className="row region-row">
            <select value={regionCustom ? "__custom" : region} onChange={(e) => {
              if (e.target.value === "__custom") { setRegionCustom(true); setRegionCustomVal(region); }
              else { setRegionCustom(false); setRegion(e.target.value); }
            }} style={{ flex: 1, minWidth: 0 }}>
              {ownedOptions.length > 0 && (
                <optgroup label={t("已有实例所在区域")}>
                  {ownedOptions.map((r) => <option key={r.region_id} value={r.region_id}>{t(r.local_name)}（{regionAbbr(r.region_id)}）</option>)}
                </optgroup>
              )}
              <optgroup label={t("全部可用区域")}>
                {allOptions.map((r) => <option key={r.region_id} value={r.region_id}>{t(r.local_name)}（{regionAbbr(r.region_id)}）</option>)}
              </optgroup>
              {!regionKnown && !regionCustom && <option value={region}>{regionAbbr(region)}{t("（当前值）")}</option>}
              <option value="__custom">{t("自定义…")}</option>
            </select>
            <button className="btn ghost" onClick={autoDiscover} disabled={formBusy} title={t("自动发现")}>{t("自动发现")}</button>
            <button className="btn ghost" onClick={() => loadRegions(true)} disabled={formBusy} title={t("重新拉取最新的区域列表")}>{t("更新区域")}</button>
          </div>
          {regionCustom && <input value={regionCustomVal} onChange={(e) => setRegionCustomVal(e.target.value)} placeholder={t("区域 ID，如 cn-hongkong")} style={{ marginTop: 6 }} />}</div>
        <div><label>{t("参数设置")}</label>
          <Seg value={paramMode} options={[
            { value: "follow", label: t("跟随系统"), title: t("流量额度和阈值继承全局设置") },
            { value: "custom", label: t("自定义") },
          ]} onChange={changeParamMode} />
          {paramMode === "follow" && <div className="muted" style={{ marginTop: 6 }}>{t("跟随系统：流量额度 {quota} G，流量保护阈值 {threshold}%。", { quota: _globalQuota, threshold: _globalThreshold })}</div>}
        </div>
        {paramMode === "custom" && (<>
          <div><label className="req">{t("月度流量额度 *（G）")}</label><input type="number" min={1} value={quota} onChange={(e) => setQuota(e.target.value)} /></div>
          <div><label className="req">{t("流量保护阈值 *（%）")}</label><input type="number" min={1} max={100} value={threshold} onChange={(e) => setThreshold(e.target.value)} /></div>
        </>)}
      </div>
      <div style={{ marginTop: 12 }}>
        <label className="check"><input type="checkbox" checked={schedEnabled} onChange={(e) => setSchedEnabled(e.target.checked)} />{t("每日定时开关机")}</label>
        {schedEnabled && (
          <div className="form2">
            <div><label>{t("每日开机时间")}</label><input type="time" value={onTime} onChange={(e) => setOnTime(e.target.value)} /></div>
            <div><label>{t("每日关机时间")}</label><input type="time" value={offTime} onChange={(e) => setOffTime(e.target.value)} /></div>
          </div>
        )}
      </div>
      {formMsg && <p style={{ color: "#f87171", marginTop: 12 }}>{formMsg}</p>}
      <div className="row" style={{ justifyContent: "flex-end", marginTop: 12 }}>
        <button className="btn ghost" onClick={onCancel} title={t("取消")}>{t("取消")}</button>
      </div>
    </div>
  );
}


// ---------------- 密码输入框：带显示/隐藏切换（眼睛图标） ----------------
function PasswordField({ value, onChange, placeholder, onKeyDown, inputRef, autoComplete }: { value: string; onChange: (v: string) => void; placeholder?: string; onKeyDown?: (e: React.KeyboardEvent) => void; inputRef?: React.Ref<HTMLInputElement>; autoComplete?: string }) {
  const { t } = useI18n();
  const [show, setShow] = useState(false);
  return (
    <div style={{ position: "relative" }}>
      <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" style={{ position: "absolute", left: 12, top: "50%", transform: "translateY(-50%)", color: "var(--muted)", pointerEvents: "none" }}><rect x="3" y="11" width="18" height="11" rx="2" /><path d="M7 11V7a5 5 0 0 1 10 0v4" /></svg>
      <input ref={inputRef} type={show ? "text" : "password"} value={value} onChange={(e) => onChange(e.target.value)}
        placeholder={placeholder} onKeyDown={onKeyDown} autoComplete={autoComplete} style={{ paddingLeft: 38, paddingRight: 40 }} />
      <button type="button" aria-label={show ? t("隐藏密码") : t("显示密码")} title={show ? t("隐藏密码") : t("显示密码")}
        onClick={() => setShow(!show)}
        style={{ position: "absolute", right: 8, top: "50%", transform: "translateY(-50%)", background: "transparent", border: "none", cursor: "pointer", color: "var(--muted)", padding: 4, display: "flex", alignItems: "center" }}>
        {show ? (
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M17.94 17.94A10.07 10.07 0 0 1 12 20c-7 0-11-8-11-8a18.45 18.45 0 0 1 5.06-5.94M9.9 4.24A9.12 9.12 0 0 1 12 4c7 0 11 8 11 8a18.5 18.5 0 0 1-2.16 3.19m-6.72-1.07a3 3 0 1 1-4.24-4.24" /><line x1="1" y1="1" x2="23" y2="23" /></svg>
        ) : (
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M1 12s4-8 11-8 11 8 11 8-4 8-11 8-11-8-11-8z" /><circle cx="12" cy="12" r="3" /></svg>
        )}
      </button>
    </div>
  );
}

// ---------------- 页脚：主页面 / 登录页 / 首次设置页共用 ----------------
// 固定在视口底部（见 styles.css 的 footer）；登录页拿不到版本号时不显示版本号。
function SiteFooter({ version }: { version?: string }) {
  const { t } = useI18n();
  return (
    <footer>
      <div className="row" style={{ justifyContent: "center", gap: 24 }}>
        <span style={{ color: "var(--text)", fontSize: 13 }}>AlicloudECS_CDT © 2026{version ? ` | ${version}` : ""}</span>
        <a href="https://github.com/gugetang/Alicloud_ECS_CDTPanel" target="_blank" rel="noreferrer" style={{ color: "var(--text)", fontSize: 13, display: "inline-flex", alignItems: "center", gap: 6, textDecoration: "none" }}>
          <svg width="14" height="14" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27s1.36.09 2 .27c1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8z" /></svg>
          {t("项目地址")}
        </a>
        <a href="https://t.me/AliLang_AgentBot" target="_blank" rel="noreferrer" style={{ color: "var(--text)", fontSize: 13, display: "inline-flex", alignItems: "center", gap: 6, textDecoration: "none" }}>
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><line x1="22" y1="2" x2="11" y2="13" /><polygon points="22 2 15 22 11 13 2 9 22 2" /></svg>
          Telegram
        </a>
      </div>
    </footer>
  );
}

// ---------------- 首次登录：填写管理员信息 ----------------
// 右上角与登录页同一排按钮：语言 / 主题 / 风格（不含退出，注册页无处可退）。
function SetupScreen({ onDone, onSkip, theme, setTheme, accent, setAccent }: { onDone: () => void; onSkip: () => void; theme: string; setTheme: (v: string) => void; accent: string; setAccent: (v: string) => void }) {
  const { lang, setLang, t } = useI18n();
  const [name, setName] = useState("");
  const [pw, setPw] = useState("");
  const [pw2, setPw2] = useState("");
  const [msg, setMsg] = useState("");
  const [themeMenuOpen, setThemeMenuOpen] = useState(false);
  const [langMenuOpen, setLangMenuOpen] = useState(false);
  const submit = async () => {
    if (pw.length < 6) { setMsg(t("密码至少 6 位")); return; }
    if (pw !== pw2) { setMsg(t("两次密码不一致")); return; }
    try {
      const r = await post("/api/auth/setup", { admin_name: name.trim(), password: pw }) as Any;
      setToken(r.token as string);
      onDone();
    } catch (e) { setMsg(String((e as Error).message)); }
  };
  return (
    <>
    <div className="row" style={{ justifyContent: "flex-end", gap: 8 }}>
      <div className="theme-menu">
        <button className="btn ghost lang-btn" aria-label={t("语言")} title={t("语言")} onClick={() => { setLangMenuOpen(!langMenuOpen); setThemeMenuOpen(false); }}>
          <span className="lang-on">{lang === "zh" ? "中" : "En"}</span>
        </button>
        {langMenuOpen && (
          <>
            <div className="menu-backdrop" onClick={() => setLangMenuOpen(false)} />
            <div className="menu">
              <button className={lang === "zh" ? "sel" : ""} onClick={() => { setLang("zh"); setLangMenuOpen(false); }} title={t("切换到简体中文")}>
                <span>简体中文</span>
                <span className="menu-check">{lang === "zh" ? "✓" : ""}</span>
              </button>
              <button className={lang === "en" ? "sel" : ""} onClick={() => { setLang("en"); setLangMenuOpen(false); }} title={t("切换到英文")}>
                <span>English</span>
                <span className="menu-check">{lang === "en" ? "✓" : ""}</span>
              </button>
            </div>
          </>
        )}
      </div>
      <div className="theme-menu">
        <button className="btn ghost theme-btn" aria-label={t("主题")} title={t("主题")} onClick={() => { setThemeMenuOpen(!themeMenuOpen); setLangMenuOpen(false); }}>
          <ThemeIcon theme={theme} size={18} />
        </button>
        {themeMenuOpen && (
          <>
            <div className="menu-backdrop" onClick={() => setThemeMenuOpen(false)} />
            <div className="menu">
              {(["light", "dark", "system"] as const).map((v) => (
                <button key={v} className={theme === v ? "sel" : ""} onClick={() => { setTheme(v); setThemeMenuOpen(false); }} title={t("切换到{theme}主题", { theme: v === "light" ? t("亮色") : v === "dark" ? t("暗色") : t("跟随系统") })}>
                  <span className="menu-ico"><ThemeIcon theme={v} /></span>
                  <span>{t(v === "light" ? "亮色" : v === "dark" ? "暗色" : "跟随系统")}</span>
                  <span className="menu-check">{theme === v ? "✓" : ""}</span>
                </button>
              ))}
            </div>
          </>
        )}
      </div>
    </div>
    <div className="auth-wrap">
      <div className="card">
        <div className="auth-title">{t("欢迎使用 CDT 面板")}</div>
        <label className="req">{t("管理员名称 *")}</label>
        <input value={name} onChange={(e) => setName(e.target.value)} placeholder={t("如 管理员")} />
        <label className="req">{t("登录密码 *")}</label>
        <PasswordField value={pw} onChange={setPw} placeholder={t("至少 6 位")} />
        <label className="req">{t("确认密码 *")}</label>
        <PasswordField value={pw2} onChange={setPw2} placeholder={t("再输一次")} />
        {msg && <p style={{ color: "#f87171", marginTop: 12 }}>{msg}</p>}
        <button className="btn" style={{ width: "100%", marginTop: 16 }} onClick={submit} title={t("创建管理员并进入")}>{t("创建管理员并进入")}</button>
        <button className="btn ghost" style={{ width: "100%", marginTop: 8 }} onClick={onSkip} title={t("稍后设置，直接进入")}>{t("稍后设置，直接进入")}</button>
      </div>
    </div>
    <SiteFooter />
    </>
  );
}

// ---------------- 登录页：密码 / 指纹 / Google / GitHub ----------------
function LoginScreen({ info, oauthMsg, onDone, theme, setTheme, accent, setAccent }: { info: Any; oauthMsg: string; onDone: () => void; theme: string; setTheme: (v: string) => void; accent: string; setAccent: (v: string) => void }) {
  const { lang, setLang, t } = useI18n();
  const [themeMenuOpen, setThemeMenuOpen] = useState(false);
  const [langMenuOpen, setLangMenuOpen] = useState(false);

  return (
    <>
      <div className="row" style={{ justifyContent: "flex-end", gap: 8 }}>
        <div className="theme-menu">
          <button className="btn ghost lang-btn" aria-label={t("语言")} title={t("语言")} onClick={() => { setLangMenuOpen(!langMenuOpen); setThemeMenuOpen(false); }}>
            <span className="lang-on">{lang === "zh" ? "中" : "En"}</span>
          </button>
          {langMenuOpen && (
            <>
              <div className="menu-backdrop" onClick={() => setLangMenuOpen(false)} />
              <div className="menu">
                <button className={lang === "zh" ? "sel" : ""} onClick={() => { setLang("zh"); setLangMenuOpen(false); }} title={t("切换到简体中文")}>
                  <span>简体中文</span>
                  <span className="menu-check">{lang === "zh" ? "✓" : ""}</span>
                </button>
                <button className={lang === "en" ? "sel" : ""} onClick={() => { setLang("en"); setLangMenuOpen(false); }} title={t("切换到英文")}>
                  <span>English</span>
                  <span className="menu-check">{lang === "en" ? "✓" : ""}</span>
                </button>
              </div>
            </>
          )}
        </div>
        <div className="theme-menu">
          <button className="btn ghost theme-btn" aria-label={t("主题")} title={t("主题")} onClick={() => { setThemeMenuOpen(!themeMenuOpen); setLangMenuOpen(false); }}>
            <ThemeIcon theme={theme} size={18} />
          </button>
          {themeMenuOpen && (
            <>
              <div className="menu-backdrop" onClick={() => setThemeMenuOpen(false)} />
              <div className="menu">
                {(["light", "dark", "system"] as const).map((v) => (
                  <button key={v} className={theme === v ? "sel" : ""} onClick={() => { setTheme(v); setThemeMenuOpen(false); }} title={t("切换到{theme}主题", { theme: v === "light" ? t("亮色") : v === "dark" ? t("暗色") : t("跟随系统") })}>
                    <span className="menu-ico"><ThemeIcon theme={v} /></span>
                    <span>{t(v === "light" ? "亮色" : v === "dark" ? "暗色" : "跟随系统")}</span>
                    <span className="menu-check">{theme === v ? "✓" : ""}</span>
                  </button>
                ))}
              </div>
            </>
          )}
        </div>
        <button className="btn ghost theme-btn" aria-label={t("退出")} title={t("退出")} onClick={() => { if (window.history.length > 1) window.history.back(); else window.close(); }}>
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
            <path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4" />
            <polyline points="16 17 21 12 16 7" />
            <line x1="21" y1="12" x2="9" y2="12" />
          </svg>
        </button>
      </div>
      <LoginFormCard info={info} oauthMsg={oauthMsg} onDone={onDone} />
      <SiteFooter />
    </>
  );
}

// ---------------- 登录卡片（登录页与登录弹窗共用）：密码 / 指纹 / Google / GitHub ----------------
function LoginFormCard({ info, oauthMsg, onDone, hideTitle }: { info: Any; oauthMsg: string; onDone: () => void; hideTitle?: boolean }) {
  const { t } = useI18n();
  const [username, setUsername] = useState(() => getRememberedUsername());
  const [pw, setPw] = useState("");
  const [remember, setRemember] = useState(true);
  // 自动登录轮询闭包捕获的是首渲染的 loginPwWith，用 ref 跟住最新的勾选状态。
  const rememberRef = useRef(true);
  rememberRef.current = remember;
  const [msg, setMsg] = useState(oauthMsg || "");
  const [busy, setBusy] = useState(false);
  const webauthnSupported = typeof window !== "undefined" && !!window.PublicKeyCredential;
  // 自动填充后自动登录：浏览器自动填充不会触发 React onChange（受控输入的
  // state 还是 ""），且下次渲染会把填充值清空；轮询读输入框的 DOM 值，
  // 一出现就同步到 state 并自动登录。用户一旦在密码框按过键（手动输入/
  // 粘贴），就不再自动登录，避免误触。
  const usernameRef = useRef<HTMLInputElement>(null);
  const pwRef = useRef<HTMLInputElement>(null);
  const userTyped = useRef(false);
  const autoLoginDone = useRef(false);

  const loginPwWith = async (password: string, name?: string) => {
    if (!password) { setMsg(t("请输入密码")); return; }
    const account = (name ?? username).trim();
    if ((info.admin_name as string) && !account) { setMsg(t("请输入管理员账号")); return; }
    setBusy(true); setMsg("");
    try {
      const r = await post("/api/auth/login", { username: account, password }) as Any;
      // 记住账号密码：勾选时账号存 localStorage（下次自动填好）、token 也存
      // localStorage（关闭浏览器后仍登录）；不勾选时不记账号，token 存
      // sessionStorage（关闭浏览器后失效，需重新登录）。密码从不存本地。
      if (rememberRef.current) {
        if (account) setRememberedUsername(account);
        setToken(r.token as string, true);
      } else {
        setRememberedUsername(null);
        setToken(r.token as string, false);
      }
      onDone();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };
  const loginPw = () => loginPwWith(pw);

  useEffect(() => {
    const check = () => {
      if (autoLoginDone.current || userTyped.current) return;
      const uel = usernameRef.current;
      if (uel && uel.value && uel.value !== username) setUsername(uel.value);
      const el = pwRef.current;
      if (el && el.value) {
        autoLoginDone.current = true;
        setPw(el.value);
        loginPwWith(el.value, usernameRef.current?.value || username);
      }
    };
    check();
    const timer = setInterval(check, 300);
    const stop = setTimeout(() => clearInterval(timer), 8000);
    return () => { clearInterval(timer); clearTimeout(stop); };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const loginWebauthn = async () => {
    if (!webauthnSupported) { setMsg(t("当前浏览器不支持指纹登录")); return; }
    setBusy(true); setMsg("");
    try {
      const opts = await post("/api/auth/webauthn/authenticate/begin", {}) as Any;
      const pk: Any = {
        ...opts,
        challenge: b64urlToBuf(opts.challenge),
        allowCredentials: (opts.allowCredentials || []).map((c: Any) => ({ ...c, id: b64urlToBuf(c.id) })),
      };
      const cred = await navigator.credentials.get({ publicKey: pk as PublicKeyCredentialRequestOptions }) as any;
      if (!cred) throw new Error(t("未完成指纹验证"));
      const r = await post("/api/auth/webauthn/authenticate/finish", { credential: credentialToJSON(cred) }) as Any;
      setToken(r.token as string);
      onDone();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };
  return (
    <div className="auth-wrap">
    <div className="card">
      {!hideTitle && (
        <div style={{ display: "flex", alignItems: "center", gap: 10, marginBottom: 12 }}>
          {(info.site_logo as boolean) ? (
            <img src="/api/settings/logo" alt="logo" style={{ height: 36, maxWidth: 120, objectFit: "contain", flex: "none" }} />
          ) : null}
          <div className="auth-title" style={{ margin: 0 }}>{(info.site_name as string) || "CDT 面板"}</div>
        </div>
      )}
      <label className="req">{t("用户名 *")}</label>
      <div className="input-ico">
        <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M20 21v-2a4 4 0 0 0-4-4H8a4 4 0 0 0-4 4v2" /><circle cx="12" cy="7" r="4" /></svg>
        <input ref={usernameRef} value={username} onChange={(e) => setUsername(e.target.value)} placeholder={t("请输入用户名")}
          autoComplete="username" onKeyDown={(e) => { if (e.key === "Enter") pwRef.current?.focus(); }} />
      </div>
      <label className="req">{t("密码 *")}</label>
      <PasswordField value={pw} onChange={setPw} placeholder={t("请输入密码")} inputRef={pwRef} autoComplete="current-password"
        onKeyDown={(e) => { userTyped.current = true; if (e.key === "Enter") loginPw(); }} />
      {msg && <p style={{ color: "#f87171", marginTop: 12 }}>{msg}</p>}
      <label style={{ display: "flex", alignItems: "center", gap: 6, marginTop: 12, cursor: "pointer", fontSize: 14 }}>
        <input type="checkbox" checked={remember} onChange={(e) => setRemember(e.target.checked)} style={{ width: "auto", margin: 0 }} />
        {t("记住账号密码")}
      </label>
      <button className="btn" style={{ width: "100%", marginTop: 16 }} onClick={loginPw} disabled={busy} title={t("登录")}>{t("登录")}</button>
      <div className="auth-divider">{t("或使用以下方式登录")}</div>
      {info.webauthn && (
        <button className="oauth-btn" title={t("指纹登录")} onClick={loginWebauthn} disabled={busy || !webauthnSupported}>
          {t("指纹登录")}{webauthnSupported ? "" : t("（当前浏览器不支持）")}
        </button>
      )}
      <button className="oauth-btn" title={t("使用 Google 登录")} disabled={!info.oauth?.google}
        onClick={() => { window.location.href = "/api/auth/oauth/google/login"; }}>
        <svg width="18" height="18" viewBox="0 0 48 48" aria-hidden="true"><path fill="#FFC107" d="M43.611 20.083H42V20H24v8h11.303C33.654 32.657 29.223 36 24 36c-6.627 0-12-5.373-12-12s5.373-12 12-12c3.059 0 5.842 1.154 7.961 3.039l5.657-5.657C34.046 6.053 29.268 4 24 4 12.955 4 4 12.955 4 24s8.955 20 20 20 20-8.955 20-20c0-1.341-.138-2.65-.389-3.917z"/><path fill="#FF3D00" d="M6.306 14.691l6.571 4.819C14.655 15.108 18.961 12 24 12c3.059 0 5.842 1.154 7.961 3.039l5.657-5.657C34.046 6.053 29.268 4 24 4 16.318 4 9.656 8.337 6.306 14.691z"/><path fill="#4CAF50" d="M24 44c5.166 0 9.86-1.977 13.409-5.192l-6.19-5.238C29.211 35.091 26.715 36 24 36c-5.202 0-9.619-3.317-11.283-7.946l-6.522 5.025C9.505 39.556 16.227 44 24 44z"/><path fill="#1976D2" d="M43.611 20.083H42V20H24v8h11.303c-.792 2.237-2.231 4.166-4.087 5.571.001-.001.002-.001.003-.002l6.19 5.238C36.971 39.205 44 34 44 24c0-1.341-.138-2.65-.389-3.917z"/></svg>
        {t("使用 Google 登录")}
      </button>
      <button className="oauth-btn" title={t("使用 GitHub 登录")} disabled={!info.oauth?.github}
        onClick={() => { window.location.href = "/api/auth/oauth/github/login"; }}>
        <svg width="18" height="18" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27s1.36.09 2 .27c1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8z"/></svg>
        {t("使用 GitHub 登录")}
      </button>
    </div>
    </div>
  );
}

// ---------------- 分组卡片：模式按键 + 参数表单（无 prompt） ----------------
function GroupCard({ g, settings, accounts, domains, dotEl, run, setMsg, showSettings, onToggleSettings, dragProps: gDragProps, dragOver, dragging }: {
  g: Any; settings: Any; accounts: Any[]; domains: Any[];
  dotEl: (dot: string | undefined, title?: string) => JSX.Element;
  run: (fn: () => Promise<unknown>, ok: string) => Promise<void>;
  setMsg: (s: string) => void;
  showSettings: boolean; onToggleSettings: () => void;
  dragProps?: Any; dragOver?: boolean; dragging?: boolean;
}) {
  const { lang, t } = useI18n();
  const [gName, setGName] = useState(g.name as string);
  // 自定义间隔：后端存的一律是分钟；自定义分钟数 >0 时间隔选“自定义”（值 0）
  const _gcm = Number(g.custom_interval_minutes ?? 0) || 0;
  const _gcu = _gcm > 0 && _gcm % 1440 === 0 ? "day" : _gcm > 0 && _gcm % 60 === 0 ? "hour" : "minute";
  const _gih = Number(g.interval_hours ?? settings.interval_hours ?? 6) || 6;
  // 定时轮巡是否跟随系统：三项时间参数全为空即跟随系统（后端 NULL=继承全局）
  const timeFollowGlobal = g.interval_hours == null && g.custom_interval_minutes == null && g.interval_start_time == null;
  // 轮巡周期五选一：跟随系统 / 3/6/12/自定义；把已取消的 1/2/4/24 小时映射到最近的保留值
  const [interval, setInterval] = useState(timeFollowGlobal ? "follow" : _gcm > 0 ? "0" : ["3", "6", "12"].includes(String(_gih)) ? String(_gih) : _gih <= 2 ? "3" : _gih <= 4 ? "6" : "12");
  const [custUnit, setCustUnit] = useState(_gcu);
  const [custVal, setCustVal] = useState(String(_gcu === "day" ? _gcm / 1440 : _gcu === "hour" ? _gcm / 60 : _gcm));
  const [startTime, setStartTime] = useState((g.interval_start_time as string) || "00:00:00");
  // 轮巡周期自定义对话框：点“自定义”弹出，保存后隐藏，再点又弹出。
  const [showIntervalCustom, setShowIntervalCustom] = useState(false);
  const [diffMode, setDiffMode] = useState((g.switch_diff_mode ?? settings.switch_diff_mode ?? "percent") as string);
  const [diffPct, setDiffPct] = useState(String(g.switch_diff_pct ?? settings.switch_diff_pct ?? 10));
  const [diffGb, setDiffGb] = useState(String(g.switch_diff_gb ?? settings.switch_diff_gb ?? 10));
  // 切换时间（分钟）：后端存分钟；30/60/90 为预设，0=自定义；未填默认 30。
  // 分组未填时显示全局值（跟随系统时面板里看到的就是实际生效值）。
  const _gdm = Number(g.dynamic_interval_minutes ?? (settings as Any)?.dynamic_interval_minutes ?? 0) || 0;
  const [dynInterval, setDynInterval] = useState(g.dynamic_interval_minutes == null ? "follow" : "0");
  const [dynCustVal, setDynCustVal] = useState(String(_gdm > 0 ? _gdm : 30));
  const [showDynCustom, setShowDynCustom] = useState(false);
  const [dynCustomVal, setDynCustomVal] = useState("");
  // 分组级阈值策略：空=跟随系统
  const [gExcl, setGExcl] = useState((g.exclusion_action as string) ?? "");
  const [gRecovery, setGRecovery] = useState((g.recovery_action as string) ?? "");
  // 分组级闲时动作：空=跟随系统
  const [gIdle, setGIdle] = useState((g.idle_action as string) ?? "");
  // 负载均衡是否跟随系统：相关参数全为空即跟随系统（后端 NULL=继承全局）
  const lbFollowGlobal = g.switch_diff_mode == null && g.switch_diff_pct == null && g.switch_diff_gb == null && g.dynamic_interval_minutes == null;
  // 运行模式的有效值：分组未填（跟随系统）时继承全局；全局默认 both
  // （定时轮巡 + 负载均衡都启用），both 时时间与负载两段参数都显示
  const _gsm = (((settings as Any)?.switch_mode as string) || "both").toLowerCase();
  const effMode = (g.switch_mode as string | null) ?? (["time", "load_balance", "dynamic", "both"].includes(_gsm) ? _gsm : "both");
  // 分组设置区是否展开（卡片右上角 ⚙ 开关，默认收起；状态在父级，见 App）
  const dom = domains.find((d) => d.group_id === g.id);

  // 分组参数自动保存：改动即存，不用点保存
  const savePatch = (patch: Any, okMsg?: string) => run(() => put(`/api/groups/${g.id}`, patch), okMsg || t("已保存成功"));
  // 分组内成员：与“选择成员实例”区同一口径（group_ids 多对多）
  const members = accounts.filter((a) => { const gids = ((a.group_ids as number[] | undefined) ?? ([a.group_id] as number[])).map(Number); return gids.includes(g.id as number); });
  // 分组 DDNS 开关在卡片右上角（标题行，⚙ 左边）；开=取消暂停，调度把域名
  // 指向分组 IP 池当前工作的实例 IP；关=暂停分组，域名指向 0.0.0.0、不分配
  // 实例（后端 engine.py 已是这个逻辑）。刷新/重启按钮已取消；启动/停机合并
  // 成这一个开关。删除分组是设置区最下面的红色垃圾桶图标（带确认），
  // 只在点开 ⚙ 设置时显示，卡片上不显示。
  const [gBusy, setGBusy] = useState(false);
  const ddnsOn = !g.paused;
  const toggleDdns = async (on: boolean) => {
    if (gBusy) return;
    if (!on && !confirm(t("关闭分组 {name} 的 DDNS？域名将指向 0.0.0.0", { name: g.name }))) return;
    setGBusy(true);
    try {
      await run(() => put(`/api/groups/${g.id}`, { paused: on ? 0 : 1 }),
        on ? t("DDNS 已开启") : t("DDNS 已关闭，域名指向 0.0.0.0"));
    } finally { setGBusy(false); }
  };
  // 自定义间隔单位换算：后端存的一律是分钟；分钟 1 / 小时 60 / 天 1440
  const custMult = (u: string) => (u === "day" ? 1440 : u === "hour" ? 60 : 1);
  const fmtCust = (v: number) => String(Number.isInteger(v) ? v : Math.round(v * 100) / 100);
  const changeCustUnit = (u: string) => {
    const mins = (parseFloat(custVal) || 0) * custMult(custUnit);
    setCustUnit(u);
    setCustVal(fmtCust(mins / custMult(u)));
  };

  return (
    <div className="card" style={{ marginBottom: 12, cursor: showSettings ? "default" : "grab", ...(dragOver ? { outline: "2px solid var(--accent)", outlineOffset: 2 } : {}), ...(dragging ? { opacity: 0.5 } : {}) }} {...(showSettings ? {} : (gDragProps || {}))}>
      <div className="row"><b style={{ fontSize: 16 }}>{g.name as string}</b>
        {/* 模式标签显示顶层模式：跟随系统时显示全局的运行模式（不是“跟随系统”），
            动态是负载均衡的子模式，顶栏显示负载均衡（与顶层 Seg 同款映射：
            time→定时轮巡，其余→负载均衡）；动态模式只在下面的负载均衡
            切换方式里显示。服务器卡片与域名表格的模式标签仍显示具体模式
            （动态模式/百分比/固定流量），见 groupModeLabel。 */}
        <span className="pill">{effMode === "time" ? t("定时轮巡") : t("负载均衡")}</span>
        <span className="spacer" />
        <span title={ddnsOn ? t("DDNS 已开启") : t("DDNS 已关闭")} style={{ display: "inline-flex", alignItems: "center" }}><Toggle checked={ddnsOn} onChange={(v) => void toggleDdns(v)} label={ddnsOn ? t("DDNS 已开启") : t("DDNS 已关闭")} /></span>
        <button className="icon-btn blue" title={t("分组设置")} onClick={onToggleSettings}><Ico label={t("分组设置")}><circle cx="12" cy="12" r="3" /><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z" /></Ico></button>
      </div>
      {showSettings && (<>
      <div style={{ marginTop: 12, paddingLeft: "2em" }}>
        <label className="req">{t("分组名称 *")}</label>
        <input value={gName} onChange={(e) => setGName(e.target.value)} onBlur={() => {
          const nm = gName.trim();
          if (!nm) { setGName(g.name as string); setMsg(t("请填写分组名")); return; }
          if (nm === g.name) return;
          savePatch({ name: nm }, t("已保存成功"));
        }} />
      </div>
      <div style={{ marginTop: 12, paddingLeft: "2em" }}>
        <label className="lbl">{t("运行模式")}</label>
        {/* 顶层三项：定时轮巡 / 负载均衡 / 跟随系统；动态模式在下面的负载均衡
            切换方式里选，动态分组顶栏显示负载均衡（动态是负载均衡的子模式）。
            选跟随系统即清空 switch_mode（继承全局切换模式）。 */}
        <Seg value={(g.switch_mode == null ? "follow" : g.switch_mode === "time" ? "time" : "load_balance")} options={[
          { value: "time", label: t("定时轮巡") },
          { value: "load_balance", label: t("负载均衡") },
          { value: "follow", label: t("跟随系统"), title: t("运行模式继承全局设置") },
        ]} onChange={(m) => run(() => put(`/api/groups/${g.id}`, { switch_mode: m === "follow" ? null : m }), t("已切换模式"))} />
      </div>
      {/* 运行模式的有效值：分组未填（跟随系统）时继承全局；全局默认 both
          （定时轮巡 + 负载均衡都启用），both 时时间与负载两段参数都显示。
          选“跟随系统”时下面的参数框体（定时轮巡 / 负载均衡 / 阈值动作 /
          阈值恢复）都不显示，设置区只留分组名称、运行模式与删除分组。 */}
      {g.switch_mode !== null && (<>
      {(effMode === "time" || effMode === "both") && (
        <div style={{ marginTop: 12 }}>
          {/* 定时轮巡的轮巡周期五选一：跟随系统 / 3/6/12 小时 / 自定义，
              与全局设置的轮巡周期同一排版，只多一个跟随系统。选跟随系统即
              清空三项时间参数（继承全局）；从跟随系统切出来时，先把全局的
              时间值填入（间隔、单位、开始时间），再按所选项保存。选自定义后
              数值输入直接跟在选项下面（数字 + 分钟/小时/天，可编辑），不再另
              起“自定义间隔”行。 */}
          <label className="lbl" style={{ paddingLeft: "2em" }}>{t("轮巡周期")}</label>
          <div style={{ paddingLeft: "2em" }}><Seg value={interval} options={[
            { value: "follow", label: t("跟随系统"), title: t("定时轮巡参数继承全局设置") },
            { value: "3", label: t("3 小时") },
            { value: "6", label: t("6 小时") }, { value: "12", label: t("12 小时") },
            { value: "0", label: t("自定义"), sub: interval === "0" && (parseFloat(custVal) || 0) > 0 ? `${custVal} ${custUnit === "day" ? t("天") : custUnit === "hour" ? t("小时") : t("分钟")}` : undefined },
          ]} onChange={(v) => {
            if (v === "follow") { setInterval("follow"); savePatch({ interval_hours: null, custom_interval_minutes: null, interval_start_time: null }); return; }
            const wasFollow = interval === "follow";
            const gcmins = Number(settings.custom_interval_minutes ?? 0) || 0;
            const gu = gcmins > 0 && gcmins % 1440 === 0 ? "day" : gcmins > 0 && gcmins % 60 === 0 ? "hour" : "minute";
            const effCustVal = wasFollow ? String(gu === "day" ? gcmins / 1440 : gu === "hour" ? gcmins / 60 : gcmins) : custVal;
            const effCustUnit = wasFollow ? gu : custUnit;
            const effStart = wasFollow ? ((settings.interval_start_time as string) || "00:00:00") : startTime;
            if (wasFollow) { setCustUnit(effCustUnit); setCustVal(effCustVal); setStartTime(effStart); }
            // 点“自定义”只弹对话框（先把全局值填入输入框），不立即存；
            // 保存时再把“自定义”选上并存入。
            if (v === "0") { setShowIntervalCustom(true); return; }
            setInterval(v); savePatch({ interval_hours: Number(v) || 6, custom_interval_minutes: 0, interval_start_time: effStart });
          }} />
            {showIntervalCustom && (
              <CustomValueDialog title={t("自定义轮巡周期")} label={t("自定义间隔")} cancel={t("取消")} ok={t("确定")}
                onSave={() => { setInterval("0"); savePatch({ interval_hours: 6, custom_interval_minutes: Math.round((parseFloat(custVal) || 0) * custMult(custUnit)), interval_start_time: startTime }); setShowIntervalCustom(false); }}
                onClose={() => setShowIntervalCustom(false)}>
                <div className="row" style={{ alignItems: "center" }}>
                  <input type="number" min={0} value={custVal} onChange={(e) => setCustVal(e.target.value)} style={{ width: "100%", maxWidth: 120 }} />
                  <Seg value={custUnit} options={[
                    { value: "minute", label: t("分钟") },
                    { value: "hour", label: t("小时") },
                    { value: "day", label: t("天") },
                  ]} onChange={changeCustUnit} />
                </div>
              </CustomValueDialog>)}
          </div>
          {interval !== "follow" && (<>
          <div style={{ marginTop: 12 }}>
            <label className="lbl" style={{ paddingLeft: "2em" }}>{t("开始时间")}</label>
            <div style={{ paddingLeft: "2em" }}><input type="time" step="1" value={startTime} onChange={(e) => setStartTime(e.target.value)} onBlur={() => savePatch({ interval_start_time: startTime || "00:00:00" })} /></div>
          </div>
          </>)}
        </div>
      )}
      {effMode !== "time" && (
        <div style={{ marginTop: 12 }}>
          {/* 负载均衡的切换方式四选一：百分比（%） / 固定流量（GB） / 动态模式 /
              跟随系统，与全局设置同一排版，只多一个跟随系统；父级“负载均衡”
              字已取消，只留子标签。选跟随系统即清空负载均衡参数（继承全局），
              选其它三项即切到自定义。从跟随系统切到百分比/固定流量时，把全局
              的差值填入；已是自定义时只改模式，保留已填的差值。 */}
          <label className="lbl"><span style={{ paddingLeft: "2em" }}>{t("切换模式")}</span></label>
          <div style={{ paddingLeft: "2em" }}><Seg value={(lbFollowGlobal ? "follow" : g.switch_mode === "dynamic" ? "dynamic" : diffMode) as string} options={[
            { value: "percent", label: t("百分比（%）"), title: t("使用率差值 ≥ 阀值% 时，切到剩余流量最多的服务器") },
            { value: "gb", label: t("固定流量（GB）"), title: t("已用流量差值 ≥ 阀值 GB 时，切到剩余流量最多的服务器") },
            { value: "dynamic", label: t("动态模式"), title: t("每到间隔切到剩余流量最多的服务器，不看流量差值") },
            { value: "follow", label: t("跟随系统"), title: t("负载均衡参数继承全局设置") },
          ]} onChange={(m) => {
            if (m === "follow") { savePatch({ switch_diff_mode: null, switch_diff_pct: null, switch_diff_gb: null, dynamic_interval_minutes: null }); }
            else if (m === "dynamic") { savePatch({ switch_mode: "dynamic" }); }
            else {
              setDiffMode(m);
              const patch: Any = { switch_mode: "load_balance", switch_diff_mode: m };
              if (lbFollowGlobal) { patch.switch_diff_pct = Number(settings.switch_diff_pct ?? 10) || 10; patch.switch_diff_gb = Number(settings.switch_diff_gb ?? 10) || 10; }
              savePatch(patch);
            }
          }} /></div>
          {!lbFollowGlobal && g.switch_mode !== "dynamic" && (
            <div>
              <div className="form2" style={{ marginTop: 12 }}>
                {diffMode === "percent" ? (
                  <div><label className="lbl"><span style={{ paddingLeft: "2em" }}>{t("切换阀值（%）")}</span></label><div style={{ paddingLeft: "2em" }}><input type="number" min={1} value={diffPct} onChange={(e) => setDiffPct(e.target.value)} onBlur={() => savePatch({ switch_diff_pct: Number(diffPct) || 10 })} /></div></div>
                ) : (
                  <div><label className="lbl"><span style={{ paddingLeft: "2em" }}>{t("切换阀值（GB）")}</span></label><div style={{ paddingLeft: "2em" }}><input type="number" min={1} value={diffGb} onChange={(e) => setDiffGb(e.target.value)} onBlur={() => savePatch({ switch_diff_gb: Number(diffGb) || 10 })} /></div></div>
                )}
              </div>
            </div>
          )}
          {/* 动态模式的切换间隔两选一：跟随系统 / 自定义。选自定义弹对话框改
              分钟数（最少 30），确认后保存，取消不改；对话框打开时显示当前值。
              30/60/90 预设已取消。 */}
          {effMode === "dynamic" && (
            <div style={{ marginTop: 12 }}>
              <div className="form2">
                <div><label className="lbl" style={{ paddingLeft: "2em" }}>{t("切换时间")}</label>
                  <div style={{ paddingLeft: "2em" }}><Seg value={dynInterval} options={[
                    { value: "follow", label: t("跟随系统"), title: t("切换时间继承全局设置") },
                    { value: "0", label: t("自定义"), sub: dynInterval === "0" && (Number(dynCustVal) || 0) > 0 ? `${dynCustVal} ${t("分钟")}` : undefined },
                  ]} onChange={(v) => {
                    if (v === "follow") { setDynInterval("follow"); savePatch({ dynamic_interval_minutes: null }); return; }
                    setDynCustomVal(String(Math.max(30, Number(dynCustVal) || 30)));
                    setShowDynCustom(true);
                  }} /></div></div>
              </div>
              {showDynCustom && (
                <CustomValueDialog title={t("自定义切换时间")} label={t("间隔（分钟，最少 30）")} cancel={t("取消")} ok={t("确定")}
                  onSave={() => { const v = Math.max(30, Number(dynCustomVal) || 30); setDynCustVal(String(v)); setDynInterval("0"); savePatch({ dynamic_interval_minutes: v }); setShowDynCustom(false); }}
                  onClose={() => setShowDynCustom(false)}>
                  <input type="number" min={30} value={dynCustomVal} onChange={(e) => setDynCustomVal(e.target.value)} style={{ width: "100%", maxWidth: 120 }} />
                </CustomValueDialog>
              )}
              <div style={{ color: "var(--accent)", fontSize: 12, marginTop: 6, paddingLeft: "2em" }}>{t("每到间隔切到剩余流量最多的服务器，不看流量差值。")}</div>
            </div>
          )}
        </div>
      )}
      <div style={{ marginTop: 12, paddingLeft: "2em" }}>
        <label className="lbl">{t("闲时动作")}</label>
        <Seg value={gIdle} options={[
          { value: "", label: t("跟随系统") },
          { value: "none", label: t("不处理"), title: t("不处理：未在服务的实例保持运行（现有行为）") },
          { value: "stop_charging", label: t("节省停机"), title: t("未在服务的实例闲时节省停机，切换前提前拉起") },
          { value: "stop", label: t("停机"), title: t("未在服务的实例闲时停机，切换前提前拉起") },
        ]} onChange={(v) => { setGIdle(v); savePatch({ idle_action: v }); }} />
      </div>
      <div style={{ marginTop: 12, paddingLeft: "2em" }}>
        <label className="lbl">{t("阈值动作")}</label>
        <Seg value={gExcl} options={[
          { value: "", label: t("跟随系统") },
          { value: "none", label: t("踢出DDNS"), title: t("只踢出 DDNS，实例继续运行，不停机") },
          { value: "stop_charging", label: t("节省停机"), title: t("停机并停止计费，节省费用") },
          { value: "stop", label: t("停机"), title: t("普通停机，停机后继续计费") },
        ]} onChange={(v) => { setGExcl(v); savePatch({ exclusion_action: v }); }} />
      </div>
      <div style={{ marginTop: 12, paddingLeft: "2em" }}>
        <label className="lbl">{t("阈值恢复")}</label>
        <Seg value={gRecovery} options={[
          { value: "", label: t("跟随系统") },
          { value: "start", label: t("恢复时拉起"), title: t("流量恢复后自动拉起实例") },
          { value: "keep_stopped", label: t("恢复入池但保持停机"), title: t("流量恢复后重新加入轮巡，但保持停机") },
        ]} onChange={(v) => { setGRecovery(v); savePatch({ recovery_action: v }); }} />
      </div>
      </>)}
      </>)}
      <h3 style={{ marginTop: 12, paddingLeft: "2em", fontSize: 14 }}>{t("选择成员实例")}</h3>
      <div className="seg member-grid" style={{ paddingLeft: "2em" }}>
        {accounts.map((a) => {
          // 多对多：同一台实例可同时选进多个分组；选中=属于本分组，参与本组 DDNS
          const gids = ((a.group_ids as number[] | undefined) ?? ([a.group_id] as number[])).map(Number);
          const on = gids.includes(g.id as number);
          const next = on ? gids.filter((x) => x !== g.id) : [...gids, g.id as number];
          // 成员按钮状态（见 groupMemberDot）：未选中且全局状态是在线/
          // 启动中/排队中时显示灰点标“离队”；选中与否只看边框
          // （选中=蓝框，未选=灰框）。未被任何分组选中的实例，后端
          // status_dot/status_label 本身就是灰点/离队，全站统一。
          const { dot: mDot, leftGroup } = groupMemberDot(on, a.status_dot);
          const mLabel = leftGroup ? t("离队") : (a.status_label ? trStatus(a.status_label, lang) : (a.instance_status || t("未知")));
          return (
            <button key={a.id as number} className={(on ? "seg-on " : "") + "member-btn"}
              title={`${mLabel}${a.public_ip ? " · " + (a.public_ip as string) : ""}${a.usage_rate != null ? " · " + a.usage_rate + "%" : ""}`}
              onClick={() => run(() => put(`/api/accounts/${a.id}`, { group_ids: next, ...(on ? {} : { ddns_enabled: 1 }) }), on ? t("已从分组移除 {name}", { name: a.name }) : t("{name} 已加入分组", { name: a.name }))}>
              {dotEl(mDot, leftGroup ? t("离队") : (a.status_detail || a.status_label || ""))}<span className="member-text"><span className="member-name">{a.name as string}</span><span className="member-ip">{maskIp(a.public_ip)}</span></span>
            </button>
          );
        })}
      </div>
      <h3 style={{ marginTop: 12, paddingLeft: "2em", fontSize: 14 }}>{t("域名选择")}</h3>
      <div className="seg member-grid" style={{ paddingLeft: "2em" }}>
        {domains.map((d) => {
          const on = dom && (d.id as number) === (dom.id as number);
          return (
            <button key={d.id as number} className={(on ? "seg-on " : "") + "domain-btn"}
              title={(d.current_ip as string) || t("未分配")}
              onClick={() => run(() => post(`/api/groups/${g.id}/bind-domain`, { domain_id: d.id }), t("已选择域名 {name}", { name: d.name }))}>
              <span className="domain-name">{d.name as string}</span>
            </button>
          );
        })}
      </div>
      {showSettings && (
      <div className="row" style={{ justifyContent: "flex-end", marginTop: 12 }}>
        <button className="icon-btn danger" title={t("删除分组")}
          onClick={() => { if (confirm(t("删除分组 {name}？须先移走其账户/域名。", { name: g.name }))) run(() => del(`/api/groups/${g.id}`), t("已删除")); }}>
          <Ico label={t("删除分组")}><polyline points="3 6 5 6 21 6" /><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /><line x1="10" y1="11" x2="10" y2="17" /><line x1="14" y1="11" x2="14" y2="17" /></Ico>
        </button>
      </div>
      )}
    </div>
  );
}

// ---------------- 通知渠道卡片：Email / Telegram 各一个框体 ----------------
// 左上角依次列排列启用按键（选中蓝、未选灰）；每日财报设置与测试都放在框体内；
// ---------------- 推送时间卡片（通知设置最上面）：推送时间，二个渠道共用 ----------------
function DailyReportCard({ drTime, setDrTime, saveSettings, showError }: {
  drTime: string;
  setDrTime: (v: string) => void;
  saveSettings: (patch: Any) => Promise<void>;
  showError: (s: string) => void;
}) {
  const { t } = useI18n();
  const saved = (drTime || "00:00").slice(0, 5);
  // 推送时间手动输入：失焦/回车时校验 HH:MM，合法才保存；非法恢复原值并提示。
  const commitTime = (el: HTMLInputElement) => {
    const v = el.value.trim();
    if (v === saved) return;
    if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(v)) {
      el.value = saved;
      showError(t("时间格式不正确，请用 HH:MM，例如 08:15"));
      return;
    }
    setDrTime(v);
    saveSettings({ daily_report_time: v });
  };
  return (
    <div className="card"><h2>{t("推送时间")}</h2>
      <div style={{ paddingLeft: "2em" }}>
        <div style={{ marginTop: 12 }}>
          <label>{t("时间设置")}</label>
          <input key={saved} defaultValue={saved} inputMode="numeric" placeholder="HH:MM" style={{ maxWidth: 160 }}
            onChange={(e) => { e.currentTarget.value = formatTimeInput(e.currentTarget.value); }}
            onBlur={(e) => commitTime(e.currentTarget)}
            onKeyDown={(e) => { if (e.key === "Enter") (e.target as HTMLInputElement).blur(); }} />
        </div>
      </div>
    </div>
  );
}

// 发送测试按键在框体右下角。
function ChannelCard({ kind, settings, saveSettings, run }: {
  kind: "email" | "telegram";
  settings: Any;
  saveSettings: (patch: Any) => Promise<void>;
  run: (fn: () => Promise<unknown>, ok: string) => Promise<void>;
}) {
  const { t } = useI18n();
  const isEmail = kind === "email";
  const enabled = (isEmail ? settings.email_enabled : settings.telegram_enabled) === "1";
  const title = isEmail ? "E-Mail" : "Telegram";
  const saveConfig = () => {
    if (isEmail) {
      const emPass = (document.getElementById("em-pass") as HTMLInputElement)?.value || "";
      return saveSettings({
        email_smtp_host: (document.getElementById("em-host") as HTMLInputElement)?.value ?? "",
        email_smtp_port: (document.getElementById("em-port") as HTMLInputElement)?.value ?? "465",
        email_user: (document.getElementById("em-user") as HTMLInputElement)?.value ?? "",
        email_to: (document.getElementById("em-to") as HTMLInputElement)?.value ?? "",
        ...(emPass && emPass !== SECRET_MASK ? { email_password: emPass } : {}),
      });
    } else {
      const tgTok = (document.getElementById("tg-token") as HTMLInputElement)?.value || "";
      return saveSettings({
        telegram_chat_id: (document.getElementById("tg-chat") as HTMLInputElement)?.value ?? "",
        ...(tgTok && tgTok !== SECRET_MASK ? { telegram_token: tgTok } : {}),
      });
    }
  };
  // 通知渠道配置改完失焦即存
  const saveAll = async () => {
    await saveConfig();
  };
  // 测试发送：后端返回 sent（实际发出的渠道）与 errors（失败原因）；
  // 该渠道没发出去时抛错，让外层的 run 显示真实原因，而不是“已发送”。
  const testSend = async (url: string, body: Any) => {
    const res: Any = await post(url, body);
    const sent: string[] = res?.sent || [];
    if (!sent.includes(kind)) {
      const err = res?.errors?.[kind];
      throw new Error(err || t("发送失败：该渠道未启用或未配置"));
    }
    return res;
  };
  return (
    <div className="card">
      <div className="row"><h3 style={{ margin: 0 }}>{title}</h3><span className="spacer" />
        <Toggle checked={enabled} label={t("{title}启用", { title })}
          onChange={(v) => saveSettings(isEmail ? { email_enabled: v ? "1" : "0" } : { telegram_enabled: v ? "1" : "0" })} />
      </div>
      {isEmail ? (
        <div style={{ marginTop: 12, paddingLeft: "2em" }}>
          <label>{t("SMTP 服务器")}</label><input id="em-host" defaultValue={String(settings.email_smtp_host ?? "")} placeholder="smtp.example.com" onBlur={saveAll} />
          <label>{t("SMTP 端口")}</label><input id="em-port" defaultValue={String(settings.email_smtp_port ?? 465)} onBlur={saveAll} />
          <label>{t("发件邮箱")}</label><input id="em-user" defaultValue={String(settings.email_user ?? "")} placeholder="sender@example.com" onBlur={saveAll} />
          <label>{t("SMTP 密码")}</label><input type="password" id="em-pass" key={String(settings.email_configured)} defaultValue={settings.email_configured ? SECRET_MASK : ""} placeholder={t("留空保持不变")} onFocus={secretFocus} onBlur={(e) => { secretBlurRestore(e, Boolean(settings.email_configured)); saveAll(); }} />
          <label>{t("收件邮箱")}</label><input id="em-to" defaultValue={String(settings.email_to ?? "")} placeholder="receiver@example.com" onBlur={saveAll} />
        </div>
      ) : (
        <div style={{ marginTop: 12, paddingLeft: "2em" }}>
          <label>Bot Token</label><input type="password" id="tg-token" key={String(settings.telegram_configured)} defaultValue={settings.telegram_configured ? SECRET_MASK : ""} placeholder={t("留空保持不变")} onFocus={secretFocus} onBlur={(e) => { secretBlurRestore(e, Boolean(settings.telegram_configured)); saveAll(); }} />
          <label>Chat ID</label><input id="tg-chat" defaultValue={String(settings.telegram_chat_id ?? "")} placeholder={t("如 123456789")} onBlur={saveAll} />
          <div className="row" style={{ marginTop: 12 }}>
            <span>{t("机器人控制")}</span><span className="spacer" />
            <Toggle checked={settings.bot_enabled === "1"} label={t("机器人控制")}
              onChange={(v) => saveSettings({ bot_enabled: v ? "1" : "0" })} />
          </div>
          <p className="muted">{t("开启后可用 Telegram 机器人控制实例，仅绑定 Chat ID 可用。")}</p>
        </div>
      )}
      <div className="row" style={{ justifyContent: "flex-end", marginTop: 12, gap: 6 }}>
        {!isEmail && (
          <button className="btn ghost" onClick={() => run(async () => {
            const res: Any = await get("/api/notify/telegram-check");
            const steps: Any[] = res?.steps || [];
            const bad = steps.find((s: Any) => !s.ok);
            if (bad) throw new Error(`${bad.name}：${bad.detail}`);
            return res;
          }, t("Telegram 连接正常"))} title={t("检测连接")}>{t("检测连接")}</button>
        )}
        <button className="btn ghost" onClick={() => run(() => testSend("/api/notify/test-daily", { channel: kind }), t("测试已发送到{title}", { title }))} title={t("向该渠道发送一条测试通知")}>{t("发送测试")}</button>
        <button className="btn" onClick={() => run(() => testSend("/api/notify/send-daily", { channel: kind }), t("日报已手动推送到{title}", { title }))} title={t("立即向该渠道推送今日日报")}>{t("立即推送")}</button>
      </div>
    </div>
  );
}

// ---------------- 登录与安全卡片（全局设置页）：改密码 / 注册指纹 / OAuth 配置 ----------------
function LoginSecurity({ saveSettings, settings, setMsg }: {
  settings: Any;
  saveSettings: (patch: Any) => Promise<void>;
  setMsg: (s: string) => void;
}) {
  const { lang, t } = useI18n();
  const [curPw, setCurPw] = useState("");
  const [newPw, setNewPw] = useState("");
  const [creds, setCreds] = useState<Any[]>([]);
  const [busy, setBusy] = useState(false);
  const [secMsg, setSecMsg] = useState("");
  const [credsError, setCredsError] = useState("");
  const [bound, setBound] = useState<{ google: boolean; github: boolean }>({
    google: !!settings.google_oauth_bound, github: !!settings.github_oauth_bound,
  });
  const loadCreds = async () => {
    try { setCreds(await get("/api/auth/webauthn/list") as Any[]); setCredsError(""); }
    catch (e) { setCreds([]); setCredsError(String((e as Error).message)); }
  };
  useEffect(() => { loadCreds(); }, []);

  const changePw = async () => {
    if (newPw.length < 6) { setSecMsg(t("新密码至少 6 位")); return; }
    setBusy(true); setSecMsg("");
    try {
      await post("/api/auth/change-password", { current_password: curPw, new_password: newPw });
      setCurPw(""); setNewPw(""); setSecMsg(t("密码已修改"));
    } catch (e) { setSecMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  const registerFingerprint = async () => {
    if (!window.PublicKeyCredential) { setSecMsg(t("当前浏览器不支持指纹登录")); return; }
    setBusy(true); setSecMsg("");
    try {
      const opts = await post("/api/auth/webauthn/register/begin", {}) as Any;
      const pk: Any = {
        ...opts,
        challenge: b64urlToBuf(opts.challenge),
        user: { ...opts.user, id: b64urlToBuf(opts.user.id) },
        excludeCredentials: (opts.excludeCredentials || []).map((c: Any) => ({ ...c, id: b64urlToBuf(c.id) })),
      };
      const cred = await navigator.credentials.create({ publicKey: pk as PublicKeyCredentialCreationOptions }) as any;
      if (!cred) throw new Error(t("未完成指纹注册"));
      await post("/api/auth/webauthn/register/finish", { credential: credentialToJSON(cred), label: t("指纹") });
      await loadCreds();
      setSecMsg(t("指纹已注册，下次登录可用指纹登录"));
    } catch (e) { setSecMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  const saveGoogleOAuth = () => {
    const patch: Any = {
      google_oauth_client_id: (document.getElementById("oauth-google-id") as HTMLInputElement)?.value ?? "",
    };
    const gsec = (document.getElementById("oauth-google-secret") as HTMLInputElement)?.value || "";
    if (gsec && gsec !== SECRET_MASK) patch.google_oauth_client_secret = gsec;
    saveSettings(patch);
    setMsg(t("已保存成功"));
  };

  const saveGithubOAuth = () => {
    const patch: Any = {
      github_oauth_client_id: (document.getElementById("oauth-github-id") as HTMLInputElement)?.value ?? "",
    };
    const hsec = (document.getElementById("oauth-github-secret") as HTMLInputElement)?.value || "";
    if (hsec && hsec !== SECRET_MASK) patch.github_oauth_client_secret = hsec;
    saveSettings(patch);
    setMsg(t("已保存成功"));
  };

  const unbindOAuth = async (provider: "google" | "github") => {
    if (!confirm(t("解绑后该渠道需要重新登录绑定，确定解绑吗？"))) return;
    setBusy(true); setSecMsg("");
    try {
      await post(`/api/auth/oauth/${provider}/unbind`, {});
      setBound({ ...bound, [provider]: false });
      setSecMsg(t("已解绑"));
    } catch (e) { setSecMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  return (
    <div className="card"><h2>{t("登录与安全")}</h2>
      <h3 style={{ marginTop: 12, paddingLeft: "2em", fontSize: 14 }}>{t("修改密码")}</h3>
      <div style={{ paddingLeft: "2em" }}><div className="form2">
        <div><label>{t("当前密码")}</label><input type="password" value={curPw} onChange={(e) => setCurPw(e.target.value)} placeholder={t("首次设置留空")} /></div>
        <div><label>{t("新密码")}</label><input type="password" value={newPw} onChange={(e) => setNewPw(e.target.value)} placeholder={t("至少 6 位")} /></div>
      </div>
      <div className="row" style={{ marginTop: 8 }}>
        <button className="btn" onClick={changePw} disabled={busy} title={t("修改密码")}>{t("修改密码")}</button>
      </div></div>
      <h3 style={{ marginTop: 20, paddingLeft: "2em", fontSize: 14 }}>{t("指纹登录")}</h3>
      <div className="row" style={{ paddingLeft: "2em" }}>
        <button className="btn" onClick={registerFingerprint} disabled={busy} title={t("注册指纹")}>{t("注册指纹")}</button>
      </div>
      {credsError ? <p className="muted" style={{ paddingLeft: "2em", color: "var(--danger)" }}>{t("指纹列表加载失败：{err}", { err: credsError })}</p> : null}
      {creds.map((c) => (
        <div key={c.credential_id as string} className="row" style={{ marginTop: 8, paddingLeft: "2em" }}>
          <span>{c.label as string || t("指纹")}</span>
          <span className="muted">{new Date((c.created_at as number) * 1000).toLocaleDateString(lang === "zh" ? "zh-CN" : "en-US")}</span>
          <span className="spacer" />
          <button className="icon-btn danger" title={t("删除")} onClick={async () => { if (!confirm(t("删除指纹 {label}？", { label: (c.label as string) || t("指纹") }))) return; await del(`/api/auth/webauthn/${c.credential_id}`); await loadCreds(); }}>
            <Ico label={t("删除")}><polyline points="3 6 5 6 21 6" /><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /><line x1="10" y1="11" x2="10" y2="17" /><line x1="14" y1="11" x2="14" y2="17" /></Ico>
          </button>
        </div>
      ))}
      <h3 style={{ marginTop: 20, paddingLeft: "2em", fontSize: 14 }}>{t("Google 登录")}</h3>
      <div style={{ paddingLeft: "2em" }}><div className="form2">
        <div><label>Google Client ID</label><input id="oauth-google-id" defaultValue={String(settings.google_oauth_client_id ?? "")} placeholder={t("未配置")} onBlur={saveGoogleOAuth} /></div>
        <div><label>Google Client Secret</label><input type="password" id="oauth-google-secret" key={String(settings.google_oauth_configured)} defaultValue={settings.google_oauth_configured ? SECRET_MASK : ""} placeholder={settings.google_oauth_configured ? t("已配置，留空保持不变") : t("未配置")} onFocus={secretFocus} onBlur={(e) => { secretBlurRestore(e, Boolean(settings.google_oauth_configured)); saveGoogleOAuth(); }} /></div>
      </div>
      <div className="row" style={{ marginTop: 8 }}>
        {bound.google ? (<>
          <span className="muted">{t("已绑定 Google 账号")}</span><span className="spacer" />
          <button className="btn ghost" disabled={busy} onClick={() => unbindOAuth("google")} title={t("解绑 Google 账号")}>{t("解绑")}</button>
        </>) : (<span className="muted">{t("未绑定：下次用 Google 登录会自动绑定")}</span>)}
      </div></div>
      <h3 style={{ marginTop: 20, paddingLeft: "2em", fontSize: 14 }}>{t("GitHub 登录")}</h3>
      <div style={{ paddingLeft: "2em" }}><div className="form2">
        <div><label>GitHub Client ID</label><input id="oauth-github-id" defaultValue={String(settings.github_oauth_client_id ?? "")} placeholder={t("未配置")} onBlur={saveGithubOAuth} /></div>
        <div><label>GitHub Client Secret</label><input type="password" id="oauth-github-secret" key={String(settings.github_oauth_configured)} defaultValue={settings.github_oauth_configured ? SECRET_MASK : ""} placeholder={settings.github_oauth_configured ? t("已配置，留空保持不变") : t("未配置")} onFocus={secretFocus} onBlur={(e) => { secretBlurRestore(e, Boolean(settings.github_oauth_configured)); saveGithubOAuth(); }} /></div>
      </div>
      <div className="row" style={{ marginTop: 8 }}>
        {bound.github ? (<>
          <span className="muted">{t("已绑定 GitHub 账号")}</span><span className="spacer" />
          <button className="btn ghost" disabled={busy} onClick={() => unbindOAuth("github")} title={t("解绑 GitHub 账号")}>{t("解绑")}</button>
        </>) : (<span className="muted">{t("未绑定：下次用 GitHub 登录会自动绑定")}</span>)}
      </div></div>
      {secMsg && <p style={{ color: "#f87171", marginTop: 12, paddingLeft: "2em" }}>{secMsg}</p>}
    </div>
  );
}

// ---------------- 备份与恢复卡片（全局设置页） ----------------
function BackupCard({ settings, saveSettings, saveSettingsStrict, setMsg, load }: {
  settings: Any;
  saveSettings: (patch: Any) => Promise<void>;
  saveSettingsStrict: (patch: Any) => Promise<void>;
  setMsg: (s: string) => void;
  load: () => Promise<void>;
}) {
  const { t } = useI18n();
  const [busy, setBusy] = useState(false);
  const [fileName, setFileName] = useState("");
  const [wdStatus, setWdStatus] = useState<Any | null>(null);
  const [showWdDialog, setShowWdDialog] = useState(false);
  // 云端备份对话框可拖动：对话框任意位置按住都可拖（输入框/按钮等控件除外，
  // 点控件时正常聚焦/点击不拖动），松手后位置保留；拖动结束 200ms 内忽略遮罩
  // 的点击，避免拖到遮罩上松手时误关对话框
  const [wdPos, setWdPos] = useState({ x: 0, y: 0 });
  const wdDragRef = useRef<{ startX: number; startY: number; origX: number; origY: number } | null>(null);
  const wdDragEndAt = useRef(0);
  const onWdDragStart = (e: React.MouseEvent) => {
    if ((e.target as HTMLElement).closest("input, button, select, textarea, a, [contenteditable]")) return;
    e.preventDefault();
    wdDragRef.current = { startX: e.clientX, startY: e.clientY, origX: wdPos.x, origY: wdPos.y };
    let moved = false;
    const onMove = (ev: MouseEvent) => {
      const d = wdDragRef.current;
      if (!d) return;
      if (Math.abs(ev.clientX - d.startX) > 3 || Math.abs(ev.clientY - d.startY) > 3) moved = true;
      setWdPos({ x: d.origX + (ev.clientX - d.startX), y: d.origY + (ev.clientY - d.startY) });
    };
    const onUp = () => {
      if (moved) wdDragEndAt.current = Date.now();
      wdDragRef.current = null;
      window.removeEventListener("mousemove", onMove);
      window.removeEventListener("mouseup", onUp);
    };
    window.addEventListener("mousemove", onMove);
    window.addEventListener("mouseup", onUp);
  };

  const wdEnabled = settings?.webdav_enabled === "1";
  const wdConfigured = Boolean(settings?.webdav_configured);

  const [wdError, setWdError] = useState("");
  const [wdSaveError, setWdSaveError] = useState("");
  const refreshWdStatus = async () => {
    try {
      const s = await get("/api/backup/webdav/status") as Any;
      setWdStatus(s); setWdError("");
    } catch (e) { setWdStatus(null); setWdError(String((e as Error).message)); }
  };
  useEffect(() => { refreshWdStatus(); /* eslint-disable-next-line react-hooks/exhaustive-deps */ }, []);

  const fmtSize = (n: number) => {
    if (n >= 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
    if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
    return `${n} B`;
  };

  // WebDAV 配置：点按弹窗内非编辑区保存，点弹窗外保存并退出；失焦不再
  // 自动存。密码只有填了新值才提交，掩码/留空保持不变。
  // saveWd 是严格保存：PUT 失败时抛错，调用方决定是否关闭弹窗
  // （遮罩点击失败时不关闭并在弹窗内显示错误）；这也让“测试连接 /
  // 上传到云端”在保存失败时不再拿旧设置继续执行。
  const saveWd = async () => {
    const patch: Any = {
      webdav_url: (document.getElementById("wd-url") as HTMLInputElement)?.value?.trim() || "",
      webdav_backup_dir: (document.getElementById("wd-dir") as HTMLInputElement)?.value?.trim() || "",
      webdav_username: (document.getElementById("wd-user") as HTMLInputElement)?.value?.trim() || "",
      auto_backup_enabled: (document.getElementById("ab-enabled") as HTMLInputElement)?.checked ? "1" : "0",
      auto_backup_time: (document.getElementById("ab-time") as HTMLInputElement)?.value || "02:00",
    };
    const pw = (document.getElementById("wd-pass") as HTMLInputElement)?.value || "";
    if (pw && pw !== SECRET_MASK) patch.webdav_password = pw;
    await saveSettingsStrict(patch);
  };

  const wdTest = async () => {
    setBusy(true);
    try {
      await saveWd();
      const r = await post("/api/backup/webdav/test") as Any;
      setMsg(r.exists ? t("WebDAV 连接正常，云端已有备份") : t("WebDAV 连接正常，云端暂无备份"));
      await refreshWdStatus();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  const wdUpload = async () => {
    setBusy(true);
    try {
      await saveWd();
      const r = await post("/api/backup/webdav/upload") as Any;
      setMsg(t("已上传到云端备份（{size}）", { size: fmtSize(r.size ?? 0) }));
      await refreshWdStatus();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  const wdDownload = async () => {
    if (!confirm(t("从云端恢复会整体替换当前全部数据（账户、域名、分组、设置、管理员密码都会回到备份时的状态），确定继续吗？"))) return;
    setBusy(true);
    try {
      const r = await post("/api/backup/webdav/download") as Any;
      const counts = r.counts || {};
      setMsg(t("已从云端恢复备份：账户 {accounts} 个、域名 {domains} 个、分组 {groups} 个", { accounts: counts.accounts ?? 0, domains: counts.domains ?? 0, groups: counts.groups ?? 0 }));
      await load();
      await refreshWdStatus();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  const download = async () => {
    setBusy(true);
    try {
      const r = await fetch("/api/backup/export", {
        headers: { Authorization: `Bearer ${getToken() || ""}` },
        credentials: "same-origin",
      });
      if (!r.ok) throw new Error(t("下载失败 {status}", { status: r.status }));
      const blob = await r.blob();
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      const disp = r.headers.get("Content-Disposition") || "";
      const m = /filename="([^"]+)"/.exec(disp);
      a.href = url;
      a.download = m ? m[1] : "cdt-backup.json";
      a.click();
      URL.revokeObjectURL(url);
      setMsg(t("备份已下载"));
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  const restore = async () => {
    const input = document.getElementById("backup-file") as HTMLInputElement;
    const file = input?.files?.[0];
    if (!file) { setMsg(t("请先选择备份文件（.json）")); return; }
    if (!confirm(t("恢复备份会整体替换当前全部数据（账户、域名、分组、设置、管理员密码都会回到备份时的状态），确定继续吗？"))) return;
    setBusy(true);
    try {
      const text = await file.text();
      const data = JSON.parse(text);
      const r = await post("/api/backup/restore", data) as Any;
      const counts = r.counts || {};
      setMsg(t("备份已恢复：账户 {accounts} 个、域名 {domains} 个、分组 {groups} 个", { accounts: counts.accounts ?? 0, domains: counts.domains ?? 0, groups: counts.groups ?? 0 }));
      setFileName("");
      input.value = "";
      await load();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  return (
    <div className="card">
      <div className="row"><h2 style={{ margin: 0 }}>{t("备份与恢复")}</h2>
        <span className="spacer" />
        <button className="icon-btn blue" title={t("云端备份设置")} onClick={() => { setWdPos({ x: 0, y: 0 }); setWdSaveError(""); setShowWdDialog(true); }}><Ico label={t("云端备份设置")}><circle cx="12" cy="12" r="3" /><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z" /></Ico></button>
      </div>
      <div className="row" style={{ paddingLeft: "2em", marginTop: 12 }}>
        <div className="seg" style={{ marginTop: 0 }}>
          <button type="button" className={wdEnabled ? "seg-on" : ""} title={t("选中开启云端备份功能")} onClick={() => saveSettings({ webdav_enabled: wdEnabled ? "0" : "1" })}>{t("云端备份")}</button>
        </div>
        <button className="btn" onClick={download} disabled={busy} title={t("点击下载到本地")}>{t("本地备份")}</button>
        <input type="file" id="backup-file" accept=".json,application/json"
          style={{ flex: 1 }} onChange={(e) => setFileName(e.target.files?.[0]?.name || "")} />
        <button className="btn" onClick={restore} disabled={busy || !fileName} title={t("恢复备份")}>{t("恢复备份")}</button>
      </div>
      {fileName && <p className="muted" style={{ paddingLeft: "2em" }}>{t("已选：{name}", { name: fileName })}</p>}
      {showWdDialog && (
        <div className="modal-overlay" onClick={async () => {
          // 点弹窗外：先保存，成功才退出；保存失败时不关闭，在弹窗内显示错误。
          if (Date.now() - wdDragEndAt.current < 200) return;
          try { await saveWd(); setWdSaveError(""); setShowWdDialog(false); }
          catch (e) { setWdSaveError(String((e as Error).message)); }
        }}>
          <div className="modal modal-wd" onClick={(e) => { e.stopPropagation(); if (Date.now() - wdDragEndAt.current < 200) return; if (isDragHandleTarget(e.target as HTMLElement)) void saveWd().then(() => setWdSaveError("")).catch((err) => setWdSaveError(String((err as Error).message))); }} onMouseDown={onWdDragStart} style={{ cursor: "grab", ...((wdPos.x || wdPos.y) ? { transform: `translate(${wdPos.x}px, ${wdPos.y}px)` } : {}) }}>
            <h3 style={{ cursor: "grab", userSelect: "none" }}>{t("云端备份设置")}</h3>
            <div style={{ marginTop: 12 }}>
              <div><label className="req" style={{ paddingLeft: "2em" }}>{t("* 地址")}</label>
                <div style={{ paddingLeft: "2em" }}><input type="text" id="wd-url" key={String(settings?.webdav_url || "")} defaultValue={settings?.webdav_url || ""} style={{ width: "100%" }} /></div>
                <div className="muted" style={{ paddingLeft: "2em", fontSize: 12 }}>{t("WebDAV 连接 Alist 可参考官方文档")} <a href="https://alist.nn.ci/zh/guide/webdav.html" target="_blank" rel="noreferrer" style={{ color: "var(--accent)", textDecoration: "none" }}>↗ {t("快速跳转")}</a></div></div>
              <div style={{ marginTop: 12 }}><label className="req" style={{ paddingLeft: "2em" }}>{t("* 用户名")}</label>
                <div style={{ paddingLeft: "2em" }}><input type="text" id="wd-user" key={String(settings?.webdav_username || "")} defaultValue={settings?.webdav_username || ""} style={{ width: "100%", maxWidth: 240 }} /></div></div>
              <div style={{ marginTop: 12 }}><label className="req" style={{ paddingLeft: "2em" }}>{t("* 密码")}</label>
                <div style={{ paddingLeft: "2em" }}><input type="password" id="wd-pass" key={String(wdConfigured)} defaultValue={wdConfigured ? SECRET_MASK : ""} placeholder={t("留空保持不变")} style={{ width: "100%", maxWidth: 240 }} onFocus={secretFocus} onBlur={(e) => { secretBlurRestore(e, wdConfigured); }} /></div></div>
              <div style={{ marginTop: 12 }}><label className="req" style={{ paddingLeft: "2em" }}>{t("* 备份目录")}</label>
                <div style={{ paddingLeft: "2em" }}><input type="text" id="wd-dir" key={String(settings?.webdav_backup_dir || "")} defaultValue={settings?.webdav_backup_dir || ""} style={{ width: "100%" }} /></div></div>
              <div style={{ marginTop: 16, paddingLeft: "2em" }}>
                <label style={{ display: "flex", alignItems: "center", gap: 8 }}>
                  <input type="checkbox" id="ab-enabled" key={String(settings?.auto_backup_enabled || "0")} defaultChecked={settings?.auto_backup_enabled === "1"} />
                  {t("自动备份")}
                </label>
                <div style={{ marginTop: 8, display: "flex", alignItems: "center", gap: 8 }}>
                  <label htmlFor="ab-time">{t("每天")}</label>
                  <input type="time" id="ab-time" key={String(settings?.auto_backup_time || "02:00")} defaultValue={settings?.auto_backup_time || "02:00"} />
                  <span>{t("自动上传完整备份到云端")}</span>
                </div>
                <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>{t("按面板时区执行；建议避开 03:00 数据清理。需先配置上方 WebDAV 地址，否则到点会跳过。")}</div>
              </div>
            </div>
            <div className="row" style={{ paddingLeft: "2em", marginTop: 16 }}>
              <button className="btn" onClick={wdTest} disabled={busy} title={t("测试连接")}>{t("测试连接")}</button>
              <button className="btn" onClick={wdUpload} disabled={busy} title={t("上传到云端")}>{t("上传到云端")}</button>
              <button className="btn" onClick={wdDownload} disabled={busy || !wdStatus?.exists} title={t("从云端恢复")}>{t("从云端恢复")}</button>
            </div>
            <p className="muted" style={{ paddingLeft: "2em" }}>
              {wdError ? t("云端状态加载失败：{err}", { err: wdError }) : !wdStatus ? t("云端状态未知") : !wdStatus.configured ? t("未配置 WebDAV 地址") : wdStatus.exists ? t("云端已有备份：{size}，{modified}", { size: fmtSize(wdStatus.size ?? 0), modified: wdStatus.modified || "" }) : t("云端暂无备份")}
            </p>
            {wdSaveError && <p style={{ paddingLeft: "2em", color: "var(--danger, #c0392b)" }}>{t("保存失败：{err}", { err: wdSaveError })}</p>}
            <div className="row" style={{ justifyContent: "flex-end", marginTop: 16 }}>
              <button className="btn ghost" onClick={() => setShowWdDialog(false)} title={t("关闭对话框")}>{t("关闭")}</button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

// ---------------- 站点信息卡片（站点设置页） ----------------
function SiteInfoCard({ settings, setMsg, load }: { settings: Any; setMsg: (s: string) => void; load: () => Promise<void> }) {
  const { t } = useI18n();
  const [intro, setIntro] = useState((settings?.site_intro as string) || "");
  const [siteName, setSiteName] = useState((settings?.site_name as string) || "CDT 面板");
  const [busy, setBusy] = useState(false);
  const fileRef = useRef<HTMLInputElement>(null);
  const hasLogo = Boolean(settings?.site_logo);
  const hasDisplayLogo = hasLogo || Boolean(settings?.site_logo_default);

  const saveSiteName = async () => {
    const nm = siteName.trim() || "CDT 面板";
    setSiteName(nm);
    await put("/api/settings", { site_name: nm });
    setMsg(t("已保存成功"));
    await load();
  };

  const saveIntro = async () => {
    await put("/api/settings", { site_intro: intro.trim() });
    setMsg(t("已保存成功"));
    await load();
  };

  const uploadLogo = async (f: File) => {
    setBusy(true);
    try {
      const fd = new FormData();
      fd.append("file", f);
      const r = await fetch("/api/settings/logo", {
        method: "POST",
        headers: { Authorization: `Bearer ${getToken() || ""}` },
        body: fd,
      });
      if (!r.ok) {
        const e = await r.json().catch(() => ({} as Any));
        setMsg((e as Any).detail || t("上传失败"));
        return;
      }
      setMsg(t("已保存成功"));
      await load();
    } catch { setMsg(t("上传失败")); }
    finally { setBusy(false); }
  };

  const removeLogo = async () => {
    setBusy(true);
    try {
      await fetch("/api/settings/logo", {
        method: "DELETE",
        headers: { Authorization: `Bearer ${getToken() || ""}` },
      });
      setMsg(t("已保存成功"));
      await load();
    } catch { setMsg(t("删除失败")); }
    finally { setBusy(false); }
  };

  return (
    <div className="card"><h2>{t("站点信息")}</h2>
      <div style={{ paddingLeft: "2em" }}>
      <div>
        <label className="lbl">{t("站点名称")}</label>
        <input value={siteName} onChange={(e) => setSiteName(e.target.value)} onBlur={() => void saveSiteName()} placeholder="CDT 面板" />
      </div>
      <div style={{ marginTop: 12 }}>
      <label className="lbl">{t("站点 logo")}</label>
      <div className="row" style={{ alignItems: "center" }}>
        {hasDisplayLogo && (
          <img src="/api/settings/logo" alt="logo" style={{ height: 40, maxWidth: 160, objectFit: "contain" }} />
        )}
        <input ref={fileRef} type="file" accept="image/png,image/jpeg,image/gif,image/webp,image/svg+xml,image/x-icon"
          style={{ display: "none" }}
          onChange={(e) => { const f = e.target.files?.[0]; if (f) void uploadLogo(f); e.target.value = ""; }} />
        <span className="spacer" />
        <button className="icon-btn" title={t("上传 logo")} onClick={() => fileRef.current?.click()} disabled={busy}><Ico label={t("上传 logo")}><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4" /><polyline points="17 8 12 3 7 8" /><line x1="12" y1="3" x2="12" y2="15" /></Ico></button>
        {hasLogo && (<>
          <span style={{ width: 30, flex: "none" }} />
          <button className="icon-btn danger" title={t("删除 logo")} onClick={() => void removeLogo()} disabled={busy}><Ico label={t("删除 logo")}><polyline points="3 6 5 6 21 6" /><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /><line x1="10" y1="11" x2="10" y2="17" /><line x1="14" y1="11" x2="14" y2="17" /></Ico></button>
        </>)}
      </div>
      <div style={{ marginTop: 12 }}>
        <label className="lbl">{t("站点简介")}</label>
        <input value={intro} onChange={(e) => setIntro(e.target.value)} onBlur={() => void saveIntro()} placeholder={t("页眉显示的简介，留空显示默认副标题")} />
      </div>
      </div>
      </div>
    </div>
  );
}

export default function App() {
  const [tab, setTab] = useState<Tab>("dash");
  const [subTab, setSubTab] = useState<SubTab>("settings");
  // 手机端导航横向滑动：当前选中的标签不在可见区时自动滑到可见位置
  // （只在横向可滚动时起作用，桌面端一行放得下，不动）。
  const navRef = useRef<HTMLElement | null>(null);
  const subtabsRef = useRef<HTMLDivElement | null>(null);
  const scrollActiveIntoView = (container: HTMLElement | null) => {
    const el = container?.querySelector("button.active") as HTMLElement | null;
    if (!el || !container) return;
    const r = el.getBoundingClientRect();
    const cr = container.getBoundingClientRect();
    if (r.left < cr.left || r.right > cr.right) el.scrollIntoView({ behavior: "smooth", inline: "center", block: "nearest" });
  };
  useEffect(() => { scrollActiveIntoView(navRef.current); }, [tab]);
  useEffect(() => { scrollActiveIntoView(subtabsRef.current); }, [subTab]);
  const [status, setStatus] = useState<Any | null>(null);
  const [accounts, setAccounts] = useState<Any[]>([]);
  const [domains, setDomains] = useState<Any[]>([]);
  const [groups, setGroups] = useState<Any[]>([]);
  // 拖动排序：分组管理卡片和实例管理列表可拖拽换位；服务器卡片和实例管理
  // 卡片不支持拖动排序（卡片太宽，手机上不好拖），要调整顺序请用列表。
  const [dragId, setDragId] = useState<number | null>(null);
  const [dragKind, setDragKind] = useState<"account" | "group" | "domain" | null>(null);
  const [dragOverId, setDragOverId] = useState<number | null>(null);
  const [settings, setSettings] = useState<Any>({});
  const [timezones, setTimezones] = useState<Any[]>([]);
  const [msg, _setMsg] = useState("");
  // E-10：错误类提示不自动消失、带关闭按钮；成功类 5 秒消失。
  // setMsg 统一清掉错误标记，showError 专用于错误提示。
  const [msgError, setMsgError] = useState(false);
  const setMsg = (v: string) => { _setMsg(v); setMsgError(false); };
  const showError = (v: string) => { _setMsg(v); setMsgError(true); };
  // E-04：load() 失败时的可见错误（带重试），不再静默空态。
  const [loadError, setLoadError] = useState("");
  // E-05：网络/500 失败与未登录分开：后端不可达时在登录页上方提示，
  // 不让用户反复输密码。
  const [connError, setConnError] = useState("");
  const [busy, setBusy] = useState(false);
  const [editingId, setEditingId] = useState<number | "new" | null>(null);
  // 卡片设置面板：卡片右上角 ⚙ 按钮打开，面板内最下面是删除实例
  const [cardSettingsId, setCardSettingsId] = useState<number | null>(null);
  // IP 显示：只显示 A.B 段（C.D 用 * 代替），不提供点按显示完整 IP；
  // 点旁边的 ⧉ 复制完整 IP。面板是明文 HTTP，navigator.clipboard 在非安全
  // 上下文不可用，复制失败时回退到 textarea + execCommand。
  // 复制文本（IP / 实例 ID 共用）：优先 navigator.clipboard，失败时用
  // textarea + execCommand 兜底（纯 HTTP 下可用），再失败直接把文本当消息显示。
  const copyText = async (text: string, okMsg: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setMsg(okMsg);
    } catch {
      try {
        const ta = document.createElement("textarea");
        ta.value = text;
        document.body.appendChild(ta);
        ta.select();
        document.execCommand("copy");
        document.body.removeChild(ta);
        setMsg(okMsg);
      } catch { setMsg(text); }
    }
  };
  const copyIp = async (ip: string) => { await copyText(ip, t("IP 已复制")); };
  // 实例 ID 复制：显示是脱敏的，复制给完整 ID（与 IP 复制给完整 IP 一致）。
  const copyInstanceId = async (id: string) => { await copyText(id, t("实例 ID 已复制")); };
  // IP 显示：掩码 + 复制按钮（实例管理页卡片与列表共用；不提供显示完整 IP）。
  // 运行概览（卡片与列表）只显示掩码 IP，不显示复制按钮（copy={false}）。
  const IpView = ({ a, copy = true }: { a: Any; copy?: boolean }) => {
    const ip = (a.public_ip as string) || "";
    return (<span style={{ display: "inline-flex", alignItems: "center", gap: 4, whiteSpace: "nowrap" }}>
      <span>{maskIp(a.public_ip)}</span>
      {copy && ip ? <button className="btn ghost" style={{ padding: "1px 6px", fontSize: 12, lineHeight: 1.4 }} title={t("复制 IP")} onClick={(e) => { e.stopPropagation(); void copyIp(ip); }}>⧉</button> : null}
    </span>);
  };
  // 实例 ID 显示：脱敏（i- + 6 位，后面 ***）+ 复制按钮（复制完整 ID，
  // 和 IP 复制一样）。卡片与列表共用；运行概览卡片不显示复制按钮（copy={false}）。
  const IdView = ({ a, copy = true, idChars = 6 }: { a: Any; copy?: boolean; idChars?: number }) => {
    const id = (a.instance_id as string) || "";
    return (<span style={{ display: "inline-flex", alignItems: "center", gap: 4, whiteSpace: "nowrap" }}>
      <span>{maskInstanceId(id, idChars)}</span>
      {copy && id ? <button className="btn ghost" style={{ padding: "1px 6px", fontSize: 12, lineHeight: 1.4 }} title={t("复制实例 ID")} onClick={(e) => { e.stopPropagation(); void copyInstanceId(id); }}>⧉</button> : null}
    </span>);
  };
  // 区域显示：本地化区域名 + 空格 + 大写区字母，如中文“香港 A”、英文“Hong Kong A”；
  // 取不到 ZoneId 时只显示区域名。区域名取 BUILTIN_REGIONS 的 local_name（“中国香港”去
  // “中国”前缀→“香港”），经 t() 翻译（英文 “Hong Kong”）；查不到时回退缩写 regionAbbr。
  // 区字母取 ZoneId 最后一个字母（cn-hongkong-a → A，ap-northeast-2a → A），统一大写。
  const regionWithZone = (a: Any): string => {
    const z = (a.zone_id as string) || "";
    const r = (a.region as string) || "";
    let letter = "";
    if (z && z !== r) {
      const last = z.slice(-1);
      if (/^[a-zA-Z]$/.test(last)) letter = last.toUpperCase();
    }
    const entry = BUILTIN_REGIONS.find((x) => x.region_id === r);
    let base = entry ? t(entry.local_name) : regionAbbr(r);
    if (typeof base === "string") base = base.replace(/^中国/, "");
    return letter ? `${base} ${letter}` : base;
  };
  // 概览视图：卡片 / 列表（运行概览）；实例列表另有 acctViewMode，各自独立
  const [viewMode, setViewMode] = useState<"card" | "list">("card");
  const [acctViewMode, setAcctViewMode] = useState<"card" | "list">("card");
  // 圆点排序：只在概览（null=默认顺序）
  const [dashSort, setDashSort] = useState<SortGroup | null>(null);
  // 概览四张卡片选中（单选，点已选中的取消；选中后框体显示本卡颜色）
  const [selectedDash, setSelectedDash] = useState<string | null>(null);
  // 服务器卡片/列表行选中（单选，点已选中的取消；悬停和选中时放大、
  // 边框跟主题色，见 styles.css 里 .server-card 与列表行规则）
  const [selectedCardId, setSelectedCardId] = useState<number | null>(null);
  const toggleCardSelected = (id: number) => setSelectedCardId(selectedCardId === id ? null : id);
  // 实例列表行点按守卫：拖动排序是 HTML5 拖拽，点按（没拖动）才切换选中。
  const rowClickGuard = useRef<{ x: number; y: number } | null>(null);
  // 域名管理页：正在编辑的行（null=无），行内表单
  const [editDomId, setEditDomId] = useState<number | null>(null);
  const [editDomName, setEditDomName] = useState("");
  const [editDomGroup, setEditDomGroup] = useState("");
  // 添加域名对话框（点“+ 添加域名”弹出，填完确认才添加）
  const [showAddDom, setShowAddDom] = useState(false);
  const [addDomName, setAddDomName] = useState("");
  // 添加域名弹窗：点弹窗内非编辑区保存（不关闭，可连续添加），点弹窗外
  // 保存并退出；域名为空时点按不保存（点外直接关闭，点内不提示）。
  const submitAddDomain = async (closeAfter: boolean) => {
    const name = addDomName.trim();
    if (!name) { if (closeAfter) setShowAddDom(false); return; }
    setBusy(true); setMsg("");
    try {
      await post("/api/domains", { name, zone: (settings.cloudflare_zone as string) || name.split(".").slice(-2).join("."), priority: domains.length });
      setMsg(t("域名已添加")); await load();
      if (closeAfter) setShowAddDom(false); else setAddDomName("");
    } catch (e) { showError(String((e as Error).message)); }
    finally { setBusy(false); }
  };
  const [acting, setActing] = useState<Record<number, string>>({});

  // 消息提示：成功类 5 秒后自动隐藏；错误类不自动消失，手动关闭。
  // 新消息进来重新计时。
  useEffect(() => {
    if (!msg || msgError) return;
    const t = setTimeout(() => setMsg(""), 5000);
    return () => clearTimeout(t);
  }, [msg, msgError]);

  // ---------- 语言：中英切换，默认英文（localStorage `cdt-lang`） ----------
  const { lang, setLang, t } = useI18n();

  // ---------- 主题：亮色 / 暗色 / 跟随系统（磨砂玻璃，尺寸不变） ----------
  const [theme, setTheme] = useState<string>(() => {
    try { return localStorage.getItem("cdt-theme") || "system"; } catch { return "system"; }
  });
  const [themeMenuOpen, setThemeMenuOpen] = useState(false);
  const [langMenuOpen, setLangMenuOpen] = useState(false);
  // 手机端右上角折叠菜单：图标收进面板时打开（styles.css 的 .header-icons.open）。
  const [headerMenuOpen, setHeaderMenuOpen] = useState(false);
  const [upd, setUpd] = useState<any>(null);
  const [updMenuOpen, setUpdMenuOpen] = useState(false);
  const [updBusy, setUpdBusy] = useState(false);
  // 更新倒计时：点“立即更新”后在弹窗里倒数，倒数结束或新版本上线就刷新。
  // 旧版本号记在 ref 里，供轮询比对（新版本一到就提前刷新）。
  const [updCountdown, setUpdCountdown] = useState<number | null>(null);
  const updOldVersionRef = useRef("");
  const updTickRef = useRef(0);
  // 页眉下拉菜单默认右对齐；点开前先量按钮位置，右对齐会超出屏幕左边缘时改左对齐
  // （手机上顶栏按钮换行到左边缘，语言/主题/风格菜单按右对齐会伸出屏幕外）。
  const [menuLeft, setMenuLeft] = useState<Record<string, boolean>>({});
  const flipMenu = (key: string, w: number, e: { currentTarget: HTMLElement }) => {
    // 同步量好按钮位置再 setState：React 在事件处理结束后会把 currentTarget
    // 置空，塞进 setState 回调里再量会拿到 null，渲染时抛错、整页白屏。
    const right = e.currentTarget.getBoundingClientRect().right;
    setMenuLeft((m) => ({ ...m, [key]: menuShouldFlipLeft(right, w) }));
  };
  // 更新弹窗是可拖动窗口：打开时按铃铛位置落在屏幕内，拖标题区可移动。
  const [updPos, setUpdPos] = useState<{ left: number; top: number } | null>(null);
  const updMenuRef = useRef<HTMLDivElement | null>(null);
  const updDragRef = useRef<{ px: number; py: number; left: number; top: number } | null>(null);
  const onUpdDragStart = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!updPos) return;
    e.currentTarget.setPointerCapture(e.pointerId);
    updDragRef.current = { px: e.clientX, py: e.clientY, left: updPos.left, top: updPos.top };
  };
  const onUpdDragMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    const d = updDragRef.current;
    const el = updMenuRef.current;
    if (!d || !el) return;
    const w = el.offsetWidth;
    setUpdPos({
      left: Math.min(Math.max(d.left + e.clientX - d.px, -(w - 60)), window.innerWidth - 60),
      top: Math.min(Math.max(d.top + e.clientY - d.py, 0), window.innerHeight - 60),
    });
  };
  const onUpdDragEnd = () => { updDragRef.current = null; };
  // 登录弹窗：可拖动窗口（与更新弹窗同一套 pointer 拖动做法，手机触摸也能拖）。
  const [loginModalOpen, setLoginModalOpen] = useState(false);
  const [loginPos, setLoginPos] = useState<{ left: number; top: number } | null>(null);
  const loginModalRef = useRef<HTMLDivElement | null>(null);
  const loginDragRef = useRef<{ px: number; py: number; left: number; top: number } | null>(null);
  const openLoginModal = () => {
    const w = Math.min(420, window.innerWidth - 32);
    setLoginPos({ left: Math.max(8, (window.innerWidth - w) / 2), top: Math.max(8, Math.round(window.innerHeight * 0.12)) });
    setLoginModalOpen(true);
  };
  const handleLoginDone = () => {
    setLoginModalOpen(false);
    setAuthState("authed");
  };
  const onLoginDragStart = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!loginPos) return;
    e.currentTarget.setPointerCapture(e.pointerId);
    loginDragRef.current = { px: e.clientX, py: e.clientY, left: loginPos.left, top: loginPos.top };
  };
  const onLoginDragMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    const d = loginDragRef.current;
    const el = loginModalRef.current;
    if (!d || !el) return;
    const w = el.offsetWidth;
    setLoginPos({
      left: Math.min(Math.max(d.left + e.clientX - d.px, -(w - 60)), window.innerWidth - 60),
      top: Math.min(Math.max(d.top + e.clientY - d.py, 0), window.innerHeight - 60),
    });
  };
  const onLoginDragEnd = () => { loginDragRef.current = null; };
  useEffect(() => {
    if (!loginModalOpen) return;
    const h = (e: KeyboardEvent) => { if (e.key === "Escape") setLoginModalOpen(false); };
    window.addEventListener("keydown", h);
    return () => window.removeEventListener("keydown", h);
  }, [loginModalOpen]);

  // ---------- 实例设置弹窗：添加/编辑共用，可拖动窗口 ----------
  // 打开条件直接复用现有状态：editingId === "new" 是添加，cardSettingsId 是
  // 齿轮编辑；弹窗在 App 层只渲染一份，表单不再原地展开。
  const instEditAccount = cardSettingsId != null ? accounts.find((a) => a.id === cardSettingsId) : null;
  const instModalOpen = editingId === "new" || instEditAccount != null;
  const [instPos, setInstPos] = useState<{ left: number; top: number } | null>(null);
  const [instDragging, setInstDragging] = useState(false);
  const instModalRef = useRef<HTMLDivElement | null>(null);
  const instFlushRef = useRef<(() => Promise<"saved" | "skipped" | "error">) | null>(null);
  const instDragRef = useRef<{ px: number; py: number; left: number; top: number; pointerId: number; pointerType: string; committed: boolean } | null>(null);
  const instDragEndAt = useRef(0);
  // 打开时居中（与登录弹窗同一落点算法，宽 680）；关闭后下次打开重新居中。
  useEffect(() => {
    if (!instModalOpen) return;
    const w = Math.min(680, window.innerWidth - 32);
    setInstPos({ left: Math.max(8, (window.innerWidth - w) / 2), top: Math.max(8, Math.round(window.innerHeight * 0.08)) });
  }, [instModalOpen]);
  const closeInstModal = () => { setEditingId(null); setCardSettingsId(null); };
  // 点弹窗外：先刷掉待保存的改动再退出；校验/保存失败时保持打开、显示错误。
  const closeInstModalWithSave = async () => {
    if (Date.now() - instDragEndAt.current < 200) return;
    const st = (await instFlushRef.current?.()) ?? "skipped";
    if (st === "error") return;
    closeInstModal();
  };
  useEffect(() => {
    if (!instModalOpen) return;
    const h = (e: KeyboardEvent) => { if (e.key === "Escape") { setEditingId(null); setCardSettingsId(null); } };
    window.addEventListener("keydown", h);
    return () => window.removeEventListener("keydown", h);
  }, [instModalOpen]);
  // 拖动：任意非编辑区域都可拖（输入框/按钮/包着控件的 label 等除外，见 modalDrag.ts）。
  // 鼠标移动 >3px 即拖；触摸只认横向为主的移动，竖向交给内容滚动。
  const onInstDragStart = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!instPos) return;
    if (!isDragHandleTarget(e.target as HTMLElement)) return;
    if (e.pointerType === "mouse") e.preventDefault();
    instDragRef.current = { px: e.clientX, py: e.clientY, left: instPos.left, top: instPos.top, pointerId: e.pointerId, pointerType: e.pointerType, committed: false };
    const cleanup = () => {
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onUp);
      window.removeEventListener("pointercancel", onCancel);
    };
    const onMove = (ev: PointerEvent) => {
      const d = instDragRef.current;
      if (!d || ev.pointerId !== d.pointerId) return;
      const dx = ev.clientX - d.px;
      const dy = ev.clientY - d.py;
      if (!d.committed) {
        const r = shouldCommitDrag(d.pointerType, dx, dy);
        if (r === "abandon") { instDragRef.current = null; cleanup(); return; }
        if (r === "wait") return;
        d.committed = true;
        setInstDragging(true);
      }
      const el = instModalRef.current;
      if (!el) return;
      setInstPos(clampModalPos(d.left + dx, d.top + dy, el.offsetWidth, window.innerWidth, window.innerHeight));
    };
    const onUp = (ev: PointerEvent) => {
      const d = instDragRef.current;
      if (!d || ev.pointerId !== d.pointerId) return;
      if (d.committed) instDragEndAt.current = Date.now();
      // 点按非编辑区（没拖动、移动 <6px）即自动保存；改过才存，没改过是空操作。
      else if (shouldSaveOnTap(d.committed, ev.clientX - d.px, ev.clientY - d.py)) void instFlushRef.current?.();
      instDragRef.current = null;
      setInstDragging(false);
      cleanup();
    };
    const onCancel = (ev: PointerEvent) => {
      if (instDragRef.current?.pointerId !== ev.pointerId) return;
      instDragRef.current = null;
      setInstDragging(false);
      cleanup();
    };
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onUp);
    window.addEventListener("pointercancel", onCancel);
  };
  useEffect(() => {
    const apply = () => {
      const dark = theme === "dark" || (theme === "system" && window.matchMedia("(prefers-color-scheme: dark)").matches);
      document.documentElement.dataset.theme = dark ? "dark" : "light";
    };
    apply();
    try { localStorage.setItem("cdt-theme", theme); } catch { /* 忽略 */ }
    const mq = window.matchMedia("(prefers-color-scheme: dark)");
    const h = () => { if (theme === "system") apply(); };
    mq.addEventListener("change", h);
    return () => mq.removeEventListener("change", h);
  }, [theme]);

  const [accent, setAccent] = useState<string>(() => {
    try { return localStorage.getItem("cdt-accent") || "deepblue"; } catch { return "deepblue"; }
  });
  const [navFx, setNavFx] = useState<string>(() => {
    try { return localStorage.getItem("cdt-navfx") || "scale"; } catch { return "scale"; }
  });
  useEffect(() => {
    document.documentElement.dataset.navfx = navFx;
    try { localStorage.setItem("cdt-navfx", navFx); } catch { /* 忽略 */ }
  }, [navFx]);

  useEffect(() => {
    document.documentElement.dataset.accent = accent;
    try { localStorage.setItem("cdt-accent", accent); } catch { /* 忽略 */ }
  }, [accent]);

  // ---------- 登录门：首次设置 / 登录 / 已登录 ----------
  const [authState, setAuthState] = useState<"loading" | "setup" | "public" | "authed">("loading");
  // 一级导航滑动指示器：按选中按钮的 offsetLeft/width 定位（styles.css 的 .nav-ind）。
  const [navInd, setNavInd] = useState<{ left: number; width: number } | null>(null);
  const layoutNavInd = () => {
    const nav = navRef.current;
    if (!nav) return;
    const btn = nav.querySelector<HTMLButtonElement>("button.active");
    if (btn) setNavInd({ left: btn.offsetLeft, width: btn.offsetWidth });
    else setNavInd(null);
  };
  useLayoutEffect(layoutNavInd, [tab, authState, lang]);
  useEffect(() => {
    window.addEventListener("resize", layoutNavInd);
    return () => window.removeEventListener("resize", layoutNavInd);
  }, []);
  // authState 的 ref 镜像：cdt-unauthorized 事件处理里读最新值，避免闭包过期。
  const authStateRef = useRef(authState);
  authStateRef.current = authState;
  const [authInfo, setAuthInfo] = useState<Any>({});
  const [oauthMsg, setOauthMsg] = useState("");

  const checkAuth = async () => {
    try {
      const s = await get("/api/auth/status") as Any;
      setAuthInfo(s);
      if (!s.admin_configured) { setAuthState("setup"); return; }
      if (getToken()) {
        try { await get("/api/status"); setAuthState("authed"); return; }
        catch (e) {
          // E-05：401 才是未登录，进公开概览；网络失败 / 500 是服务不可达，
          // 提示而不弹登录弹窗。
          if ((e as Any)?.status === 401) { setTab("dash"); setAuthState("public"); return; }
          setConnError(t("服务不可达，请检查后端是否运行，稍后重试"));
          setTab("dash"); setAuthState("public"); return;
        }
      }
      setTab("dash"); setAuthState("public");
    } catch (e) {
      if ((e as Any)?.status) { setTab("dash"); setAuthState("public"); }
      else setConnError(t("服务不可达，请检查后端是否运行，稍后重试"));
      setTab("dash"); setAuthState("public");
    }
  };

  useEffect(() => {
    const params = new URLSearchParams(window.location.search);
    const token = params.get("token");
    const oerr = params.get("oauth_error");
    if (token) { setToken(token); window.history.replaceState({}, "", window.location.pathname); }
    if (oerr) {
      setOauthMsg(oerr === "identity_mismatch" ? t("该 Google / GitHub 账号与已绑定的管理员身份不一致")
        : oerr === "invalid_state" ? t("登录验证已过期，请重试")
        : t("第三方登录失败（{err}）", { err: oerr }));
      window.history.replaceState({}, "", window.location.pathname);
    }
    checkAuth();
    // token 在使用中过期：回公开概览并自动打开登录弹窗，方便重新登录。
    // 初次打开页面时 checkAuth 的 401 也会触发本事件，那时还不是登录态，
    // 不自动弹弹窗（只在使用中过期才弹）。
    const onUnauth = () => { setToken(null); setTab("dash"); setAuthState("public"); if (authStateRef.current === "authed") setLoginModalOpen(true); };
    window.addEventListener("cdt-unauthorized", onUnauth);
    return () => window.removeEventListener("cdt-unauthorized", onUnauth);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // 状态点（新映射）：green 在线 / yellow 排队中 / gray 已跳出或未知 /
  // red 停机或离线 / green_pulse 启动中（高亮闪烁绿）/ red_pulse 停止中（闪烁红）
  // 状态点颜色：Google 品牌色（green #34A853 / yellow #FBBC04 / gray #9AA0A6 / red #EA4335），
  // 与 styles.css 的 --dot-* 变量一致；尺寸 8px（直径约 2mm），垂直居中于字体高度，见 .dot。
  const dotColor = (dot: string | undefined) =>
    dot === "green" ? "#34A853" : dot === "green_pulse" ? "#34A853" : dot === "yellow" ? "#FBBC04" : dot === "gray" ? "#9AA0A6" : dot === "red_pulse" ? "#EA4335" : "#EA4335";
  const dotClass = (dot: string | undefined) =>
    dot === "green_pulse" ? "dot-pulse" : dot === "red_pulse" ? "dot-pulse-red" : "";
  // 状态标签的 class 跟随状态点颜色（在线绿 / 排队黄 / 停机红 / 灰），与 dotColor 同款映射。
  const statusPillClass = (dot: string | undefined) =>
    dot === "yellow" ? "pill st-yellow" : dot === "gray" ? "pill st-gray" : dot === "red" || dot === "red_pulse" ? "pill st-red" : "pill st-green";
  const dotEl = (dot: string | undefined, title?: string) => (
    <span className={`dot ${dotClass(dot)}`} title={title || ""}
      style={{ width: 8, height: 8, borderRadius: "50%", display: "inline-block", background: dotColor(dot), marginRight: 6, verticalAlign: "middle" }} />
  );
  // 状态圆点排序：绿=在线/启动中，黄=排队，灰=离队/未参与/未知，红=停机/停止中。
  // 点圆点把该组排前面（组内保持原顺序），再点一次恢复默认顺序；只改显示顺序。
  type SortGroup = "green" | "yellow" | "gray" | "red";
  const statusGroupOf = (dot: string | undefined): SortGroup =>
    dot === "green" || dot === "green_pulse" ? "green"
    : dot === "yellow" ? "yellow"
    : dot === "red" || dot === "red_pulse" ? "red" : "gray";
  const sortAccountsByGroup = (list: Any[], group: SortGroup | null) => {
    if (!group) return list;
    return [...list.filter((a) => statusGroupOf(a.status_dot) === group), ...list.filter((a) => statusGroupOf(a.status_dot) !== group)];
  };
  // 卡片/列表切换：单个按钮，显示当前视图的图标（无文字，悬停显示名称），点一下切换。
  const ViewToggle = ({ value, onToggle }: { value: "card" | "list"; onToggle: () => void }) => (
    <button type="button" className={`view-toggle${value === "list" ? " view-toggle-list" : ""}`} onClick={onToggle} title={value === "card" ? t("卡片") : t("列表")}>
      {value === "card" ? (
        <Ico label={t("卡片")}><rect x="3" y="3" width="7" height="7" /><rect x="14" y="3" width="7" height="7" /><rect x="14" y="14" width="7" height="7" /><rect x="3" y="14" width="7" height="7" /></Ico>
      ) : (
        <Ico label={t("列表")}><line x1="8" y1="6" x2="21" y2="6" /><line x1="8" y1="12" x2="21" y2="12" /><line x1="8" y1="18" x2="21" y2="18" /><line x1="3" y1="6" x2="3.01" y2="6" /><line x1="3" y1="12" x2="3.01" y2="12" /><line x1="3" y1="18" x2="3.01" y2="18" /></Ico>
      )}
    </button>
  );
  // 状态圆点排序按钮：只留圆点（无框体、无文字，文字只放 title 悬停提示），
  // 点圆点把该组排前面，再点一次恢复默认顺序；只改显示顺序。
  const StatusSortDots = ({ sort, onToggle }: { sort: SortGroup | null; onToggle: (g: SortGroup) => void }) => (
    <div className="status-sort-dots">
      {([["green", t("在线")], ["yellow", t("排队")], ["gray", t("离队")], ["red", t("停机")]] as [SortGroup, string][]).map(([g, label]) => (
        <button key={g} type="button" className={`status-dot-btn${sort === g ? " active" : ""}`}
          title={label}
          onClick={() => onToggle(g)}><span className="status-dot" style={{ background: dotColor(g) }} /></button>
      ))}
    </div>
  );
  const load = async () => {
    try {
      const s = await get("/api/status") as Any;
      setStatus(s);
      setAccounts((s.accounts as Any[]) || []);
      setDomains((s.domains as Any[]) || []);
      setGroups((s.groups as Any[]) || []);
      setLoadError("");
    } catch (e) {
      // E-04：关键路径失败不再静默空态，显示错误 + 重试按钮。
      setLoadError(t("加载失败：后端未就绪或网络断开，请重试"));
      showError(String((e as Error).message || t("加载失败")));
    }
    try { setSettings(await get("/api/settings") as Any); } catch { /* ignore */ }
    try { setTimezones((((await get("/api/timezones") as Any).timezones as Any[]) || [])); } catch { /* 失败时下拉用内置列表 */ }
  };
  useEffect(() => { if (authState === "authed") load(); }, [authState]);
  // 公开概览：未登录时调公开接口（无需 token），用返回的 settings 小对象补
  // settings；不调 /api/settings 与 /api/timezones（那两个要登录）。
  // 刷新方式与登录后概览一致：进公开态时加载一次。
  const loadPublic = async () => {
    try {
      const s = await get("/api/public/status") as Any;
      setStatus(s);
      setAccounts((s.accounts as Any[]) || []);
      setDomains((s.domains as Any[]) || []);
      setGroups((s.groups as Any[]) || []);
      setLoadError("");
      // 公开态只留公开小对象：退出登录后进公开态时，不把登录态的完整设置留在内存里。
      setSettings(((s.settings as Any) || {}) as Any);
    } catch (e) {
      // E-04：关键路径失败不再静默空态，显示错误 + 重试按钮。
      setLoadError(t("加载失败：后端未就绪或网络断开，请重试"));
      showError(String((e as Error).message || t("加载失败")));
    }
  };
  useEffect(() => { if (authState === "public") loadPublic(); }, [authState]);
  // 面板更新状态：登录后查一次（后端缓存 1 小时），有更新才显示铃铛
  useEffect(() => {
    if (authState !== "authed") return;
    get("/api/update/status").then((r: any) => setUpd(r)).catch(() => setUpd(null));
  }, [authState]);

  // 更新倒计时：每秒减 1；每 2 秒查一次版本，新版本一上线就提前刷新；
  // 倒数到 0 也刷新（容器若还没起来，浏览器会提示连接失败，手动再刷一次）。
  // 轮询失败（容器重启中）就继续等，不刷新。
  useEffect(() => {
    if (updCountdown === null) return;
    if (updCountdown <= 0) { location.reload(); return; }
    const id = setInterval(() => {
      updTickRef.current += 1;
      if (updTickRef.current % 2 === 0) {
        get("/api/update/status").then((r: any) => {
          if (shouldReloadUpdate(updCountdown, updOldVersionRef.current, r?.current_version)) {
            location.reload();
          }
        }).catch(() => {});
      }
      setUpdCountdown((c) => (c === null ? null : c - 1));
    }, 1000);
    return () => clearInterval(id);
  }, [updCountdown]);

  const [logs, setLogs] = useState<Any[]>([]);
  const loadLogs = async () => {
    try { setLogs(await get("/api/logs?limit=100") as Any[]); }
    catch (e) { showError(String((e as Error).message)); }
  };
  useEffect(() => { if (tab === "config" && subTab === "logs" && authState === "authed") loadLogs(); }, [tab, subTab, authState]);

  const run = async (fn: () => Promise<unknown>, ok: string) => {
    setBusy(true); setMsg("");
    try { await fn(); setMsg(ok); await load(); }
    catch (e) { showError(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  // 拖动排序：把卡片拖到另一张卡片上松手，即按新顺序保存
  const clearDrag = () => { setDragId(null); setDragKind(null); setDragOverId(null); };
  const moveItem = (kind: "account" | "group" | "domain", fromId: number, toId: number) => {
    const list = kind === "account" ? accounts : kind === "group" ? groups : domains;
    const ids = list.map((x: Any) => x.id as number);
    const from = ids.indexOf(fromId); const to = ids.indexOf(toId);
    if (from < 0 || to < 0 || from === to) return;
    ids.splice(to, 0, ids.splice(from, 1)[0]);
    run(() => post(`/api/${kind === "account" ? "accounts" : kind === "group" ? "groups" : "domains"}/reorder`, { order: ids }), t("已调整顺序"));
  };
  const dragProps = (kind: "account" | "group" | "domain", id: number) => ({
    draggable: true,
    onDragStart: (e: ReactDragEvent) => { setDragId(id); setDragKind(kind); e.dataTransfer.effectAllowed = "move"; },
    onDragOver: (e: ReactDragEvent) => { e.preventDefault(); if (dragId != null && dragKind === kind && dragId !== id) setDragOverId(id); },
    onDragLeave: (e: ReactDragEvent) => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragOverId(null); },
    onDrop: (e: ReactDragEvent) => { e.preventDefault(); if (dragId != null && dragKind === kind) moveItem(kind, dragId, id); clearDrag(); },
    onDragEnd: () => clearDrag(),
  });

  const saveSettings = async (patch: Any) => {
    await run(async () => put("/api/settings", patch), t("已保存成功"));
  };

  // 严格保存：与 saveSettings 同样的 PUT，但失败时抛错（不吞掉），
  // 供“点弹窗外保存并退出”等必须确认保存成功的场景使用。
  const saveSettingsStrict = async (patch: Any) => {
    await put("/api/settings", patch);
    setMsg(t("已保存成功"));
    await load();
  };

  // 字节数显示：B / KB / MB（数据清理回收量用）
  const fmtSize = (b: number) => {
    const n = Number(b) || 0;
    if (n >= 1048576) return `${(n / 1048576).toFixed(1)} MB`;
    if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
    return `${n} B`;
  };

  // 数据清理：立即清理一次，成功显示清理结果并刷新状态
  const doCleanupNow = async () => {
    setBusy(true); setMsg("");
    try {
      const r = await post("/api/maintenance/cleanup", {}) as Any;
      setMsg(t("已清理：事件 {e} 条、流量采样 {s} 条、临时文件 {f} 个、回收 {size}", {
        e: r.events_deleted ?? 0, s: r.traffic_samples_deleted ?? 0,
        f: r.temp_files_deleted ?? 0, size: fmtSize(r.db_size_reclaimed ?? 0),
      }));
      await load();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally { setBusy(false); }
  };

  // DDNS 设置（Cloudflare Token + 时区）：Token 留空保持不变，只有填了
  // 新值才提交；改动自动保存。
  const ddnsPatch = () => {
    const patch: Any = { timezone: (document.getElementById("s-timezone") as HTMLSelectElement)?.value || "Asia/Shanghai" };
    const tok = (document.getElementById("cf-token") as HTMLInputElement)?.value || "";
    if (tok && tok !== SECRET_MASK) patch.cloudflare_token = tok;
    // 域名 / 账户邮箱都不是密钥，明文显示、改完即存（留空=清除）
    patch.cloudflare_zone = ((document.getElementById("cf-zone") as HTMLInputElement)?.value || "").trim();
    patch.cloudflare_email = ((document.getElementById("cf-email") as HTMLInputElement)?.value || "").trim();
    return patch;
  };

  // 切换模式按分组设置：全局设置页只保留“新建分组的默认值”，
  // 时间/差值两组控件都显示，不再按全局模式变灰。
  // 阈值踢出/保活/备用地址不受切换模式影响。
  const groupName = (gid: number | null | undefined) =>
    gid ? (groups.find((g) => g.id === gid)?.name as string) || t("未分组") : t("未分组");
  const groupMode = (gid: number | null | undefined) =>
    // 分组未填模式（跟随系统）时用全局模式；全局默认 both（列表里显示负载均衡）
    gid ? (groups.find((g) => g.id === gid)?.switch_mode as string) || (settings?.switch_mode as string) || "load_balance" : "";
  // 账户所属的全部组（多对多；group_ids 为空时回退到旧的单 group_id）
  const accountGroupIds = (a: Any): number[] => {
    const ids = (a.group_ids as number[] | undefined) || [];
    return ids.length ? ids : (a.group_id ? [a.group_id as number] : []);
  };
  // 分组模式标签（服务器卡片多分组/多模式显示）：time→定时轮巡，
  // dynamic→动态模式，load_balance/both→按差值模式显示 百分比 / 固定流量
  // （分组未填差值模式时继承全局）。
  const groupModeLabel = (gid: number | null | undefined): string => {
    const m = groupMode(gid);
    if (m === "time") return t("定时轮巡");
    if (m === "dynamic") return t("动态模式");
    const g = groups.find((x) => x.id === gid);
    const dm = (g?.switch_diff_mode as string) || (settings?.switch_diff_mode as string) || "percent";
    return dm === "gb" ? t("固定流量") : t("百分比");
  };
  // 账户所属各分组的有效模式标签（去重，保持分组顺序），显示在服务器名后面。
  // 分组名（Premium）不再显示在卡片上，只显示模式。
  const accountModeLabels = (a: Any): string[] => {
    const labels: string[] = [];
    for (const gid of accountGroupIds(a)) {
      const l = groupModeLabel(gid);
      if (!labels.includes(l)) labels.push(l);
    }
    return labels;
  };

  // ---------- 单台操作：刷新 / 普通开关机 / 重启 / 节省停机 ----------
  // 普通开关机（方块键）：停机时绿色三角开机，运行时方块普通停机（KeepCharging，可点）；
  // 节省停机（电源键）：停机并停止计费（StopCharging），只在运行时可点。
  // 两个停机按钮共用 /api/accounts/{id}/stop，用 stop_charging 区分（默认 true=节省停机）。
  const accountAction = async (a: Any, action: "refresh" | "start" | "restart" | "stop", stopCharging = true, busyKey?: string) => {
    const label = action === "refresh" ? t("刷新") : action === "start" ? t("启动") : action === "restart" ? t("重启") : (stopCharging ? t("节省停机") : t("普通停机"));
    if (action === "stop") {
      const key = stopCharging
        ? "节省停机 {name}？若它仍在被域名指向，保活在排除期内不会把它重新拉起；但下一次 API 刷新显示用量在阈值内时，保活就会重新拉起。"
        : "普通停机 {name}？若它仍在被域名指向，保活在排除期内不会把它重新拉起；但下一次 API 刷新显示用量在阈值内时，保活就会重新拉起。";
      if (!confirm(t(key, { name: a.name }))) return;
    }
    setActing((m) => ({ ...m, [a.id]: busyKey ?? action }));
    try {
      await post(`/api/accounts/${a.id}/${action}`, action === "stop" ? { stop_charging: stopCharging } : {});
      setMsg(t("已执行{label}：{name}", { label, name: a.name }));
      await load();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally {
      setActing((m) => { const n = { ...m }; delete n[a.id]; return n; });
    }
  };
  // ---------- 更改阀值动作：按实例临时改成仅踢出ddns、不停机 ----------
  // 只改这一台实例、只到本月底流量重置（跨月后自动恢复系统动作）。
  // 用于手动拉起超阈值实例后，避免它在下一轮调度时再次被阀值动作停机。
  const changeThresholdAction = async (a: Any) => {
    setActing((m) => ({ ...m, [a.id]: "threshold-override" }));
    try {
      await post(`/api/accounts/${a.id}/threshold-action-override`, {});
      setMsg(t("已改为仅踢出ddns：{name} 阀值动作已改为仅踢出ddns，至本月底流量重置后恢复系统动作", { name: a.name }));
      await load();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally {
      setActing((m) => { const n = { ...m }; delete n[a.id]; return n; });
    }
  };
  // ---------- 更换 EIP：申请新 EIP → 解绑旧 EIP → 绑定新 EIP → 带宽与旧 EIP 一致
  // → DNS 切到新 IP → 释放旧 EIP。公网 IP 会变，域名解析跟着切换；中途失败
  // 后端会回滚（释放新 EIP、旧 EIP 尽量绑回），只对 ECS 实例有效。
  const replaceEip = async (a: Any) => {
    if (!confirm(t("更换 EIP {name}？将按以下顺序执行：申请新 EIP → 解绑旧 EIP → 绑定新 EIP → 带宽与旧 EIP 一致 → DNS 切到新 IP → 释放旧 EIP。公网 IP 会变，域名解析会跟着切换。", { name: a.name }))) return;
    setActing((m) => ({ ...m, [a.id]: "replace-eip" }));
    try {
      const r = await post(`/api/accounts/${a.id}/replace-eip`, {}) as Any;
      setMsg(t("已更换 EIP：{name} {old} → {new}", { name: a.name, old: r.old_ip, new: r.new_ip }) + (r.warning ? `（${r.warning}）` : ""));
      await load();
    } catch (e) { setMsg(String((e as Error).message)); }
    finally {
      setActing((m) => { const n = { ...m }; delete n[a.id]; return n; });
    }
  };
  // 单台操作图标按钮（放卡片右下角；列表的操作列同样用图标）。
  // 普通开关机随状态变：已停机时绿色三角（开机），运行时方块（普通停机，可点）；
  // 节省停机红色；刷新与重启按钮已取消。
  const ActionButtons = ({ a }: { a: Any }) => {
    const busy = !!acting[a.id];
    // ECS 实例 ID 以 i- 开头，轻量应用服务器（SWAS）是 UUID：只有 ECS 能换 EIP。
    const isEcs = String(a.instance_id || "").startsWith("i-");
    const busyLabel = { refresh: "刷新中…", start: "启动中…", restart: "重启中…", stop: "节省停机中…", "stop-normal": "普通停机中…", "replace-eip": "更换 EIP 中…" } as const;
    const stopped = a.instance_status === "Stopped";
    const btn = (action: "refresh" | "start" | "restart" | "stop", label: string,
                 disabled: boolean, icon: JSX.Element, cls = "", stopCharging = true, busyKey?: string) => {
      const key = busyKey ?? action;
      return (
        <button key={key} className={cls ? `icon-btn ${cls}` : "icon-btn"} title={acting[a.id] === key ? t(busyLabel[key as keyof typeof busyLabel]) : label}
          aria-label={label} disabled={busy || disabled}
          onClick={() => accountAction(a, action, stopCharging, key)}>{icon}</button>
      );
    };
    return (
      <div className="row" style={{ gap: 6, flexWrap: "nowrap" }}>
        {stopped
          ? btn("start", t("普通开关机"), false,
            <Ico label={t("普通开关机")}><polygon points="6 3 20 12 6 21 6 3" fill="currentColor" stroke="none" /></Ico>, "green")
          : btn("stop", t("普通开关机"), false,
            <Ico label={t("普通开关机")}><rect x="6" y="6" width="12" height="12" fill="currentColor" stroke="none" /></Ico>, "gray", false, "stop-normal")}
        {btn("stop", t("节省停机"), a.instance_status !== "Running",
          <Ico label={t("节省停机")}><path d="M18.36 6.64a9 9 0 1 1-12.73 0" /><line x1="12" y1="2" x2="12" y2="12" /></Ico>, "danger")}
        <button className="icon-btn" title={acting[a.id] === "replace-eip" ? t("更换 EIP 中…") : isEcs ? t("更换 EIP") : t("轻量应用服务器没有 EIP，无法更换")} aria-label={t("更换 EIP")} disabled={busy || !isEcs}
          onClick={() => replaceEip(a)}>
          <Ico label={t("更换 EIP")}><polyline points="17 1 21 5 17 9" /><path d="M3 11V9a4 4 0 0 1 4-4h14" /><polyline points="7 23 3 19 7 15" /><path d="M21 13v2a4 4 0 0 1-4 4H3" /></Ico>
        </button>
        <span style={{ width: 30, flex: "none" }} />
        <button className="icon-btn danger" title={t("删除实例")} aria-label={t("删除实例")} disabled={busy}
          onClick={() => { if (confirm(t("删除实例 {name}？删除后域名将重新分配。", { name: a.name }))) { setCardSettingsId(null); run(() => del(`/api/accounts/${a.id}`), t("已删除")); } }}>
          <Ico label={t("删除实例")}><polyline points="3 6 5 6 21 6" /><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /><line x1="10" y1="11" x2="10" y2="17" /><line x1="14" y1="11" x2="14" y2="17" /></Ico>
        </button>
      </div>
    );
  };

  // ---------- 全局设置页的按键式选择：与 settings 同步 ----------
  const [sExcl, setSExcl] = useState("none");
  const [sRecovery, setSRecovery] = useState("start");
  // 全局闲时动作：none=不处理（默认），stop=停机，stop_charging=节省停机
  const [sIdle, setSIdle] = useState("none");
  const [sDiffMode, setSDiffMode] = useState("percent");
  // 切换阀值三选一的有效模式：percent / gb / dynamic（动态模式时全局 switch_mode 为 dynamic）
  const [sMode, setSMode] = useState("percent");
  // 全局运行模式：time→定时轮巡，其余（load_balance/dynamic/both）→负载均衡
  // （动态模式是负载均衡的子模式，顶层只分两项，与分组卡片顶层同款映射）。
  const [sRunMode, setSRunMode] = useState("load_balance");
  const [sInterval, setSInterval] = useState("6");
  const [sCustVal, setSCustVal] = useState("0");
  const [sCustUnit, setSCustUnit] = useState("minute");
  const [sDynInterval, setSDynInterval] = useState("30");
  const [sDynCustVal, setSDynCustVal] = useState("30");
  const [sRefresh, setSRefresh] = useState("5");
  const [sRefreshCustVal, setSRefreshCustVal] = useState("5");
  // 流量来源：cdt=CDT 接口（默认），nic=网卡实时（云监控）。
  const [sTrafficSource, setSTrafficSource] = useState("cdt");
  // 全局自定义对话框：点“自定义”弹出，保存后隐藏，再点又弹出。
  const [showSIntervalCustom, setShowSIntervalCustom] = useState(false);
  const [showSDynCustom, setShowSDynCustom] = useState(false);
  const [showSRefreshCustom, setShowSRefreshCustom] = useState(false);
  const [sCurrency, setSCurrency] = useState("USD");
  useEffect(() => {
    setSExcl(settings.exclusion_action ?? "none");
    setSRecovery(settings.threshold_recovery_action ?? "start");
    setSIdle(settings.idle_action ?? "none");
    setSDiffMode(settings.switch_diff_mode ?? "percent");
    setSMode(settings.switch_mode === "dynamic" ? "dynamic" : (settings.switch_diff_mode ?? "percent"));
    setSRunMode(settings.switch_mode === "time" ? "time" : "load_balance");
    const cm = Number(settings.custom_interval_minutes ?? 0) || 0;
    const ih0 = Number(settings.interval_hours ?? 6) || 6;
    // 轮巡周期只留 3/6/12/自定义：自定义分钟数>0 时选“自定义”，否则把
    // 已取消的 1/2/4/24 小时映射到最近的保留值。
    setSInterval(cm > 0 ? "0" : ["3", "6", "12"].includes(String(ih0)) ? String(ih0) : ih0 <= 2 ? "3" : ih0 <= 4 ? "6" : "12");
    const dyn = Number(settings.dynamic_interval_minutes ?? 30) || 30;
    setSDynInterval(["30", "60", "90"].includes(String(dyn)) ? String(dyn) : "0");
    setSDynCustVal(String(Math.max(30, dyn)));
    const cu = cm > 0 && cm % 1440 === 0 ? "day" : cm > 0 && cm % 60 === 0 ? "hour" : "minute";
    setSCustUnit(cu);
    setSCustVal(String(cu === "day" ? cm / 1440 : cu === "hour" ? cm / 60 : cm));
    const r = String(settings.api_refresh_minutes ?? 5);
    const rn = Number(r) || 0;
    // API 刷新只留 5/10/30/自定义/不刷新：已取消的 15/60 归入自定义，
    // 0（不刷新）保留，放在自定义后面。
    if (["5", "10", "30", "0"].includes(r)) { setSRefresh(r); setSRefreshCustVal(r); }
    else if (rn > 0) { setSRefresh("custom"); setSRefreshCustVal(String(rn)); }
    else { setSRefresh("5"); setSRefreshCustVal("5"); }
    setSCurrency(settings.settlement_currency === "CNY" ? "CNY" : "USD");
    setSTrafficSource(settings.traffic_source === "nic" ? "nic" : "cdt");
  }, [settings]);

  // 自定义间隔单位换算：后端存的一律是分钟；分钟 1 / 小时 60 / 天 1440。
  const custMult = (u: string) => (u === "day" ? 1440 : u === "hour" ? 60 : 1);
  const fmtCust = (v: number) => String(Number.isInteger(v) ? v : Math.round(v * 100) / 100);
  const changeCustUnit = (u: string) => {
    const mins = (parseFloat(sCustVal) || 0) * custMult(sCustUnit);
    setSCustUnit(u);
    setSCustVal(fmtCust(mins / custMult(u)));
  };

  // 参数设置自动保存：改动即存（按键改完即存、输入框失焦即存），不用点保存
  const saveParamSettings = (overrides: Any = {}) => {
    const patch: Any = {
      // s-quota / s-prot 只在全局设置子标签渲染时才在 DOM 里（设置页子标签按需渲染），
      // 其它子标签（如站点设置里改结算货币）调用时取不到就回退已存值，绝不能抛错——
      // 否则 PUT 发不出去，结算货币选了也存不上，费用统计就不生效。
      quota_gb: (document.getElementById("s-quota") as HTMLInputElement)?.value || String(settings.quota_gb ?? 200),
      protection_threshold_pct: (document.getElementById("s-prot") as HTMLInputElement)?.value || String(settings.protection_threshold_pct ?? 95),
      switch_diff_mode: sDiffMode,
      switch_diff_pct: (document.getElementById("s-diff") as HTMLInputElement)?.value || String(settings.switch_diff_pct ?? 10),
      switch_diff_gb: (document.getElementById("s-diffgb") as HTMLInputElement)?.value || String(settings.switch_diff_gb ?? 10),
      interval_hours: sInterval,
      custom_interval_minutes: String(Math.round((parseFloat(sCustVal) || 0) * custMult(sCustUnit))),
      dynamic_interval_minutes: sDynInterval === "0" ? Math.max(30, Number(sDynCustVal) || 30) : Number(sDynInterval),
      exclusion_action: sExcl,
      threshold_recovery_action: sRecovery,
      idle_action: sIdle,
      api_refresh_minutes: sRefresh === "custom" ? (Number(sRefreshCustVal) || 5) : sRefresh,
      // 不刷新（0）= 关闭调度；选分钟数 = 开始调度。跟暂停开关同步，
      // 让后端已有的暂停逻辑直接生效。
      scheduler_paused: sRefresh === "0" ? "1" : "0",
      settlement_currency: sCurrency,
      traffic_source: sTrafficSource,
      exchange_rate_usd_cny: String(settings.exchange_rate_usd_cny ?? "6.6719"),
      ...ddnsPatch(),
    };
    return saveSettings({ ...patch, ...overrides });
  };

  // ---------- 每日财报（通知设置最上面的每日推送卡片，二个渠道共用同一组开关） ----------
  const [drEnabled, setDrEnabled] = useState(true);
  const [drTime, setDrTime] = useState("00:00");
  useEffect(() => {
    setDrEnabled(settings.daily_report_enabled !== "0");
    setDrTime(String(settings.daily_report_time ?? "00:00"));
  }, [settings]);

  // ---------- 数据清理（站点设置）：每天固定时间自动清理一次 ----------
  const [cleanupTime, setCleanupTime] = useState("03:00");
  useEffect(() => {
    setCleanupTime(String(settings.cleanup_time ?? "03:00"));
  }, [settings]);

  // ---------- 分组新建表单 ----------
  const [showNewGroup, setShowNewGroup] = useState(false);
  // 分组卡片设置区的展开状态放父级（按分组 id 记）：GroupCard 的 key 里含可变
  // 设置字段，保存后 key 变了卡片会重挂载，展开状态放卡片本地会在每次保存后
  // 被重置（设置自动收起）；放父级则保存后仍保持展开。
  const [openGroupSettings, setOpenGroupSettings] = useState<Record<number, boolean>>({});
  const [newGroupName, setNewGroupName] = useState("");
  // 新建分组运行模式：time=定时轮巡 / load_balance=负载均衡 / follow=跟随系统（默认）
  const [newGroupRunMode, setNewGroupRunMode] = useState("follow");
  // 负载均衡下的切换模式：percent=百分比 / gb=固定流量 / dynamic=动态模式 / follow=跟随系统（默认）
  const [newGroupSwitchMode, setNewGroupSwitchMode] = useState("follow");
  // 新建分组时选一个已添加的域名（可选；一个域名只能被选取一次，已被选取的不可选）
  const [newGroupDomain, setNewGroupDomain] = useState("");

  if (authState === "loading") {
    return <div className="app"><p className="muted">{t("加载中…")}</p></div>;
  }
  if (authState === "setup") {
    return (
      <div className="app">
        <SetupScreen onDone={() => { setAuthState("authed"); }} onSkip={() => { setAuthState("authed"); }} theme={theme} setTheme={setTheme} accent={accent} setAccent={setAccent} />
      </div>
    );
  }
  // 本月流量卡片：总额度与已用占比（总额度为 0 时不显示百分比）。
  const totalQuota = accounts.reduce((s, a) => s + ((a.quota_gb as number) ?? 200), 0);
  const totalUsedPct = totalQuota > 0 ? ((status?.total_used_gb ?? 0) / totalQuota * 100) : null;
  // 流量来源：网卡时流量格显示 ↓入站 ↑出站（入站只显示）；CDT 时单值。
  const isNicTraffic = (settings as Any)?.traffic_source === "nic";

  // 当前费用卡片：按结算货币 + 汇率换算成单一货币显示；
  // 汇率缺失/无效、或账单含 USD/CNY 以外币种时，回退按币种分别显示。
  const costConverted = (() => {
    const tc = (status?.total_cost as Any) || {};
    const keys = Object.keys(tc);
    if (keys.length === 0) return null;
    if (keys.some((k) => k !== "USD" && k !== "CNY")) return null;
    const rate = parseFloat(String(settings.exchange_rate_usd_cny ?? ""));
    if (!(rate > 0)) return null;
    const cur = settings.settlement_currency === "CNY" ? "CNY" : "USD";
    const usd = Number(tc.USD || 0);
    const cny = Number(tc.CNY || 0);
    return { total: cur === "CNY" ? cny + usd * rate : usd + cny / rate, cur, rate: String(settings.exchange_rate_usd_cny) };
  })();

  return (
    <div className="app">
      <header>
        <div className="row header-top" style={{ justifyContent: "space-between" }}>
          <div className="row" style={{ alignItems: "center", gap: 10 }}>
            {(settings?.site_logo || settings?.site_logo_default) ? (
              <img src="/api/settings/logo" alt="logo" className="site-logo" />
            ) : null}
            <h1 style={{ margin: 0 }}>{(settings?.site_name as string) || "CDT 面板"}</h1>
          </div>
          <div className={`row header-icons${headerMenuOpen ? " open" : ""}`}>
            {/* 铃铛常驻显示：有更新时带红点角标，没更新时点开能看当前/最新版本、手动检查更新。未登录时隐藏（更新操作要登录）。 */}
            {authState === "authed" && (<div className="theme-menu">
              <button className="btn ghost theme-btn" style={{ position: "relative" }} aria-label={t("面板更新")} title={t("面板更新")} onClick={(e) => {
                if (!updMenuOpen) {
                  // 打开时按铃铛位置落点：右边缘贴铃铛，左右夹在屏幕内（手机上铃铛在左边缘，弹窗不再伸出屏幕外）。
                  const r = e.currentTarget.getBoundingClientRect();
                  const w = Math.min(320, window.innerWidth - 16);
                  setUpdPos({ left: Math.min(Math.max(r.right - w, 8), window.innerWidth - w - 8), top: Math.min(Math.max(r.bottom + 6, 8), window.innerHeight - 160) });
                  // 打开时重查一次更新状态：后端 status 里的 last_run 是实时的，
                  // 只靠登录后那一次查询，失败的更新要等下次登录才看得到。
                  get("/api/update/status").then((r: any) => setUpd(r)).catch(() => {});
                }
                setUpdMenuOpen(!updMenuOpen); setLangMenuOpen(false); setThemeMenuOpen(false);
              }}>
                <BellIcon size={18} />
                <span className="header-icon-label">{t("面板更新")}</span>
                {upd?.update_available && <span className="bell-dot" />}
              </button>
              {updMenuOpen && (
                <>
                  <div className="menu-backdrop" onClick={() => setUpdMenuOpen(false)} />
                  <div ref={updMenuRef} className="menu upd-window" style={updPos ? { position: "fixed", left: updPos.left, top: updPos.top, width: "min(320px, calc(100vw - 16px))", minWidth: 0 } : { minWidth: 260 }}>
                    <div style={{ padding: "8px 10px", fontSize: 14, cursor: "grab", touchAction: "none", userSelect: "none" }} onPointerDown={onUpdDragStart} onPointerMove={onUpdDragMove} onPointerUp={onUpdDragEnd} onPointerCancel={onUpdDragEnd}>
                      <div style={{ display: "flex", alignItems: "center", fontWeight: 700 }}>
                        <span>{upd?.update_available ? t("发现新版本") : t("面板更新")}</span>
                        <svg width="10" height="16" viewBox="0 0 10 16" fill="currentColor" aria-hidden="true" style={{ marginLeft: "auto", color: "var(--muted)" }}><circle cx="2.5" cy="3" r="1.3" /><circle cx="7.5" cy="3" r="1.3" /><circle cx="2.5" cy="8" r="1.3" /><circle cx="7.5" cy="8" r="1.3" /><circle cx="2.5" cy="13" r="1.3" /><circle cx="7.5" cy="13" r="1.3" /></svg>
                      </div>
                      <div className="muted" style={{ marginTop: 4 }}>{t("当前版本")}：{shortVersion(upd?.current_version) || "—"}</div>
                      <div className="muted">{t("最新版本")}：{shortVersion(upd?.latest_version) || "—"}</div>
                      {upd?.latest_message && <div className="muted" style={{ marginTop: 4, whiteSpace: "normal" }}>{String(upd.latest_message).split("\n")[0]}</div>}
                      {upd?.latest_date && <div className="muted">{new Date(upd.latest_date).toLocaleString(lang === "zh" ? "zh-CN" : "en-US")}</div>}
                      {/* 上次更新结果：后端 status 已带 last_run，之前弹窗不显示，失败的更新就悄悄没了下文。现在失败/成功/进行中都显示出来，失败时带原因和时间。 */}
                      {upd?.last_run && (
                        <div className="muted" style={{ marginTop: 4, whiteSpace: "normal", color: upd.last_run.ok ? undefined : "var(--danger, #b91c1c)" }}>
                          {upd.running || upd.last_run.message === "更新进行中" ? `${t("更新进行中")}…` : upd.last_run.ok ? `${t("上次更新成功")}：${upd.last_run.message}` : `${t("上次更新失败")}：${upd.last_run.message}`}
                          {upd.last_run.at ? ` · ${new Date(upd.last_run.at * 1000).toLocaleString(lang === "zh" ? "zh-CN" : "en-US")}` : ""}
                        </div>
                      )}
                    </div>
                    {updCountdown !== null ? (
                      <div style={{ padding: "10px", textAlign: "center" }}>
                        <div style={{ fontSize: 32, fontWeight: 800, lineHeight: 1.1 }}>{updCountdown}</div>
                        <div className="muted" style={{ marginTop: 4 }}>{t("正在更新，倒计时结束后自动刷新")}</div>
                        <div className="muted">{t("新版本上线后会提前刷新")}</div>
                        <div style={{ display: "flex", gap: 8, justifyContent: "center", marginTop: 10 }}>
                          <button onClick={() => location.reload()} title={t("立即刷新页面以加载新版本")}>{t("立即刷新")}</button>
                          <button onClick={() => setUpdCountdown(null)} title={t("取消自动更新倒计时")}>{t("取消倒计时")}</button>
                        </div>
                      </div>
                    ) : (
                      <>
                    <button disabled={updBusy || !upd?.update_available} onClick={async () => {
                        setUpdBusy(true);
                        try {
                          const r: any = await post("/api/update/run", {});
                          if (r.started) {
                            // 更新已开始：弹窗里显示倒计时（60 秒后自动刷新），
                            // 每 2 秒查一次版本，新版本一上线就提前刷新；菜单保持打开。
                            updOldVersionRef.current = String(upd?.current_version || "");
                            updTickRef.current = 0;
                            setUpdCountdown(UPDATE_COUNTDOWN_SECONDS);
                            setMsg(t("更新已开始，容器将重启"));
                          } else {
                            setMsg(r.manual ? `${r.message}：${r.manual}` : (r.message || t("无法在线更新")));
                          }
                        } catch (e: any) { setMsg(e?.message || t("更新失败")); } finally { setUpdBusy(false); }
                      }} title={t("立即更新到最新版本")}>{t("立即更新")}</button>
                      <button disabled={updBusy} onClick={async () => {
                        setUpdBusy(true);
                        try {
                          const r: any = await post("/api/update/check", {});
                          setUpd(r);
                          setMsg(r.update_available ? t("发现新版本") : t("已是最新版本"));
                        } catch (e: any) { setMsg(e?.message || t("检查更新失败")); } finally { setUpdBusy(false); }
                      }} title={t("检查是否有新版本")}>{t("检查更新")}</button>
                      </>
                    )}
                    </div>
                  </>
                )}
            </div>)}
            <div className="theme-menu">
              <button className="btn ghost lang-btn" aria-label={t("语言")} title={t("语言")} onClick={(e) => { flipMenu("lang", 200, e); setLangMenuOpen(!langMenuOpen); setThemeMenuOpen(false); setUpdMenuOpen(false); }}>
                <span className="lang-on">{lang === "zh" ? "中" : "En"}</span>
                <span className="header-icon-label">{t("语言")}</span>
              </button>
              {langMenuOpen && (
                <>
                  <div className="menu-backdrop" onClick={() => setLangMenuOpen(false)} />
                  <div className={menuLeft.lang ? "menu menu-left" : "menu"}>
                    <button className={lang === "zh" ? "sel" : ""} onClick={() => { setLang("zh"); setLangMenuOpen(false); setHeaderMenuOpen(false); }} title={t("切换到简体中文")}>
                      <span>简体中文</span>
                      <span className="menu-check">{lang === "zh" ? "✓" : ""}</span>
                    </button>
                    <button className={lang === "en" ? "sel" : ""} onClick={() => { setLang("en"); setLangMenuOpen(false); setHeaderMenuOpen(false); }} title={t("切换到英文")}>
                      <span>English</span>
                      <span className="menu-check">{lang === "en" ? "✓" : ""}</span>
                    </button>
                  </div>
                </>
              )}
            </div>
            <div className="theme-menu">
              <button className="btn ghost theme-btn" aria-label={t("主题")} title={t("主题")} onClick={(e) => { flipMenu("theme", 200, e); setThemeMenuOpen(!themeMenuOpen); setLangMenuOpen(false); setUpdMenuOpen(false); }}>
                <ThemeIcon theme={theme} size={18} />
                <span className="header-icon-label">{t("主题")}</span>
              </button>
              {themeMenuOpen && (
                <>
                  <div className="menu-backdrop" onClick={() => setThemeMenuOpen(false)} />
                  <div className={menuLeft.theme ? "menu menu-left" : "menu"}>
                    {(["light", "dark", "system"] as const).map((v) => (
                      <button key={v} className={theme === v ? "sel" : ""} onClick={() => { setTheme(v); setThemeMenuOpen(false); setHeaderMenuOpen(false); }} title={t("切换到{theme}主题", { theme: v === "light" ? t("亮色") : v === "dark" ? t("暗色") : t("跟随系统") })}>
                        <span className="menu-ico"><ThemeIcon theme={v} /></span>
                        <span>{t(v === "light" ? "亮色" : v === "dark" ? "暗色" : "跟随系统")}</span>
                        <span className="menu-check">{theme === v ? "✓" : ""}</span>
                      </button>
                    ))}
                  </div>
                </>
              )}
            </div>
            {authState === "authed" ? (
              <button className="btn ghost theme-btn" aria-label={t("退出登录")} title={t("退出登录")} onClick={() => {
                post("/api/auth/logout", {}).catch(() => {});
                setToken(null);
                setTab("dash");
                setAuthState("public");
                setHeaderMenuOpen(false);
              }}>
                <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
                  <path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4" />
                  <polyline points="16 17 21 12 16 7" />
                  <line x1="21" y1="12" x2="9" y2="12" />
                </svg>
                <span className="header-icon-label">{t("退出登录")}</span>
              </button>
            ) : (
              <button className="btn ghost theme-btn" aria-label={t("登录")} title={t("登录")} onClick={() => { setHeaderMenuOpen(false); openLoginModal(); }}>
                <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
                  <path d="M15 3h4a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2h-4" />
                  <polyline points="10 17 15 12 10 7" />
                  <line x1="15" y1="12" x2="3" y2="12" />
                </svg>
                <span className="header-icon-label">{t("登录")}</span>
              </button>
            )}
          </div>
          {/* 手机端右上角折叠：图标收进面板，只留一个 ⋮ 按钮（桌面端隐藏） */}
          <button className="btn ghost theme-btn header-more" aria-label={t("更多")} title={t("更多")} onClick={() => { setHeaderMenuOpen(!headerMenuOpen); setLangMenuOpen(false); setThemeMenuOpen(false); setUpdMenuOpen(false); }}>
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true"><line x1="4" y1="6" x2="20" y2="6" /><line x1="4" y1="12" x2="20" y2="12" /><line x1="4" y1="18" x2="20" y2="18" /></svg>
          </button>
          {headerMenuOpen && <div className="menu-backdrop" onClick={() => setHeaderMenuOpen(false)} />}
        </div>
        <p>{(settings?.site_intro as string)?.trim() ? (settings.site_intro as string) : (tab === "dash" ? t("掌握账户流量、VPS 状态和域名分配。") : tab === "accounts" ? t("管理中国站与国际站账户，按需覆盖全局调度参数。") : tab === "groups" ? t("一个分组只选一种切换模式，1 个分组最多绑定 1 个域名。") : tab === "domains" ? t("管理 Cloudflare 域名，保留现有分配并按需切换账户。") : subTab === "settings" ? t("设置调度规则。") : subTab === "account" ? t("登录与安全、备份与恢复。") : subTab === "notify" ? t("每日推送与事件通知。可同时启用 E-Mail 和 Telegram。") : subTab === "logs" ? t("最近的事件记录，最新的在前面。") : t("货币结算。"))}</p>
        {/* 导航放进页眉里：和页眉一起固定在顶部，滚动时始终可见；手机端
            仍是一行横向滑动（见 styles.css 里 nav 的手机端规则）。 */}
        {authState === "authed" && (
          <nav ref={navRef}>{navInd && <span className="nav-ind" style={{ left: navInd.left, width: navInd.width }} />}{TABS.map(([k, label]) => (
            <button key={k} className={tab === k ? "active" : ""} onClick={() => setTab(k)} title={t("切换到{label}", { label: t(label) })}>{t(label)}</button>
          ))}</nav>
        )}
      </header>
      {tab === "config" && (
        <div className="subtabs" ref={subtabsRef}>{SUB_TABS.map(([k, label]) => (
          <button key={k} className={subTab === k ? "active" : ""} onClick={() => setSubTab(k)} title={t("切换到{label}", { label: t(label) })}>{t(label)}</button>
        ))}</div>
      )}
      {msg && <div className={`toast${msgError ? " toast-error" : ""}`} role="alert"><span>{msg}</span><button className="toast-close" aria-label={t("关闭")} title={t("关闭")} onClick={() => { setMsg(""); setMsgError(false); }}>×</button></div>}
      {connError ? (
        <p className="notice" style={{ marginBottom: 12 }}>{connError}{" "}
          <button className="btn btn-sm" onClick={() => { setConnError(""); checkAuth(); }} title={t("重新尝试连接")}>{t("重试")}</button>
        </p>
      ) : null}
      {loadError && (authState === "authed" || authState === "public") ? (
        <p className="notice" style={{ marginBottom: 12 }}>{loadError}{" "}
          <button className="btn btn-sm" onClick={() => void (authState === "public" ? loadPublic() : load())} title={t("重新加载数据")}>{t("重试")}</button>
        </p>
      ) : null}

      {tab === "dash" && (
        <>
          <div className="dash-overview">
            <div className={`card dash-blue${selectedDash === "total" ? " selected" : ""}`} style={{ fontSize: 14, display: "flex", flexDirection: "column" }} onClick={() => setSelectedDash(selectedDash === "total" ? null : "total")}><h3>{t("服务器总数")}</h3>
              <div style={{ fontSize: 14, fontWeight: 700, lineHeight: 1.2 }}>{accounts.length}</div>
              <div style={{ marginTop: "auto", paddingTop: 8 }}>
                <span style={{ color: "var(--accent)", fontSize: 14 }}>{t("API频率")}：{Number((status?.scheduler as Any)?.api_refresh_minutes ?? (status?.scheduler as Any)?.check_interval_minutes ?? 5) === 0 ? t("不刷新") : `${(status?.scheduler as Any)?.api_refresh_minutes ?? (status?.scheduler as Any)?.check_interval_minutes ?? 5} ${t("分钟")}`}</span>
              </div>
            </div>
            <div className={`card dash-green${selectedDash === "status" ? " selected" : ""}`} style={{ fontSize: 14, display: "flex", flexDirection: "column" }} onClick={() => setSelectedDash(selectedDash === "status" ? null : "status")}><h3>{t("服务器状态")}</h3>
              <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: "6px 8px", marginTop: 8 }}>
                <div style={{ whiteSpace: "nowrap", display: "flex", alignItems: "center", gap: 4 }}>{dotEl("green")}{t("在线")} <b>{accounts.filter((a) => a.status_dot === "green").length}</b></div>
                <div style={{ whiteSpace: "nowrap", display: "flex", alignItems: "center", gap: 4 }}>{dotEl("yellow")}{t("排队")} <b>{accounts.filter((a) => a.status_dot === "yellow").length}</b></div>
                <div style={{ whiteSpace: "nowrap", display: "flex", alignItems: "center", gap: 4 }}>{dotEl("gray")}{t("离队")} <b>{accounts.filter((a) => a.evicted || a.status_label === "离队").length}</b></div>
                <div style={{ whiteSpace: "nowrap", display: "flex", alignItems: "center", gap: 4 }}>{dotEl("red")}{t("停机")} <b>{accounts.filter((a) => a.status_dot === "red" || a.status_dot === "red_pulse").length}</b></div>
                {accounts.some((a) => a.status_label === "未参与") && (
                  <div style={{ whiteSpace: "nowrap", display: "flex", alignItems: "center", gap: 4 }}>{dotEl("gray")}{t("未参与")} <b>{accounts.filter((a) => a.status_label === "未参与").length}</b></div>
                )}
                {accounts.some((a) => a.status_dot === "green_pulse") && (
                  <div style={{ whiteSpace: "nowrap", display: "flex", alignItems: "center", gap: 4 }}>{dotEl("green_pulse")}{t("启动中")} <b>{accounts.filter((a) => a.status_dot === "green_pulse").length}</b></div>
                )}
              </div>
            </div>
            <div className={`card dash-yellow${selectedDash === "traffic" ? " selected" : ""}`} style={{ display: "flex", flexDirection: "column", justifyContent: "center" }} onClick={() => setSelectedDash(selectedDash === "traffic" ? null : "traffic")}><h3>{t("本月流量")}</h3>
              <div className="big"><b>{fmtGb(status?.total_used_gb ?? 0)}</b><span className="plain">/{fmtNum(totalQuota)} G</span></div>
            </div>
            <div className={`card dash-red${selectedDash === "cost" ? " selected" : ""}`} style={{ display: "flex", flexDirection: "column" }} onClick={() => setSelectedDash(selectedDash === "cost" ? null : "cost")}>
              <div style={{ flex: 1, display: "flex", flexDirection: "column", justifyContent: "center" }}><h3>{t("当前费用")}</h3>
              <div className="big">{costConverted ? <><b>{costConverted.total.toFixed(2)}</b> {costConverted.cur}</> : (Object.entries((status?.total_cost as Any) || {}).map(([c, v], i) => <span key={c}>{i > 0 ? " / " : ""}<b>{fmtCost(v)}</b> {c}</span>) || "—")}</div>
              </div>
            </div>
          </div>
          <div className="row" style={{ justifyContent: "space-between", alignItems: "center", marginBottom: 12 }}>
            <StatusSortDots sort={dashSort} onToggle={(g) => setDashSort(dashSort === g ? null : g)} />
            <ViewToggle value={viewMode} onToggle={() => setViewMode(viewMode === "card" ? "list" : "card")} />
          </div>
            {viewMode === "card" ? (
              <div className="grid2">
                {sortAccountsByGroup(accounts, dashSort).map((a) => (
                  <div className={`card server-card${selectedCardId === a.id ? " selected" : ""}`} key={a.id as number} onClick={() => toggleCardSelected(a.id as number)} style={{ marginBottom: 0, display: "flex", flexDirection: "column" }}>
                    <div className="row server-card-head" style={{ justifyContent: "space-between", alignItems: "flex-start", flexWrap: "nowrap" }}>
                      <div style={{ minWidth: 0 }}>{dotEl(a.status_dot, a.status_detail || a.status_label || "")}<b style={{ fontSize: 16, whiteSpace: "nowrap" }}>{a.name as string}</b> <span className={statusPillClass(a.status_dot)}>{a.status_label ? trStatus(a.status_label, lang) : (a.instance_status || t("未知"))}</span>{accountModeLabels(a).map((m) => (
                        <span key={m} className="pill blue" style={{ marginLeft: 4 }}>{m}</span>
                      ))}{a.evicted ? <span className="pill gray" style={{ marginLeft: 6 }}>{t("已跳出")}</span> : null}{a.stop_reason_label ? <span className="pill gray" style={{ marginLeft: 6 }}>{a.stop_reason_label as string}</span> : null}</div>
                    </div>
                    {a.threshold_override_active ? (
                      <div style={{ marginTop: 10, padding: "8px 10px", borderRadius: 8, background: "rgba(217,119,6,0.12)", border: "1px solid rgba(217,119,6,0.35)", fontSize: 13 }}>{t("阀值动作：仅踢出ddns（至本月底流量重置后恢复系统动作）")}</div>
                    ) : (a.evicted && (a.instance_status === "Running" || a.instance_status === "Starting") && (a.exclusion_action_effective === "stop" || a.exclusion_action_effective === "stop_charging") ? (
                      <div style={{ marginTop: 10, padding: "8px 10px", borderRadius: 8, background: "rgba(217,119,6,0.12)", border: "1px solid rgba(217,119,6,0.35)", fontSize: 13, display: "flex", alignItems: "center", justifyContent: "space-between", gap: 8 }}>
                        <span>{t("已超保护阈值，下一轮调度将停机")}</span>
                        <button className="btn" disabled={!!acting[a.id]} onClick={(e) => { e.stopPropagation(); changeThresholdAction(a); }} title={t("把该实例的阀值动作临时改为仅踢出 DDNS")}>{t("更改阀值动作")}</button>
                      </div>
                    ) : null)}
                    <div className="server-card-body">
                      <div className="stats">
                        <div className="stat stat-detail"><span>{t("实例")}</span><b><IdView a={a} copy={false} idChars={4} /></b></div>
                        <div className="stat"><span>{t("区域")}</span><b>{regionWithZone(a)}</b></div>
                        <div className="stat stat-ip"><span>IP</span><b><IpView a={a} copy={false} /></b></div>
                        <div className="stat stat-detail"><span>{t("站点")}</span><b>{a.site === "cn" ? t("中国站") : t("国际站")}</b></div>
                        <div className="stat"><span>{t("流量")}</span>{trafficCell(a, isNicTraffic)}</div>
                        <div className="stat"><span>{t("费用")}</span><b>{fmtCost(a.billing_month_cost)} {a.billing_currency || ""}</b></div>
                      </div>
                    </div>
                  </div>
                ))}
              </div>
            ) : (
              <div className="table-wrap"><table className="overview-table"><thead><tr><th>{t("服务器")}</th><th>{t("区域")}</th><th>IP</th><th>{t("站点")}</th><th>{t("流量")}</th><th>{t("实时费用")}</th><th>{t("阈值")}</th></tr></thead>
                <tbody>{sortAccountsByGroup(accounts, dashSort).map((a) => (
                  <tr key={a.id as number} className={selectedCardId === a.id ? "selected" : ""} onClick={() => toggleCardSelected(a.id as number)}>
                    <td>{dotEl(a.status_dot, a.status_detail || a.status_label || "")}<b>{a.name as string}</b></td>
                    <td>{regionWithZone(a)}</td>
                    <td><IpView a={a} copy={false} /></td>
                    <td>{a.site === "cn" ? t("中国站") : t("国际站")}</td>
                    <td style={{ whiteSpace: "nowrap" }}>{trafficCell(a, isNicTraffic)}</td>
                    <td>{fmtCost(a.billing_month_cost)} {a.billing_currency || ""}</td>
                    <td>{a.protection_threshold_pct ?? settings.protection_threshold_pct ?? 95}%</td>
                  </tr>
                ))}</tbody></table></div>
            )}
        </>
      )}

      {tab === "accounts" && (
        <>
          <div className="row" style={{ justifyContent: "flex-end", marginBottom: 12 }}>
            <ViewToggle value={acctViewMode} onToggle={() => setAcctViewMode(acctViewMode === "card" ? "list" : "card")} />
          </div>
          {acctViewMode === "card" ? (
          <div className="grid2">
          {accounts.map((a) => (
            <div className={`card server-card${selectedCardId === a.id ? " selected" : ""}`} key={a.id as number} onClick={() => toggleCardSelected(a.id as number)}
              style={{ marginTop: 0, marginBottom: 0, display: "flex", flexDirection: "column" }}>
              <div className="row server-card-head" style={{ justifyContent: "space-between", alignItems: "flex-start", flexWrap: "nowrap" }}>
                <div style={{ minWidth: 0 }}>{dotEl(a.status_dot, a.status_detail || a.status_label || "")}<b style={{ fontSize: 16, whiteSpace: "nowrap" }}>{a.name as string}</b> <span className={statusPillClass(a.status_dot)}>{a.status_label ? trStatus(a.status_label, lang) : (a.instance_status || t("未知"))}</span>{accountModeLabels(a).map((m) => (
                  <span key={m} className="pill blue" style={{ marginLeft: 4 }}>{m}</span>
                ))}{a.evicted ? <span className="pill gray" style={{ marginLeft: 6 }}>{t("已跳出")}</span> : null}{a.stop_reason_label ? <span className="pill gray" style={{ marginLeft: 6 }}>{a.stop_reason_label as string}</span> : null}</div>
                <div className="row" style={{ gap: 6, flex: "none" }}>
                  <button className="icon-btn blue" title={t("卡片设置")} onClick={(e) => { e.stopPropagation(); setCardSettingsId(cardSettingsId === a.id ? null : (a.id as number)); }}><Ico label={t("卡片设置")}><circle cx="12" cy="12" r="3" /><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z" /></Ico></button>
                </div>
              </div>
              <div className="server-card-body">
                <div className="stats">
                  <div className="stat stat-detail"><span>{t("实例")}</span><b><IdView a={a} /></b></div>
                  <div className="stat"><span>{t("区域")}</span><b>{regionWithZone(a)}</b></div>
                  <div className="stat stat-ip"><span>IP</span><b><IpView a={a} /></b></div>
                  <div className="stat stat-detail"><span>{t("站点")}</span><b>{a.site === "cn" ? t("中国站") : t("国际站")}</b></div>
                  <div className="stat"><span>{t("流量")}</span>{trafficCell(a, isNicTraffic)}</div>
                  <div className="stat"><span>{t("费用")}</span><b>{fmtCost(a.billing_month_cost)} {a.billing_currency || ""}</b></div>
                </div>
              </div>
              <div className="row server-card-foot" onClick={(e) => e.stopPropagation()} style={{ justifyContent: "flex-end", paddingTop: 12, alignItems: "center" }}>
                <div className="card-actions"><ActionButtons a={a} /></div>
              </div>
            </div>
          ))}
          </div>
          ) : (
          <div className="table-wrap"><table className="accounts-table"><thead><tr><th></th><th>{t("名称")}</th><th>ID</th><th>{t("区域")}</th><th>IP</th><th>{t("站点")}</th><th>{t("流量")}</th><th>{t("费用")}</th><th>{t("阈值")}</th><th>{t("操作")}</th></tr></thead>
            <tbody>{accounts.map((a) => (
              <Fragment key={a.id as number}>
              <tr {...dragProps("account", a.id as number)}
                className={selectedCardId === a.id ? "selected" : ""}
                onPointerDown={(e) => { rowClickGuard.current = { x: e.clientX, y: e.clientY }; }}
                onClick={(e) => { const g = rowClickGuard.current; if (g && (Math.abs(e.clientX - g.x) > 6 || Math.abs(e.clientY - g.y) > 6)) return; toggleCardSelected(a.id as number); }}
                style={{ cursor: "grab", ...(dragOverId === a.id && dragKind === "account" ? { outline: "2px solid var(--accent)", outlineOffset: 2 } : {}), ...(dragId === a.id && dragKind === "account" ? { opacity: 0.5 } : {}) }}>
                <td title={t("拖动排序")}>⠿</td>
                <td>{dotEl(a.status_dot, a.status_detail || a.status_label || "")}<b>{a.name as string}</b> <span className={statusPillClass(a.status_dot)}>{a.status_label ? trStatus(a.status_label, lang) : (a.instance_status || t("未知"))}</span>{a.evicted ? <span className="pill gray" style={{ marginLeft: 6 }}>{t("已跳出")}</span> : null}</td>
                <td><IdView a={a} /></td>
                <td>{regionWithZone(a)}</td>
                <td><IpView a={a} /></td>
                <td>{a.site === "cn" ? t("中国站") : t("国际站")}</td>
                <td style={{ whiteSpace: "nowrap" }}>{trafficCell(a, isNicTraffic)}</td>
                <td>{fmtCost(a.billing_month_cost)} {a.billing_currency || ""}</td>
                <td>{a.protection_threshold_pct ?? settings.protection_threshold_pct ?? 95}%</td>
                <td style={{ whiteSpace: "nowrap" }}><div className="row list-actions" onClick={(e) => e.stopPropagation()} style={{ gap: 6, flexWrap: "nowrap" }}>
                  <button className="icon-btn blue" title={t("卡片设置")} onClick={(e) => { e.stopPropagation(); setCardSettingsId(cardSettingsId === a.id ? null : (a.id as number)); }}><Ico label={t("卡片设置")}><circle cx="12" cy="12" r="3" /><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z" /></Ico></button>
                  <ActionButtons a={a} />
                </div></td>
              </tr>
              </Fragment>
            ))}</tbody></table></div>
          )}
          <div className="row" style={{ justifyContent: "flex-end", marginTop: 12 }}>
            <button className="btn" onClick={() => setEditingId("new")} title={t("添加一个新的实例")}>{t("+ 添加实例")}</button>
          </div>
        </>
      )}

      {tab === "domains" && (
        <>
        <div className="card">
          <div style={{ marginBottom: 12 }}><b style={{ fontSize: 16 }}>{t("域名列表")}</b></div>
          <div className="table-wrap"><table className="domains-table"><thead><tr><th>{t("优先顺序")}</th><th>{t("域名")}</th><th>{t("分组")}</th><th>Zone</th><th>{t("当前记录快照")}</th><th>{t("记录设置")}</th><th>{t("操作")}</th></tr></thead>
            <tbody>{domains.map((d, i) => {
              const cur = accounts.find((a) => a.id === d.current_account_id);
              const editing = editDomId === d.id;
              // 域名行内编辑自动保存：改完即存，不退出编辑态（点叉号退出）；没改过不发请求
              const saveDomEdit = (nm0: string, grp0: string) => {
                const nm = nm0.trim();
                if (!nm) { setMsg(t("请填写域名")); return; }
                const newGid = grp0 === "" ? null : Number(grp0);
                if (nm === d.name && newGid === (d.group_id ?? null)) return;
                const payload: Any = { name: nm, zone: (settings.cloudflare_zone as string) || nm.split(".").slice(-2).join("."), group_id: newGid };
                if (nm !== d.name) { payload.current_account_id = null; payload.current_ip = ""; payload.fallback_active = 0; }
                run(() => put(`/api/domains/${d.id}`, payload), t("已保存成功"));
              };
              return (
              <tr key={d.id as number} {...(editing ? {} : dragProps("domain", d.id as number))}
                style={{ cursor: editing ? "default" : "grab", ...(dragOverId === d.id && dragKind === "domain" ? { outline: "2px solid var(--accent)", outlineOffset: 2 } : {}), ...(dragId === d.id && dragKind === "domain" ? { opacity: 0.5 } : {}) }}>
                <td title={t("拖动排序")}>⠿</td>
                <td>{editing ? <input value={editDomName} onChange={(e) => setEditDomName(e.target.value)} onBlur={() => saveDomEdit(editDomName, editDomGroup)} style={{ width: "100%" }} /> : <b>{d.name as string}</b>}</td>
                <td>{editing ? (
                  <select value={editDomGroup} onChange={(e) => { const gv = e.target.value; setEditDomGroup(gv); saveDomEdit(editDomName, gv); }}>
                    <option value="">{t("未分组")}</option>
                    {groups.map((g) => {
                      const bound = domains.some((x) => x.id !== d.id && x.group_id === g.id);
                      return <option key={g.id as number} value={g.id as number} disabled={bound}>{g.name as string}{bound ? t("（已绑定域名，不可选）") : ""}</option>;
                    })}
                  </select>
                ) : (<>{groupName(d.group_id)}{d.group_id ? (<><br /><span className="pill">{groupMode(d.group_id) === "time" ? t("定时轮巡") : t("负载均衡")}</span></>) : null}</>)}</td>
                <td>{d.zone as string || t("自动发现")}</td>
                <td>{dotEl(cur?.status_dot, cur?.status_detail || cur?.status_label || "")}　A　{(d.current_ip as string) || "—"}<br /><span className="muted">{d.fallback_active ? t("备用地址生效中") : (cur?.name as string) || ""}{cur ? (<>（<span style={{ color: dotColor(cur.status_dot) }}>{cur.status_label ? trStatus(cur.status_label, lang) : (cur.instance_status || "")}</span>）</>) : ""}</span></td>
                <td><span className="pill blue">{t("仅 DNS")}</span><br /><span className="muted">{t("TTL 自动")}</span></td>
                <td>{editing ? (
                  <div className="row list-actions" style={{ gap: 6, flexWrap: "nowrap" }}>
                    <button className="icon-btn" title={t("取消")} onClick={() => setEditDomId(null)}>
                      <Ico label={t("取消")}><line x1="18" y1="6" x2="6" y2="18" /><line x1="6" y1="6" x2="18" y2="18" /></Ico>
                    </button>
                    <span style={{ width: 30, flex: "none" }} />
                    <button className="icon-btn danger" title={t("删除")} onClick={() => { if (confirm(t("删除域名 {name}？", { name: d.name }))) { setEditDomId(null); run(() => del(`/api/domains/${d.id}`), t("已删除")); } }}>
                      <Ico label={t("删除")}><polyline points="3 6 5 6 21 6" /><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /><line x1="10" y1="11" x2="10" y2="17" /><line x1="14" y1="11" x2="14" y2="17" /></Ico>
                    </button>
                  </div>
                ) : (
                  <div className="row list-actions" style={{ gap: 6, flexWrap: "nowrap" }}>
                    <button className="icon-btn" title={t("编辑")} onClick={() => { setEditDomId(d.id as number); setEditDomName(d.name as string); setEditDomGroup(d.group_id ? String(d.group_id) : ""); }}>
                      <Ico label={t("编辑")}><path d="M17 3a2.828 2.828 0 1 1 4 4L7.5 20.5 2 22l1.5-5.5L17 3z" /></Ico>
                    </button>
                  </div>
                )}</td></tr>
              ); })}</tbody></table></div>
          <div className="row" style={{ justifyContent: "flex-end", marginTop: 12 }}>
            <button className="btn" onClick={() => { setAddDomName(""); setShowAddDom(true); }} title={t("添加一个新的域名")}>{t("+ 添加域名")}</button>
          </div>
          {showAddDom && (
            <div className="modal-overlay" onClick={() => void submitAddDomain(true)}>
              <div className="modal" onClick={(e) => { e.stopPropagation(); if (isDragHandleTarget(e.target as HTMLElement)) void submitAddDomain(false); }}>
                <h3>{t("+ 添加域名")}</h3>
                <div style={{ marginTop: 12 }}>
                  <label className="req">{t("域名 *")}</label>
                  <input placeholder={t("域名，如 www.example.xyz")} value={addDomName} onChange={(e) => setAddDomName(e.target.value)} style={{ width: "100%" }} />
                </div>
                <div className="row" style={{ justifyContent: "flex-end", marginTop: 16 }}>
                  <button className="btn ghost" onClick={() => setShowAddDom(false)} title={t("取消，不添加域名并关闭对话框")}>{t("取消")}</button>
                  <button className="btn" title={t("添加")} onClick={() => {
                    if (!addDomName.trim()) { setMsg(t("请填写域名")); return; }
                    void submitAddDomain(true);
                  }}>{t("添加")}</button>
                </div>
              </div>
            </div>
          )}
        </div>
        <div className="card"><h2>{t("DDNS 设置")}</h2>
          <div className="form2" style={{ paddingLeft: "2em" }}>
            <div><label className="req">{t("域名 *")}</label>
              <input type="text" id="cf-zone" defaultValue={(settings.cloudflare_zone as string) || ""} placeholder={t("Zone 名，如 domainname.com")} onBlur={() => saveSettings(ddnsPatch())} /></div>
            <div><label className="lbl">{t("账户邮箱")}</label>
              <input type="text" id="cf-email" defaultValue={(settings.cloudflare_email as string) || ""} placeholder={t("Cloudflare 账户邮箱")} onBlur={() => saveSettings(ddnsPatch())} /></div>
            <div><label className="req">{t("Cloudflare API Token *")}</label>
              <input type="password" id="cf-token" key={String(settings.cloudflare_configured)} defaultValue={settings.cloudflare_configured ? SECRET_MASK : ""} placeholder={settings.cloudflare_configured ? t("已配置，留空保持不变") : t("未配置，填写 Cloudflare API Token")} onFocus={secretFocus} onBlur={(e) => { secretBlurRestore(e, Boolean(settings.cloudflare_configured)); saveSettings(ddnsPatch()); }} />
              <p className="muted">{settings.cloudflare_configured ? t("已配置。留空保存时保持不变，只有填了新值才更新。") : t("未配置。填写后才能执行 DDNS 更新。")}</p></div>
            <div><label className="req">{t("时区 *")}</label>
              <select defaultValue={String(settings.timezone ?? "Asia/Shanghai")} id="s-timezone" onChange={() => saveSettings(ddnsPatch())}>
                {(timezones.length ? timezones : TZ_FALLBACK).map((tz) => (
                  <option key={tz.value} value={tz.value}>{tz.label}</option>
                ))}
              </select></div>
          </div>
        </div>
        </>
      )}

      {tab === "groups" && (
        <>
          {groups.map((g) => (
            <GroupCard key={`${g.id}-${g.name}-${g.switch_mode ?? "follow"}-${g.interval_hours}-${g.custom_interval_minutes}-${g.interval_start_time}-${g.switch_diff_pct}-${g.switch_diff_gb}-${g.exclusion_action ?? ""}-${g.recovery_action ?? ""}-${g.idle_action ?? ""}`}
              g={g} settings={settings} accounts={accounts} domains={domains} dotEl={dotEl} run={run} setMsg={setMsg}
              showSettings={!!openGroupSettings[g.id as number]}
              onToggleSettings={() => setOpenGroupSettings((m) => ({ ...m, [g.id as number]: !m[g.id as number] }))}
              dragProps={dragProps("group", g.id as number)} dragOver={dragOverId === g.id && dragKind === "group"} dragging={dragId === g.id && dragKind === "group"} />
          ))}
          {showNewGroup && (
            <div className="instance-form" style={{ marginBottom: 12 }}>
              <label className="req">{t("分组名 *")}</label>
              <input value={newGroupName} onChange={(e) => setNewGroupName(e.target.value)} placeholder={t("如 分组C")} />
              <label className="lbl" style={{ marginTop: 12 }}>{t("运行模式")}</label>
              <Seg value={newGroupRunMode} options={[
                { value: "time", label: t("定时轮巡") },
                { value: "load_balance", label: t("负载均衡") },
                { value: "follow", label: t("跟随系统"), title: t("运行模式继承全局设置") },
              ]} onChange={setNewGroupRunMode} />
              {newGroupRunMode === "load_balance" && (<>
                <label className="lbl" style={{ marginTop: 12 }}>{t("切换模式")}</label>
                <Seg value={newGroupSwitchMode} options={[
                  { value: "percent", label: t("百分比（%）"), title: t("使用率差值 ≥ 阀值% 时，切到剩余流量最多的服务器") },
                  { value: "gb", label: t("固定流量（GB）"), title: t("已用流量差值 ≥ 阀值 GB 时，切到剩余流量最多的服务器") },
                  { value: "dynamic", label: t("动态模式"), title: t("每到间隔切到剩余流量最多的服务器，不看流量差值") },
                  { value: "follow", label: t("跟随系统"), title: t("负载均衡参数继承全局设置") },
                ]} onChange={setNewGroupSwitchMode} />
              </>)}
              <label className="lbl" style={{ marginTop: 12 }}>{t("选择域名")}</label>
              <select value={newGroupDomain} onChange={(e) => setNewGroupDomain(e.target.value)} style={{ width: "100%" }}>
                <option value="">{t("暂不选择域名")}</option>
                {domains.map((d) => {
                  const boundGroup = d.group_id ? groups.find((g) => g.id === d.group_id) : null;
                  return <option key={d.id as number} value={d.id as number} disabled={Boolean(boundGroup)}>{d.name as string}{boundGroup ? t("（已被 {group} 选取）", { group: boundGroup.name }) : ""}</option>;
                })}
              </select>
              {domains.filter((d) => !d.group_id).length === 0 && (
                <div className="row" style={{ marginTop: 8 }}>
                  <span className="muted">{t("请先创建域名")}</span><span className="spacer" />
                  <button className="btn ghost" onClick={() => { setShowNewGroup(false); setNewGroupName(""); setNewGroupRunMode("follow"); setNewGroupSwitchMode("follow"); setNewGroupDomain(""); setTab("domains"); setAddDomName(""); setShowAddDom(true); }} title={t("前往域名管理创建域名")}>{t("去创建域名")}</button>
                </div>
              )}
              <div className="row" style={{ justifyContent: "flex-end", marginTop: 12 }}>
                <button className="btn ghost" onClick={() => { setShowNewGroup(false); setNewGroupName(""); setNewGroupRunMode("follow"); setNewGroupSwitchMode("follow"); setNewGroupDomain(""); }} title={t("取消，不创建分组并关闭对话框")}>{t("取消")}</button>
                <button className="btn" title={t("创建分组")} onClick={() => {
                  if (!newGroupName.trim()) { setMsg(t("请填写分组名")); return; }
                  const payload: Any = { name: newGroupName.trim(),
                    switch_diff_mode: null, switch_diff_pct: null, switch_diff_gb: null, dynamic_interval_minutes: null,
                    ...(newGroupDomain ? { domain_id: Number(newGroupDomain) } : {}) };
                  if (newGroupRunMode === "follow") payload.switch_mode = null;
                  else if (newGroupRunMode === "time") payload.switch_mode = "time";
                  else if (newGroupSwitchMode === "dynamic") payload.switch_mode = "dynamic";
                  else if (newGroupSwitchMode === "percent" || newGroupSwitchMode === "gb") {
                    payload.switch_mode = "load_balance";
                    payload.switch_diff_mode = newGroupSwitchMode;
                    // 百分比/固定流量：带上全局差值作初始值（与分组卡片从跟随系统切出来时同款）
                    payload.switch_diff_pct = Number(settings.switch_diff_pct ?? 10) || 10;
                    payload.switch_diff_gb = Number(settings.switch_diff_gb ?? 10) || 10;
                  } else payload.switch_mode = "load_balance";
                  run(() => post("/api/groups", payload), t("分组已创建"));
                  setShowNewGroup(false); setNewGroupName(""); setNewGroupRunMode("follow"); setNewGroupSwitchMode("follow"); setNewGroupDomain("");
                }}>{t("创建分组")}</button>
              </div>
            </div>
          )}
          <div className="row" style={{ justifyContent: "flex-end" }}>
            <button className="btn" onClick={() => setShowNewGroup(!showNewGroup)} title={t("新建一个分组")}>{t("+ 新建分组")}</button>
          </div>
        </>
      )}

      {tab === "config" && subTab === "settings" && (
        <>
          <div className="card"><h2>{t("参数设置")}</h2><p className="muted">{t("账户未配置覆盖值时，使用以下全局设置。")}</p>
            <div className="notice" style={{ marginBottom: 0, marginLeft: "2em" }}><b>{t("切换模式按分组设置优先，请到「分组管理」选择。")}</b>
              {t("一个分组只选一种模式（定时轮巡 / 负载均衡 / 动态模式），不同分组可以选不同模式。这里的时间/差值参数是")}
              <b>{t("新建分组的默认值")}</b>
              {t("，分组里未填的项继承这里的值。")}
              <button className="btn" style={{ marginLeft: 8 }} onClick={() => setTab("groups")} title={t("前往分组管理页面")}>{t("去分组管理")}</button>
            </div>
            <div className="form2" style={{ paddingLeft: "2em", gridTemplateColumns: "1fr" }}>
              <div><label className="req">{t("月度流量额度 *（G）")}</label><input defaultValue={String(settings.quota_gb ?? 200)} id="s-quota" onBlur={() => saveParamSettings()} /></div>
              <div><label className="req">{t("流量保护阈值 *（%）")}</label><input defaultValue={String(settings.protection_threshold_pct ?? 95)} id="s-prot" onBlur={() => saveParamSettings()} /></div>
            </div>
            {/* 运行模式（全局）：在负载均衡上面；两项，定时轮巡 / 负载均衡。
                动态模式仍在下面的负载均衡切换方式里选（选了动态模式后顶层
                仍显示负载均衡，与分组卡片顶层同款映射）。 */}
            <div style={{ marginTop: 12 }}>
              <label className="lbl" style={{ fontSize: 16 }}>{t("运行模式")}</label>
              <div style={{ paddingLeft: "2em" }}><Seg value={sRunMode} options={[
                { value: "time", label: t("定时轮巡") },
                { value: "load_balance", label: t("负载均衡") },
              ]} onChange={(v) => { setSRunMode(v); saveParamSettings({ switch_mode: v }); }} /></div>
            </div>
            {/* 运行模式=负载均衡时显示负载均衡段，=定时轮巡时隐藏（与分组卡片同款；
                阈值动作/阈值恢复与 API 刷新时间不跟随，始终显示）。 */}
            {sRunMode !== "time" && (<>
            {/* 负载均衡：切换模式在上，切换阀值在下（不再左右两列）；切换阀值
                的父级“负载均衡”字已取消，只留单行缩进标签（与分组卡片同款）。 */}
            <div>
              <div><label className="req"><span style={{ paddingLeft: "2em" }}>{t("切换模式")}</span></label>
                <div style={{ paddingLeft: "2em" }}><Seg value={sMode} options={[
                  { value: "percent", label: t("百分比（%）") },
                  { value: "gb", label: t("固定流量（GB）") },
                  { value: "dynamic", label: t("动态模式"), title: t("每到间隔切到剩余流量最多的服务器，不看流量差值") },
                ]} onChange={(v) => { if (v === "dynamic") { setSMode("dynamic"); saveParamSettings({ switch_mode: "dynamic" }); } else { setSMode(v); setSDiffMode(v); saveParamSettings({ switch_mode: "load_balance", switch_diff_mode: v }); } }} /></div></div>
              {sMode === "percent" ? (
                <div style={{ marginTop: 12 }}><label className="req"><span style={{ paddingLeft: "2em" }}>{t("切换阀值 *（%）")}</span></label><div style={{ paddingLeft: "2em" }}><input defaultValue={String(settings.switch_diff_pct ?? 10)} id="s-diff" onBlur={() => saveParamSettings()} /></div></div>
              ) : sMode === "gb" ? (
                <div style={{ marginTop: 12 }}><label className="lbl"><span style={{ paddingLeft: "2em" }}>{t("切换阀值（GB）")}</span></label><div style={{ paddingLeft: "2em" }}><input defaultValue={String(settings.switch_diff_gb ?? 10)} id="s-diffgb" onBlur={() => saveParamSettings()} /></div></div>
              ) : null}
            </div>
            {sMode === "dynamic" && (
            <div style={{ marginTop: 12 }}>
              <div className="form2">
                <div><label className="lbl" style={{ paddingLeft: "2em" }}>{t("切换时间")}</label>
                  <div style={{ paddingLeft: "2em" }}><Seg value={sDynInterval} options={[
                    { value: "30", label: t("30 分钟") }, { value: "60", label: t("60 分钟") },
                    { value: "90", label: t("90 分钟") },
                    { value: "0", label: t("自定义"), sub: sDynInterval === "0" && (Number(sDynCustVal) || 0) > 0 ? `${sDynCustVal} ${t("分钟")}` : undefined },
                  ]} onChange={(v) => { if (v === "0") { setSDynCustVal(String(Math.max(30, Number(sDynCustVal) || 30))); setShowSDynCustom(true); return; } setSDynInterval(v); saveParamSettings({ dynamic_interval_minutes: Number(v) }); }} /></div></div>
              </div>
              {showSDynCustom && (
                <CustomValueDialog title={t("自定义切换时间")} label={t("自定义间隔（分钟，最少 30）")} cancel={t("取消")} ok={t("确定")}
                  onSave={() => { const v = Math.max(30, Number(sDynCustVal) || 30); setSDynCustVal(String(v)); setSDynInterval("0"); saveParamSettings({ dynamic_interval_minutes: v }); setShowSDynCustom(false); }}
                  onClose={() => setShowSDynCustom(false)}>
                  <input type="number" min={30} value={sDynCustVal} onChange={(e) => setSDynCustVal(e.target.value)} style={{ width: "100%", maxWidth: 120 }} />
                </CustomValueDialog>)}
              <div style={{ color: "var(--accent)", fontSize: 12, marginTop: 6, paddingLeft: "2em" }}>{t("每到间隔切到剩余流量最多的服务器，不看流量差值。分组未填间隔时继承这里。")}</div>
            </div>
            )}
            </>)}
            <div style={{ marginTop: 12 }}>
            {sRunMode === "time" && (<div className="form2">
              <div><label className="lbl" style={{ paddingLeft: "2em" }}>{t("轮巡周期")}</label>
                <div style={{ paddingLeft: "2em" }}><Seg value={sInterval} options={[
                  { value: "3", label: t("3 小时") },
                  { value: "6", label: t("6 小时") }, { value: "12", label: t("12 小时") },
                  { value: "0", label: t("自定义"), sub: sInterval === "0" && (parseFloat(sCustVal) || 0) > 0 ? `${sCustVal} ${sCustUnit === "day" ? t("天") : sCustUnit === "hour" ? t("小时") : t("分钟")}` : undefined },
                ]} onChange={(v) => { if (v === "0") { setShowSIntervalCustom(true); return; } setSInterval(v); saveParamSettings({ interval_hours: v }); }} /></div></div>
              {showSIntervalCustom && (
                <CustomValueDialog title={t("自定义轮巡周期")} label={t("自定义间隔")} cancel={t("取消")} ok={t("确定")}
                  onSave={() => { setSInterval("0"); saveParamSettings({ interval_hours: "0" }); setShowSIntervalCustom(false); }}
                  onClose={() => setShowSIntervalCustom(false)}>
                  <div className="row" style={{ alignItems: "center" }}>
                    <input type="number" min={0} value={sCustVal} onChange={(e) => setSCustVal(e.target.value)} style={{ width: "100%", maxWidth: 120 }} />
                    <Seg value={sCustUnit} options={[
                      { value: "minute", label: t("分钟") },
                      { value: "hour", label: t("小时") },
                      { value: "day", label: t("天") },
                    ]} onChange={changeCustUnit} />
                  </div>
                </CustomValueDialog>)}
            </div>)}
            <div style={{ marginTop: 12, paddingLeft: "2em" }}>
              <label className="lbl">{t("闲时动作")}</label>
              <Seg value={sIdle} options={[
                { value: "none", label: t("不处理"), title: t("不处理：未在服务的实例保持运行（现有行为）") },
                { value: "stop_charging", label: t("节省停机"), title: t("未在服务的实例闲时节省停机，切换前提前拉起") },
                { value: "stop", label: t("停机"), title: t("未在服务的实例闲时停机，切换前提前拉起") },
              ]} onChange={(v) => { setSIdle(v); saveParamSettings({ idle_action: v }); }} />
            </div>
            <div style={{ marginTop: 12, paddingLeft: "2em" }}>
              <label className="lbl">{t("阈值动作")}</label>
              <Seg value={sExcl} options={[
                { value: "none", label: t("踢出DDNS"), title: t("只踢出 DDNS，实例继续运行，不停机") },
                { value: "stop_charging", label: t("节省停机"), title: t("停机并停止计费，节省费用") },
                { value: "stop", label: t("停机"), title: t("普通停机，停机后继续计费") },
              ]} onChange={(v) => { setSExcl(v); saveParamSettings({ exclusion_action: v }); }} />
            </div>
            <div style={{ marginTop: 12, paddingLeft: "2em" }}>
              <label className="lbl">{t("阈值恢复")}</label>
              <Seg value={sRecovery} options={[
                { value: "start", label: t("恢复时拉起（默认）"), title: t("流量恢复后自动拉起实例") },
                { value: "keep_stopped", label: t("恢复入池但保持停机"), title: t("流量恢复后重新加入轮巡，但保持停机") },
              ]} onChange={(v) => { setSRecovery(v); saveParamSettings({ threshold_recovery_action: v }); }} />
            </div>
            <div style={{ marginTop: 12 }}>
              <label className="req" style={{ fontSize: 16 }}>{t("API 刷新时间 *（分钟）")}</label>
              <div style={{ paddingLeft: "2em" }}><Seg value={sRefresh} options={[
                { value: "5", label: t("5 分钟") }, { value: "10", label: t("10 分钟") },
                { value: "30", label: t("30 分钟") },
                { value: "custom", label: t("自定义"), sub: sRefresh === "custom" && (Number(sRefreshCustVal) || 0) > 0 ? `${sRefreshCustVal} ${t("分钟")}` : undefined },
                { value: "0", label: t("不刷新"), title: t("不刷新=暂停调度，选分钟数=恢复运行") },
              ]} onChange={(v) => { if (v === "custom") { setShowSRefreshCustom(true); return; } setSRefresh(v); saveParamSettings({ api_refresh_minutes: v, scheduler_paused: v === "0" ? "1" : "0" }); }} /></div>
              {showSRefreshCustom && (
                <CustomValueDialog title={t("自定义刷新时间")} label={t("自定义刷新时间（分钟）")} cancel={t("取消")} ok={t("确定")}
                  onSave={() => { setSRefresh("custom"); saveParamSettings({ api_refresh_minutes: Number(sRefreshCustVal) || 5, scheduler_paused: "0" }); setShowSRefreshCustom(false); }}
                  onClose={() => setShowSRefreshCustom(false)}>
                  <input type="number" min={1} value={sRefreshCustVal} onChange={(e) => setSRefreshCustVal(e.target.value)} style={{ width: "100%", maxWidth: 120 }} />
                </CustomValueDialog>)}
            </div>
            <div style={{ marginTop: 12 }}>
              <label className="lbl" style={{ fontSize: 16 }}>{t("流量来源")}</label>
              <div style={{ paddingLeft: "2em" }}><Seg value={sTrafficSource} options={[
                { value: "cdt", label: t("CDT 接口"), title: t("CDT 接口读月累计流量（约滞后 5 小时）") },
                { value: "nic", label: t("网卡实时"), title: t("云监控读网卡实时速率并累计月用量") },
              ]} onChange={(v) => { setSTrafficSource(v); saveParamSettings({ traffic_source: v }); }} /></div>
              <div className="muted" style={{ fontSize: 12, marginTop: 6, paddingLeft: "2em" }}>{t("两路流量每轮都读，切换后显示和判断立即跟着走。网卡实时需 AK 有云监控权限。")}</div>
            </div>
            </div>
          </div>
        </>
      )}

      {tab === "config" && subTab === "other" && (
        <>
          <SiteInfoCard settings={settings} setMsg={setMsg} load={load} />
          <div className="card"><h2>{t("主题设置")}</h2>
            <p className="muted">{t("页面外观，与页眉右上角的主题切换同步。")}</p>
            <div style={{ paddingLeft: "2em" }}>
              <label className="lbl">{t("导航特效")}</label>
              <Seg value={navFx} options={[
                { value: "scale", label: t("放大回弹") },
                { value: "gradient", label: t("渐变填充") },
                { value: "shine", label: t("光泽扫过") },
              ]} onChange={(v) => setNavFx(v)} />
              <label className="lbl" style={{ marginTop: 16 }}>{t("主题风格")}</label>
              <Seg value={accent} options={ACCENTS.map((a) => ({ value: a.id, label: lang === "zh" ? a.zh : a.en }))} onChange={(v) => setAccent(v)} />
            </div>
          </div>
          <div className="card"><h2>{t("货币结算")}</h2>
            <div style={{ paddingLeft: "2em" }}>
            <label className="lbl">{t("结算货币")}</label>
            <Seg value={sCurrency} options={[
              { value: "USD", label: "USD" },
              { value: "CNY", label: "CNY" },
            ]} onChange={(v) => { setSCurrency(v); setSettings((s) => ({ ...s, settlement_currency: v })); saveParamSettings({ settlement_currency: v }); }} />
            <div style={{ marginTop: 8 }}>
              <label className="lbl">{t("汇率")}</label>
              <div>1 USD = {String(settings.exchange_rate_usd_cny ?? "6.6719")} CNY</div>
            </div>
            </div>
          </div>
          <div className="card"><h2>{t("数据清理")}</h2>
            <div style={{ paddingLeft: "2em" }}>
              <label className="lbl">{t("清理时间")}</label>
              <div><input type="time" value={cleanupTime} onChange={(e) => setCleanupTime(e.target.value)} onBlur={() => saveSettings({ cleanup_time: cleanupTime || "03:00" })} /></div>
              <div className="muted" style={{ fontSize: 12, marginTop: 8 }}>
                {(status?.cleanup as Any) ? t("上次清理 {at}：事件 {e} 条、流量采样 {s} 条、临时文件 {f} 个、回收 {size}", {
                  at: (status?.cleanup as Any).ran_at ?? "", e: (status?.cleanup as Any).events_deleted ?? 0,
                  s: (status?.cleanup as Any).traffic_samples_deleted ?? 0, f: (status?.cleanup as Any).temp_files_deleted ?? 0,
                  size: fmtSize((status?.cleanup as Any).db_size_reclaimed ?? 0),
                }) : t("尚未清理")}
              </div>
              <div className="row" style={{ justifyContent: "flex-end", marginTop: 12 }}>
                <button className="icon-btn danger" title={t("立即清理")} onClick={doCleanupNow} disabled={busy}><Ico label={t("立即清理")}><polyline points="3 6 5 6 21 6" /><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" /><line x1="10" y1="11" x2="10" y2="17" /><line x1="14" y1="11" x2="14" y2="17" /></Ico></button>
              </div>
            </div>
          </div>
        </>
      )}

      {tab === "config" && subTab === "account" && (
        <>
          <LoginSecurity settings={settings} saveSettings={saveSettings} setMsg={setMsg} />
          <BackupCard settings={settings} saveSettings={saveSettings} saveSettingsStrict={saveSettingsStrict} setMsg={setMsg} load={load} />
        </>
      )}

      {tab === "config" && subTab === "notify" && (
        <>
          <DailyReportCard drTime={drTime}
            setDrTime={setDrTime} saveSettings={saveSettings} showError={showError} />
          <ChannelCard kind="telegram" settings={settings} saveSettings={saveSettings} run={run} />
          <ChannelCard kind="email" settings={settings} saveSettings={saveSettings} run={run} />
          <div className="card"><h2>{t("通知事件")}</h2>
            <p className="muted">{t("应用于所有已启用渠道。关闭期间仍跟踪状态，重新开启不补发历史事件。")}</p>
            <div className="row" style={{ padding: "6px 0 6px 2em" }}>
              <span>{t("每日推送")}</span><span className="spacer" />
              <Toggle checked={drEnabled} label={t("每日推送")}
                onChange={(v) => { setDrEnabled(v); saveSettings({ daily_report_enabled: v ? "1" : "0" }); }} />
            </div>
            {(["instance_status", "group_change", "threshold_alarm", "update_available"] as const).map((k) => {
              const label = ({ instance_status: t("实例状态"), threshold_alarm: t("阈值报警"), group_change: t("分组动态"), update_available: t("面板更新") } as Any)[k] as string;
              return (
                <div className="row" key={k} style={{ padding: "6px 0 6px 2em" }}>
                  <span>{label}</span><span className="spacer" />
                  <Toggle checked={settings[`notify_${k}`] === "1"} label={label}
                    onChange={(v) => saveSettings({ [`notify_${k}`]: v ? "1" : "0" })} />
                </div>
              );
            })}
            <p className="muted">{t("持续故障仅在首次发生和恢复时通知。测试使用已保存的配置，调度暂停时也可发送。")}</p>
          </div>
        </>
      )}

      {tab === "config" && subTab === "logs" && (
        <div className="card"><h2>{t("日志统计")}</h2>
          <div className="row" style={{ marginBottom: 12 }}>
            <button className="btn ghost" onClick={() => loadLogs()} title={t("重新加载最新的操作日志")}>{t("刷新日志")}</button>
          </div>
          {logs.length === 0 && <p className="muted">{t("暂无日志。")}</p>}
          {logs.map((e) => (
            <div key={e.id as number} className="row" style={{ padding: "6px 0" }}>
              <span>•</span><span style={{ fontSize: 13, fontWeight: 700 }}>{e.title as string}</span><span className="muted">{accentNums(e.detail as string)}</span>
              <span className="spacer" />
              <span className="muted">{e.created_at ? new Date((e.created_at as number) * 1000).toLocaleString(lang === "zh" ? "zh-CN" : "en-US", { hour12: false }) : ""}</span>
            </div>
          ))}
        </div>
      )}
      <SiteFooter version={authState === "authed" ? releaseTag(upd?.current_version) || undefined : undefined} />
      {loginModalOpen && (
        <div className="modal-overlay" onClick={() => setLoginModalOpen(false)}>
          <div ref={loginModalRef} className="modal modal-wd" style={loginPos ? { position: "fixed", left: loginPos.left, top: loginPos.top, width: "min(420px, calc(100vw - 32px))", margin: 0 } : { width: "min(420px, calc(100vw - 32px))", margin: 0 }} onClick={(e) => e.stopPropagation()}>
            <div style={{ display: "flex", alignItems: "center", gap: 10, cursor: "grab", touchAction: "none", userSelect: "none", padding: "2px 2px 12px" }} onPointerDown={onLoginDragStart} onPointerMove={onLoginDragMove} onPointerUp={onLoginDragEnd} onPointerCancel={onLoginDragEnd}>
              {(authInfo.site_logo as boolean) ? (
                <img src="/api/settings/logo" alt="logo" style={{ height: 28, maxWidth: 96, objectFit: "contain", flex: "none" }} />
              ) : null}
              <span style={{ fontSize: 18, fontWeight: 700 }}>{(authInfo.site_name as string) || "CDT 面板"}</span>
              <button className="icon-btn" style={{ marginLeft: "auto" }} aria-label={t("关闭")} title={t("关闭")} onClick={() => setLoginModalOpen(false)}>×</button>
            </div>
            <LoginFormCard info={authInfo} oauthMsg={oauthMsg} onDone={handleLoginDone} hideTitle />
          </div>
        </div>
      )}
      {instModalOpen && (
        <div className="modal-overlay" onClick={() => void closeInstModalWithSave()}>
          <div ref={instModalRef} className="modal modal-wd" style={{ ...(instPos ? { position: "fixed", left: instPos.left, top: instPos.top } : {}), width: "min(680px, calc(100vw - 32px))", margin: 0, display: "flex", flexDirection: "column", maxHeight: "calc(100dvh - 40px)", overflow: "hidden", touchAction: "pan-y", cursor: instDragging ? "grabbing" : "grab", userSelect: instDragging ? "none" : undefined }} onClick={(e) => e.stopPropagation()} onPointerDown={onInstDragStart}>
            <div style={{ display: "flex", alignItems: "center", gap: 10, padding: "2px 2px 12px", flex: "none" }}>
              <span style={{ fontSize: 18, fontWeight: 700, minWidth: 0, overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}>{editingId === "new" ? t("添加实例") : ((instEditAccount?.name as string) || t("实例设置"))}</span>
              <button className="icon-btn" style={{ marginLeft: "auto" }} aria-label={t("关闭")} title={t("关闭")} onClick={closeInstModal}>×</button>
            </div>
            <div style={{ overflowY: "auto", minHeight: 0 }}>
              <InstanceForm key={editingId === "new" ? "new" : `edit-${cardSettingsId}`} account={editingId === "new" ? null : instEditAccount ?? null} settings={settings} count={accounts.length} groups={groups}
                onDone={() => { setEditingId(null); setCardSettingsId(null); load(); setMsg(t("账户已添加")); }}
                onCancel={closeInstModal}
                onAutoSaved={() => { load(); setMsg(t("已保存成功")); }}
                flushRef={instFlushRef} />
              {instEditAccount && (
                <div className="row" style={{ marginTop: 12 }}>
                  <button className="btn ghost" title={t("复制配置摘要")} onClick={async () => {
                    const a = instEditAccount;
                    const text = `${a.name}\n${t("实例 ID")}：${a.instance_id}\n${t("区域")}：${regionWithZone(a)}\nIP：${a.public_ip || "—"}`;
                    try { await navigator.clipboard.writeText(text); setMsg(t("配置摘要已复制")); }
                    catch { setMsg(text); }
                  }}>⧉ {t("复制配置摘要")}</button>
                </div>
              )}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

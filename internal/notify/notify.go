// Package notify mirrors Python app/notify.py: Telegram (via the
// notify-only proxy, 429 retry once) + SMTP mail (per-port handshake:
// 465 implicit TLS, 587 STARTTLS, 25 plain; via a CONNECT tunnel when
// a proxy is configured — H1 fix M-后端-11: the handshake is chosen by
// port in every case instead of always using SMTP_SSL), plus the daily
// report renderer and the Telegram connectivity self-check.
package notify

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
)

// Daily report limits (Telegram single-message cap is 4096 chars;
// keep a margin: at most 4000 chars and 5 accounts per message).
const (
	DailyMaxAccountsPerMessage = 5
	DailyMaxChars              = 4000
	DailySeparator             = "──────"
)

// DailyTitle mirrors Python daily_title: the report title follows the
// site name, defaulting to [AliCloud每日报告].
func DailyTitle(siteName string) string {
	name := strings.TrimSpace(siteName)
	if name == "" {
		name = "AliCloud"
	}
	return "[" + name + "每日报告]"
}

// FormatMoney mirrors Python format_money: USD→$, CNY→¥, 2 decimals;
// nil/invalid shows — (never fabricate a number).
func FormatMoney(amount *float64, currency string) string {
	if amount == nil {
		return "—"
	}
	v := *amount
	switch strings.TrimSpace(currency) {
	case "CNY":
		return fmt.Sprintf("¥%.2f", v)
	case "USD", "":
		return fmt.Sprintf("$%.2f", v)
	default:
		return fmt.Sprintf("%.2f %s", v, currency)
	}
}

// MaskIP mirrors Python _mask_ip: only the A.B octets are shown in the
// daily report; no IP shows —; non-IPv4 is returned as-is.
func MaskIP(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return "—"
	}
	parts := strings.Split(ip, ".")
	if len(parts) == 4 {
		return parts[0] + "." + parts[1] + ".*.*"
	}
	return ip
}

// ReportAccount is one account as rendered in the daily report.
// StatusDot/StatusLabel come from the panel's public account view when
// available; otherwise the renderer falls back to InstanceStatus.
type ReportAccount struct {
	Name                   string
	InstanceStatus         string
	StatusDot              string
	StatusLabel            string
	PublicIP               string
	TrafficUsedGB          *float64
	QuotaGB                *float64
	UsageRate              *float64
	BillingMonthCost       *float64
	BillingCurrency        string
	BillingBalance         *float64
	BillingBalanceCurrency string
	Evicted                bool
}

var dotEmoji = map[string]string{
	"green": "🟢", "yellow": "🟡", "gray": "⚪", "red": "🔴",
	"green_pulse": "🟢", "red_pulse": "🔴",
}

func (a ReportAccount) usageRate() *float64 {
	if a.UsageRate != nil {
		return a.UsageRate
	}
	if a.TrafficUsedGB != nil && a.QuotaGB != nil && *a.QuotaGB != 0 {
		r := *a.TrafficUsedGB / *a.QuotaGB * 100
		return &r
	}
	return nil
}

func (a ReportAccount) warnings() []string {
	var reasons []string
	status := strings.TrimSpace(a.InstanceStatus)
	if a.Evicted {
		if r := a.usageRate(); r != nil {
			reasons = append(reasons, fmt.Sprintf("超阈值已跳出（使用率 %.2f%% ≥ 阈值）", *r))
		} else {
			reasons = append(reasons, "超阈值已跳出")
		}
	}
	switch {
	case status == "Stopped":
		reasons = append(reasons, "已停机")
	case status != "" && status != "Running" && status != "Starting" && status != "Pending":
		reasons = append(reasons, "离线")
	case status == "":
		reasons = append(reasons, "状态未知")
	}
	if a.TrafficUsedGB == nil {
		reasons = append(reasons, "流量未知")
	}
	if a.BillingMonthCost != nil && *a.BillingMonthCost < 0 {
		reasons = append(reasons, "费用异常")
	}
	return reasons
}

func (a ReportAccount) statusText() (string, string) {
	if dot := strings.TrimSpace(a.StatusDot); dot != "" {
		if label := strings.TrimSpace(a.StatusLabel); label != "" {
			if e, ok := dotEmoji[dot]; ok {
				return e, label
			}
			return "⚪", label
		}
	}
	if a.Evicted {
		return "⚪", "已跳出"
	}
	switch strings.TrimSpace(a.InstanceStatus) {
	case "Running":
		return "🟢", "在线"
	case "Starting", "Pending":
		return "🟢", "启动中"
	case "Stopping":
		return "🔴", "停止中"
	case "Stopped":
		return "🔴", "已停机"
	default:
		return "🔴", "离线"
	}
}

// accountBlock renders one account: at most 7 lines, HTML + plain text.
func accountBlock(a ReportAccount) (htmlLines, textLines []string) {
	name := a.Name
	if name == "" {
		name = "未命名"
	}
	head := fmt.Sprintf("👤 名称：<b>%s</b>", html.EscapeString(name))
	headText := "👤 名称：" + name
	emoji, label := a.statusText()
	statusLine := fmt.Sprintf("💻 状态：<b>%s（%s）</b>", label, emoji)
	statusText := fmt.Sprintf("💻 状态：%s（%s）", label, emoji)
	ip := MaskIP(a.PublicIP)
	var trafficHTML, trafficText string
	if a.TrafficUsedGB == nil {
		trafficHTML, trafficText = "📊 流量：<b>—（未知）</b>", "📊 流量：—（未知）"
	} else {
		used := fmt.Sprintf("%.2f", *a.TrafficUsedGB)
		pct := ""
		if r := a.usageRate(); r != nil {
			pct = fmt.Sprintf(" (%.2f%%)", *r)
		}
		quota := ""
		if a.QuotaGB != nil {
			quota = fmt.Sprintf(" /%sG", strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", *a.QuotaGB), "0"), "."))
		}
		trafficHTML = fmt.Sprintf("📊 流量：<b>%s</b>%s%s", used, quota, pct)
		trafficText = fmt.Sprintf("📊 流量：%s%s%s", used, quota, pct)
	}
	cost := FormatMoney(a.BillingMonthCost, firstNonEmpty(a.BillingCurrency, "USD"))
	bal := FormatMoney(a.BillingBalance, firstNonEmpty(a.BillingBalanceCurrency, a.BillingCurrency, "USD"))
	reasons := a.warnings()
	comment := "✅"
	if len(reasons) > 0 {
		comment = "⚠️ " + strings.Join(reasons, "、")
	}
	htmlLines = []string{head, statusLine,
		fmt.Sprintf("🌐 IP：<b>%s</b>", html.EscapeString(ip)),
		trafficHTML,
		fmt.Sprintf("💰 账单：<b>%s</b>", cost),
		fmt.Sprintf("💰 余额：<b>%s</b>", bal),
		fmt.Sprintf("💬 评价：<b>%s</b>", comment)}
	textLines = []string{headText, statusText,
		"🌐 IP：" + ip, trafficText,
		"💰 账单：" + cost, "💰 余额：" + bal, "💬 评价：" + comment}
	return htmlLines, textLines
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ReportChunk is one rendered daily-report message.
type ReportChunk struct {
	HTML      string
	Text      string
	EmailHTML string
	Accounts  int
}

// FilterDailyReportAccounts mirrors Python filter_daily_report_accounts:
// the per-instance daily_report flag is gone; everything follows the
// global switch (or force, e.g. "send test report").
func FilterDailyReportAccounts(accounts []ReportAccount, settings map[string]string, force bool) []ReportAccount {
	if force {
		return append([]ReportAccount(nil), accounts...)
	}
	// Missing key defaults to enabled, matching Python's .get(..., "1").
	if v, ok := settings["daily_report_enabled"]; ok && v != "1" {
		return nil
	}
	return append([]ReportAccount(nil), accounts...)
}

// reportBlock is one account's rendered lines (HTML + plain text).
type reportBlock struct {
	html []string
	text []string
	// totals marks the 合计统计 block appended to the last chunk; it is
	// not an account and must not count toward ReportChunk.Accounts.
	totals bool
}

func chunkLen(blocks []reportBlock, dateStr, title string) int {
	header := fmt.Sprintf("<b>%s</b>\n日期：%s", title, dateStr)
	var bodies []string
	for _, b := range blocks {
		bodies = append(bodies, strings.Join(b.html, "\n"))
	}
	body := "\n\n" + strings.Join(bodies, "\n\n"+DailySeparator+"\n\n")
	return utf8.RuneCountInString(header + body)
}

// BuildDailyReport mirrors Python build_daily_report: at most 5 accounts
// and 4000 chars per message; multi-part messages are numbered
// （第 x/y 部分）.
func BuildDailyReport(accounts []ReportAccount, dateStr, siteName string) []ReportChunk {
	title := DailyTitle(siteName)
	var blocks []reportBlock
	for _, a := range accounts {
		h, t := accountBlock(a)
		blocks = append(blocks, reportBlock{html: h, text: t})
	}
	var chunks [][]reportBlock
	var cur []reportBlock
	for _, b := range blocks {
		if len(cur) >= DailyMaxAccountsPerMessage {
			chunks = append(chunks, cur)
			cur = nil
		}
		cur = append(cur, b)
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	var final [][]reportBlock
	for _, ch := range chunks {
		for len(ch) > 0 {
			take := ch
			for len(take) > 0 && chunkLen(take, dateStr, title) > DailyMaxChars {
				take = take[:len(take)-1]
			}
			if len(take) == 0 { // single account alone exceeds the cap
				take = ch[:1]
			}
			final = append(final, take)
			ch = ch[len(take):]
		}
	}
	// 合计统计：流量与金额（加粗已用流量/金额数字）
	var totUsed, totQuota float64
	costByCur := map[string]float64{}
	var curOrder []string
	for _, a := range accounts {
		if a.TrafficUsedGB != nil {
			totUsed += *a.TrafficUsedGB
		}
		if a.QuotaGB != nil {
			totQuota += *a.QuotaGB
		}
		if a.BillingMonthCost != nil {
			cur := a.BillingCurrency
			if cur == "" {
				cur = "USD"
			}
			if _, ok := costByCur[cur]; !ok {
				curOrder = append(curOrder, cur)
			}
			costByCur[cur] += *a.BillingMonthCost
		}
	}
	trimNum := func(v float64) string {
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
	}
	pct := 0.0
	if totQuota > 0 {
		pct = totUsed / totQuota * 100
	}
	var totHTML, totText []string
	totHTML = append(totHTML, fmt.Sprintf("合计流量：<b>%s</b>/%sG(%.2f%%)", trimNum(totUsed), trimNum(totQuota), pct))
	totText = append(totText, fmt.Sprintf("合计流量：%s/%sG(%.2f%%)", trimNum(totUsed), trimNum(totQuota), pct))
	for _, cur := range curOrder {
		totHTML = append(totHTML, fmt.Sprintf("合计金额：<b>%.2f</b>%s", costByCur[cur], cur))
		totText = append(totText, fmt.Sprintf("合计金额：%.2f%s", costByCur[cur], cur))
	}
	if len(final) > 0 {
		final[len(final)-1] = append(final[len(final)-1], reportBlock{html: totHTML, text: totText, totals: true})
	}
	total := len(final)
	out := make([]ReportChunk, 0, total)
	for i, ch := range final {
		part := ""
		if total > 1 {
			part = fmt.Sprintf("（第 %d/%d 部分）", i+1, total)
		}
		headerHTML := fmt.Sprintf("<b>%s</b>\n日期：%s%s", title, dateStr, part)
		headerText := fmt.Sprintf("%s\n日期：%s%s", title, dateStr, part)
		var htmlBodies, textBodies []string
		var emailParts strings.Builder
		for _, b := range ch {
			htmlBodies = append(htmlBodies, strings.Join(b.html, "\n"))
			textBodies = append(textBodies, strings.Join(b.text, "\n"))
			emailParts.WriteString(`<div style="font-size:14px;line-height:1.6;margin:12px 0">` +
				strings.Join(b.html, "<br>") + "</div><hr>")
		}
		bodyHTML := "\n\n" + strings.Join(htmlBodies, "\n\n"+DailySeparator+"\n\n")
		bodyText := "\n\n" + strings.Join(textBodies, "\n\n"+DailySeparator+"\n\n")
		emailHTML := fmt.Sprintf(`<div style="font-size:16px;font-weight:700">%s</div>`+
			`<div style="font-size:12px;color:#666">日期：%s%s</div>%s`,
			html.EscapeString(title), html.EscapeString(dateStr), html.EscapeString(part), emailParts.String())
		accountsInChunk := 0
		for _, b := range ch {
			if !b.totals {
				accountsInChunk++
			}
		}
		out = append(out, ReportChunk{
			HTML: headerHTML + bodyHTML, Text: headerText + bodyText,
			EmailHTML: emailHTML, Accounts: accountsInChunk,
		})
	}
	return out
}

// ---- Notifier ----

// Notifier mirrors Python Notifier. Settings is the settings table
// (string values). LastErrors holds the latest per-channel failure
// reason, for the settings page to display; a channel is absent after
// a success.
type Notifier struct {
	Settings map[string]string
	// LastErrors is reset on every Send/SendDailyReport call.
	LastErrors map[string]string
	// HTTPDo overrides the Telegram HTTP call (tests). It receives a
	// fully built *http.Request.
	HTTPDo func(req *http.Request) (*http.Response, error)
	// Sleep overrides time.Sleep (tests for the 429 backoff).
	Sleep func(time.Duration)
	// DialSMTP overrides SMTP dialling (tests). The default dials per
	// port: 465 implicit TLS, 587 STARTTLS, 25 plain; via a CONNECT
	// tunnel when a proxy is configured.
	DialSMTP func(host string, port int, proxy string) (smtpClient, error)
}

func (n *Notifier) sleep(d time.Duration) {
	if n.Sleep != nil {
		n.Sleep(d)
		return
	}
	time.Sleep(d)
}

// Enabled mirrors Python Notifier.enabled: LOG_ONLY_EVENTS are never
// pushed; other kinds follow their EVENT_TOGGLE_KEYS setting.
func (n *Notifier) Enabled(event string) bool {
	if config.LogOnlyEvents[event] {
		return false
	}
	if key, ok := config.EventToggleKeys[event]; ok {
		return n.Settings[key] == "1"
	}
	return true
}

func (n *Notifier) proxies() map[string]string {
	proxy := strings.TrimSpace(n.Settings["notify_proxy"])
	if proxy == "" {
		return nil
	}
	return map[string]string{"http": proxy, "https": proxy}
}

func (n *Notifier) httpClient() *http.Client {
	proxy := strings.TrimSpace(n.Settings["notify_proxy"])
	tr := &http.Transport{}
	if proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Transport: tr, Timeout: 15 * time.Second}
}

func (n *Notifier) doHTTP(req *http.Request) (*http.Response, error) {
	if n.HTTPDo != nil {
		return n.HTTPDo(req)
	}
	return n.httpClient().Do(req)
}

// Send mirrors Python Notifier.send: sends on the enabled channels and
// returns the channels actually used. force=true (a user-triggered
// test) skips the event toggle; LOG_ONLY_EVENTS are still only sent
// when forced, matching Python.
func (n *Notifier) Send(kind, title, detail string, force bool) []string {
	return n.sendToChannel(kind, title, detail, "", force)
}

// SendToChannel sends only to the named channel ("telegram"/"email"),
// for the per-channel "send test" buttons in settings.
func (n *Notifier) SendToChannel(kind, title, detail, channel string, force bool) []string {
	return n.sendToChannel(kind, title, detail, channel, force)
}

func (n *Notifier) sendToChannel(kind, title, detail, channel string, force bool) []string {
	n.LastErrors = map[string]string{}
	if !force && !n.Enabled(kind) {
		return nil
	}
	text := strings.TrimSpace(title + "\n" + detail)
	// Telegram HTML：实例名称（行首“X 已…”）与原因加粗
	htmlText := html.EscapeString(text)
	var htmlLines []string
	for _, line := range strings.Split(htmlText, "\n") {
		i := strings.Index(line, " 已")
		if i < 0 {
			i = strings.Index(line, " 对比后")
		}
		if i > 0 {
			start := 0
			if j := strings.Index(line, "："); j >= 0 && j < i {
				start = j + len("：")
			}
			line = line[:start] + "<b>" + line[start:i] + "</b>" + line[i:]
		}
		if i := strings.Index(line, "已替换为 "); i >= 0 {
			rest := line[i+len("已替换为 "):]
			end := len(rest)
			if j := strings.IndexAny(rest, "（ "); j >= 0 {
				end = j
			}
			line = line[:i] + "已替换为 <b>" + rest[:end] + "</b>" + rest[end:]
		}
		if i := strings.Index(line, "动作："); i >= 0 {
			line = line[:i] + "动作：<b>" + line[i+len("动作："):] + "</b>"
		}
		if i := strings.Index(line, "原因："); i >= 0 {
			line = line[:i] + "原因：<b>" + line[i+len("原因："):] + "</b>"
		}
		htmlLines = append(htmlLines, line)
	}
	htmlText = strings.Join(htmlLines, "\n")
	var sent []string
	if (channel == "" || channel == "telegram") && n.Settings["telegram_enabled"] == "1" {
		if ok, errDetail := n.telegram(htmlText, "HTML"); ok {
			sent = append(sent, "telegram")
		} else if errDetail != "" {
			n.LastErrors["telegram"] = errDetail
		}
	}
	if (channel == "" || channel == "email") && n.Settings["email_enabled"] == "1" {
		if ok, errDetail := n.email(title, text, ""); ok {
			sent = append(sent, "email")
		} else if errDetail != "" {
			n.LastErrors["email"] = errDetail
		}
	}
	return sent
}

// SendDailyReport mirrors Python send_daily_report. force skips both
// the global daily_report_enabled and the notify_daily_report toggle;
// skipGlobalSwitch (the scheduler already filtered) skips only the
// global check. Returns the channels actually used.
func (n *Notifier) SendDailyReport(accounts []ReportAccount, dateStr string, force, skipGlobalSwitch bool, channel string) []string {
	if !force {
		if !skipGlobalSwitch && n.Settings["daily_report_enabled"] != "1" {
			return nil
		}
		if !n.Enabled("daily_report") {
			return nil
		}
	}
	if len(accounts) == 0 {
		return nil
	}
	n.LastErrors = map[string]string{}
	title := DailyTitle(n.Settings["site_name"])
	chunks := BuildDailyReport(accounts, dateStr, n.Settings["site_name"])
	sent := map[string]bool{}
	for _, ch := range chunks {
		if (channel == "" || channel == "telegram") && n.Settings["telegram_enabled"] == "1" {
			if ok, d := n.telegram(ch.HTML, "HTML"); ok {
				sent["telegram"] = true
			} else if d != "" {
				n.LastErrors["telegram"] = d
			}
		}
		if (channel == "" || channel == "email") && n.Settings["email_enabled"] == "1" {
			if ok, d := n.emailHTML(title, ch.Text, ch.EmailHTML); ok {
				sent["email"] = true
			} else if d != "" {
				n.LastErrors["email"] = d
			}
		}
	}
	out := make([]string, 0, len(sent))
	for _, c := range []string{"telegram", "email"} {
		if sent[c] {
			out = append(out, c)
		}
	}
	return out
}

// tgPost posts once to the Telegram Bot API; on 429 it sleeps
// retry_after (capped at 60s) and retries once.
func (n *Notifier) tgPost(url string, payload map[string]interface{}) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	do := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return n.doHTTP(req)
	}
	resp, err := do()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		return resp, nil
	}
	retryAfter := 0
	if resp.Body != nil {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		var data struct {
			Parameters struct {
				RetryAfter int `json:"retry_after"`
			} `json:"parameters"`
		}
		if json.Unmarshal(b, &data) == nil {
			retryAfter = data.Parameters.RetryAfter
		}
	}
	if retryAfter > 0 {
		if retryAfter > 60 {
			retryAfter = 60
		}
		n.sleep(time.Duration(retryAfter) * time.Second)
		return do()
	}
	return resp, nil
}

func tgErrorDetail(status int, body []byte) string {
	var data struct {
		Description string `json:"description"`
	}
	if json.Unmarshal(body, &data) == nil && strings.TrimSpace(data.Description) != "" {
		return fmt.Sprintf("Telegram API %d：%s", status, strings.TrimSpace(data.Description))
	}
	t := strings.TrimSpace(string(body))
	if len(t) > 200 {
		t = t[:200]
	}
	if t != "" {
		return fmt.Sprintf("Telegram API %d：%s", status, t)
	}
	return fmt.Sprintf("Telegram API %d", status)
}

func proxyHint(excText, proxy string) string {
	low := strings.ToLower(excText)
	if strings.Contains(low, "proxy") || strings.Contains(low, "connection") ||
		strings.Contains(low, "connect") || strings.Contains(low, "timed out") {
		proxy = strings.TrimSpace(proxy)
		if proxy != "" {
			return fmt.Sprintf("连接失败（%s），请检查通知专用代理 %s 是否在运行", excText, proxy)
		}
		return fmt.Sprintf("连接失败（%s），未配置通知专用代理，请检查网络", excText)
	}
	return excText
}

func (n *Notifier) telegram(text, parseMode string) (bool, string) {
	token := strings.TrimSpace(n.Settings["telegram_token"])
	chatID := strings.TrimSpace(n.Settings["telegram_chat_id"])
	if token == "" || chatID == "" {
		return false, "Token 或 Chat ID 未配置"
	}
	payload := map[string]interface{}{"chat_id": chatID, "text": text}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	resp, err := n.tgPost("https://api.telegram.org/bot"+token+"/sendMessage", payload)
	if err != nil {
		log.Printf("notify: Telegram 发送失败: %v", err)
		return false, proxyHint(truncateErr(err, 200), n.Settings["notify_proxy"])
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return true, ""
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	detail := tgErrorDetail(resp.StatusCode, body)
	log.Printf("notify: Telegram 发送失败 HTTP %d: %s", resp.StatusCode, detail)
	return false, detail
}

func truncateErr(err error, n int) string {
	s := err.Error()
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// ---- SMTP ----

// smtpClient is the subset of *smtp.Client used to send one message.
type smtpClient interface {
	Hello(string) error
	Auth(smtp.Auth) error
	Mail(string) error
	Rcpt(string) error
	Data() (io.WriteCloser, error)
	Quit() error
	Close() error
	StartTLS(*tls.Config) error
	Extension(string) (bool, string)
}

// connectViaProxy opens a TCP tunnel to host:port through an HTTP proxy
// with the CONNECT method (mirrors Python _connect_via_proxy).
func connectViaProxy(proxyURL, host string, port int, timeout time.Duration) (net.Conn, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("代理地址无效：%s", proxyURL)
	}
	proxyHost := u.Hostname()
	proxyPort := u.Port()
	if proxyPort == "" {
		proxyPort = "80"
	}
	if proxyHost == "" {
		return nil, fmt.Errorf("代理地址无效：%s", proxyURL)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(proxyHost, proxyPort), timeout)
	if err != nil {
		return nil, err
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, err
	}
	parts := strings.SplitN(strings.TrimSpace(statusLine), " ", 3)
	if len(parts) < 2 || parts[1] != "200" {
		conn.Close()
		return nil, fmt.Errorf("代理 CONNECT %s 失败：HTTP %s", target, strings.TrimSpace(statusLine))
	}
	// Consume the remaining response headers.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, err
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	// br may have buffered bytes beyond the headers; wrap so they are
	// not lost.
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// dialSMTPDefault dials per port (H1 fix M-后端-11): 465 = implicit TLS,
// 587 = STARTTLS, 25 = plain. With a proxy the TCP connection goes
// through a CONNECT tunnel first; the handshake choice is unchanged.
func dialSMTPDefault(host string, port int, proxy string) (smtpClient, error) {
	const timeout = 15 * time.Second
	var conn net.Conn
	var err error
	if strings.TrimSpace(proxy) != "" {
		conn, err = connectViaProxy(proxy, host, port, timeout)
		if err != nil {
			return nil, err
		}
	} else {
		conn, err = net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
		if err != nil {
			return nil, err
		}
	}
	tlsConfig := &tls.Config{ServerName: host}
	switch port {
	case 465:
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(context.Background()); err != nil {
			conn.Close()
			return nil, err
		}
		return smtp.NewClient(tlsConn, host)
	case 587:
		c, err := smtp.NewClient(conn, host)
		if err != nil {
			conn.Close()
			return nil, err
		}
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsConfig); err != nil {
				c.Close()
				return nil, err
			}
		}
		return c, nil
	default: // 25 and anything else: plain text
		return smtp.NewClient(conn, host)
	}
}

func buildEmailMessage(subject, from, to, text, htmlBody string) []byte {
	var buf bytes.Buffer
	encSubject := mime.BEncoding.Encode("utf-8", subject)
	fmt.Fprintf(&buf, "Subject: %s\r\n", encSubject)
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", to)
	buf.WriteString("MIME-Version: 1.0\r\n")
	if htmlBody == "" {
		buf.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
		buf.WriteString(text)
		return buf.Bytes()
	}
	boundary := "cdt-boundary-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%s\r\n\r\n", boundary)
	fmt.Fprintf(&buf, "--%s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", boundary, text)
	fmt.Fprintf(&buf, "--%s\r\nContent-Type: text/html; charset=utf-8\r\n\r\n%s\r\n", boundary, htmlBody)
	fmt.Fprintf(&buf, "--%s--\r\n", boundary)
	return buf.Bytes()
}

func (n *Notifier) email(subject, text, htmlBody string) (bool, string) {
	host := strings.TrimSpace(n.Settings["email_smtp_host"])
	to := strings.TrimSpace(n.Settings["email_to"])
	if host == "" || to == "" {
		return false, "SMTP 服务器或收件邮箱未配置"
	}
	port := 465
	if v := strings.TrimSpace(n.Settings["email_smtp_port"]); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			port = p
		}
	}
	dial := n.DialSMTP
	if dial == nil {
		dial = dialSMTPDefault
	}
	proxy := strings.TrimSpace(n.Settings["notify_proxy"])
	client, err := dial(host, port, proxy)
	if err != nil {
		log.Printf("notify: 邮件发送失败: %v", err)
		return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
	}
	defer client.Close()
	msg := buildEmailMessage(subject, n.Settings["email_user"], to, text, htmlBody)
	if err := client.Hello("localhost"); err != nil {
		return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
	}
	user := n.Settings["email_user"]
	if user != "" {
		if err := client.Auth(smtp.PlainAuth("", user, n.Settings["email_password"], host)); err != nil {
			log.Printf("notify: 邮件发送失败: %v", err)
			return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
		}
	}
	if err := client.Mail(user); err != nil {
		return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
	}
	for _, rcpt := range strings.Split(to, ",") {
		rcpt = strings.TrimSpace(rcpt)
		if rcpt == "" {
			continue
		}
		if err := client.Rcpt(rcpt); err != nil {
			return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
		}
	}
	w, err := client.Data()
	if err != nil {
		return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
	}
	if _, err := w.Write(msg); err != nil {
		w.Close()
		return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
	}
	if err := w.Close(); err != nil {
		return false, fmt.Sprintf("邮件发送失败：%s", truncateErr(err, 200))
	}
	_ = client.Quit()
	return true, ""
}

func (n *Notifier) emailHTML(subject, text, htmlBody string) (bool, string) {
	doc := `<html><body style="font-family:system-ui,sans-serif;color:#111;max-width:560px;margin:0 auto">` +
		htmlBody +
		`<p style="font-size:12px;color:#666">由 alicloud_ECS_CDT 每日推送</p></body></html>`
	return n.email(subject, text, doc)
}

// ---- Telegram self-check ----

// CheckStep is one step of the Telegram connectivity self-check.
type CheckStep struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// CheckResult is the outcome of CheckTelegram.
type CheckResult struct {
	OK    bool        `json:"ok"`
	Steps []CheckStep `json:"steps"`
}

// tgCheckGet performs one GET for the self-check; replaceable in tests.
var tgCheckGet = func(rawURL, proxy string) (int, []byte, error) {
	tr := &http.Transport{}
	if strings.TrimSpace(proxy) != "" {
		if u, err := url.Parse(proxy); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	resp, err := client.Get(rawURL)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	return resp.StatusCode, body, err
}

// CheckTelegram mirrors Python check_telegram: config → proxy → getMe →
// getChat, one step at a time, stopping at the first failure.
func CheckTelegram(settings map[string]string) CheckResult {
	token := strings.TrimSpace(settings["telegram_token"])
	chatID := strings.TrimSpace(settings["telegram_chat_id"])
	proxy := strings.TrimSpace(settings["notify_proxy"])
	var steps []CheckStep
	add := func(name string, ok bool, detail string) {
		steps = append(steps, CheckStep{Name: name, OK: ok, Detail: detail})
	}
	if token == "" || chatID == "" {
		add("配置", false, "Token 或 Chat ID 未配置，请先在 Telegram 框体里填好")
		return CheckResult{OK: false, Steps: steps}
	}
	add("配置", true, "Token 与 Chat ID 已配置")
	if proxy != "" {
		status, _, err := tgCheckGet("https://api.telegram.org", proxy)
		if err != nil {
			add("代理", false, fmt.Sprintf("代理 %s 连不上：%s，请检查代理服务是否在运行", proxy, truncateErr(err, 150)))
			return CheckResult{OK: false, Steps: steps}
		}
		add("代理", true, fmt.Sprintf("代理 %s 可达（api.telegram.org 返回 %d）", proxy, status))
	}
	status, body, err := tgCheckGet("https://api.telegram.org/bot"+token+"/getMe", proxy)
	if err != nil {
		add("Token", false, proxyHint(truncateErr(err, 150), proxy))
		return CheckResult{OK: false, Steps: steps}
	}
	var me struct {
		OK     bool `json:"ok"`
		Result struct {
			Username  string `json:"username"`
			FirstName string `json:"first_name"`
		} `json:"result"`
	}
	if status == http.StatusOK && json.Unmarshal(body, &me) == nil && me.OK {
		name := me.Result.Username
		if name == "" {
			name = me.Result.FirstName
		}
		if name == "" {
			name = "未知"
		}
		add("Token", true, fmt.Sprintf("Token 有效，机器人是 @%s", name))
	} else {
		add("Token", false, tgErrorDetail(status, body)+"，请检查 Token 是否填错")
		return CheckResult{OK: false, Steps: steps}
	}
	chatURL := "https://api.telegram.org/bot" + token + "/getChat?chat_id=" + url.QueryEscape(chatID)
	status, body, err = tgCheckGet(chatURL, proxy)
	if err != nil {
		add("Chat ID", false, proxyHint(truncateErr(err, 150), proxy))
		return CheckResult{OK: false, Steps: steps}
	}
	var chat struct {
		OK     bool `json:"ok"`
		Result struct {
			Title     string `json:"title"`
			Username  string `json:"username"`
			FirstName string `json:"first_name"`
		} `json:"result"`
	}
	if status == http.StatusOK && json.Unmarshal(body, &chat) == nil && chat.OK {
		title := chat.Result.Title
		if title == "" {
			title = chat.Result.Username
		}
		if title == "" {
			title = chat.Result.FirstName
		}
		if title == "" {
			title = chatID
		}
		add("Chat ID", true, fmt.Sprintf("Chat ID 有效，对应“%s”", title))
	} else {
		add("Chat ID", false, tgErrorDetail(status, body)+"，请先给机器人发 /start 再试，或检查 Chat ID")
		return CheckResult{OK: false, Steps: steps}
	}
	return CheckResult{OK: true, Steps: steps}
}

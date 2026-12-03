// Package bot mirrors Python app/bot.py: a Telegram Bot API long-poll
// controller for the panel's instances and groups.
//
// - Polling: getUpdates long poll (timeout=30, limit=100); the offset
// is persisted in the db flag bot_update_offset.
// - Auth: only the bound telegram_chat_id is served; everyone else is
// ignored without a reply.
// - Switch: bot_enabled=1 polls; when off the loop re-checks every
// 10 seconds, so toggling the setting takes effect without restart.
// - Commands: /start /menu /list /groups /timers /update /help.
// - All instance operations reuse the panel's API logic through the
// AccountOps interface injected by the caller (this avoids a
// bot → api import cycle; the api package does not exist in Go yet).
package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

const (
	// PollTimeout mirrors Python POLL_TIMEOUT (getUpdates long poll).
	PollTimeout = 30
	// IdleWaitSeconds mirrors Python IDLE_WAIT_SECONDS: re-check the
	// bot_enabled switch this often while disabled.
	IdleWaitSeconds = 10
	// ErrorBackoffSeconds mirrors Python ERROR_BACKOFF_SECONDS.
	ErrorBackoffSeconds = 10
	// OffsetFlag is the db flag holding the getUpdates offset.
	OffsetFlag = "bot_update_offset"
)

var hhmmRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

// isSWASInstanceID mirrors Python aliyun.is_swas_instance_id: a
// lightweight-server instance id is a UUID (32 hex chars, hyphens
// optional). SWAS instances have no EIP, so "更换 EIP" is hidden.
var swasIDRe = regexp.MustCompile(`^[0-9a-f]{8}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{12}$`)

func isSWASInstanceID(id string) bool {
	return id != "" && swasIDRe.MatchString(id)
}

// Commands mirrors Python COMMANDS (shared by /help and setMyCommands).
var Commands = [][2]string{
	{"start", "检查机器人"},
	{"menu", "交互菜单"},
	{"list", "实例列表"},
	{"groups", "分组列表"},
	{"timers", "定时任务"},
	{"update", "面板更新"},
	{"help", "帮助"},
}

// EIPResult mirrors the dict returned by Python api.replace_eip.
type EIPResult struct {
	OldIP      string
	NewIP      string
	DNSDomains []string
	Warning    string
}

// AccountOps is the panel API surface the bot reuses. The caller
// injects the real implementation (api.start_account / stop_account /
// replace_eip / db.update_account in Python terms).
type AccountOps interface {
	// Start powers an instance on.
	Start(accountID int64) error
	// Stop powers an instance off; stopCharging=true is 节省停机.
	Stop(accountID int64, stopCharging bool) error
	// ReplaceEIP swaps the instance EIP (ECS only).
	ReplaceEIP(accountID int64) (EIPResult, error)
	// UpdateAccount writes whitelisted account columns (daily
	// schedule fields for the timer submenu).
	UpdateAccount(accountID int64, fields map[string]interface{}) error
}

// UpdateInfo mirrors the fields of Python update.status() the bot uses.
type UpdateInfo struct {
	CurrentVersion  string
	LatestVersion   string
	UpdateAvailable bool
}

// Bot is a polling Telegram bot bound to one chat.
type Bot struct {
	Ops AccountOps
	// SettingsProvider loads settings; nil means db.GetSettings.
	SettingsProvider func() (map[string]string, error)
	// HTTPDo overrides the Bot API HTTP call (tests).
	HTTPDo func(req *http.Request) (*http.Response, error)
	// SendFunc overrides sending a message (tests / embedding); when
	// set, the Bot API is not called for sends.
	SendFunc func(settings map[string]string, text string, markup *InlineKeyboardMarkup) error
	// EditFunc overrides editing a message (tests).
	EditFunc func(settings map[string]string, chatID int64, messageID int64, text string, markup *InlineKeyboardMarkup) bool
	// CheckUpdate reports panel update status; nil means "already latest".
	CheckUpdate func() UpdateInfo
	// StartUpdate triggers an online update; nil means unavailable.
	// Returns (started, message, manualInstructions).
	StartUpdate func() (bool, string, string)

	mu                 sync.Mutex
	stopCh             chan struct{}
	doneCh             chan struct{}
	commandsRegistered bool
	running            bool
	// pollFailStreak counts consecutive getUpdates failures (transport
	// or API); guarded by mu. The failure is logged only on the first
	// one and every 30th, plus once on recovery, so a Telegram outage
	// does not log one line per poll round.
	pollFailStreak int
}

// InlineKeyboardMarkup is Telegram's inline keyboard payload.
type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineButton `json:"inline_keyboard"`
}

// InlineButton is one inline keyboard button.
type InlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

// Chat is a Telegram chat.
type Chat struct {
	ID int64 `json:"id"`
}

// Message is a Telegram message (subset).
type Message struct {
	MessageID   int64                 `json:"message_id"`
	Chat        Chat                  `json:"chat"`
	Text        string                `json:"text"`
	ReplyMarkup *InlineKeyboardMarkup `json:"reply_markup"`
}

// CallbackQuery is a Telegram callback query (subset).
type CallbackQuery struct {
	ID      string   `json:"id"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

// Update is a Telegram update (subset).
type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

// ---- text helpers (ported from Python) ----

var boldMap = func() map[rune]rune {
	m := map[rune]rune{}
	for c := 'A'; c <= 'Z'; c++ {
		m[c] = rune(0x1D400 + c - 'A')
	}
	for c := 'a'; c <= 'z'; c++ {
		m[c] = rune(0x1D41A + c - 'a')
	}
	for c := '0'; c <= '9'; c++ {
		m[c] = rune(0x1D7CE + c - '0')
	}
	return m
}()

// bold renders Latin letters/digits in Unicode bold; CJK is unchanged
// (Telegram buttons do not support HTML/Markdown).
func bold(text string) string {
	var b strings.Builder
	for _, ch := range text {
		if r, ok := boldMap[ch]; ok {
			b.WriteRune(r)
		} else {
			b.WriteRune(ch)
		}
	}
	return b.String()
}

// MaskIP shows only the A.B octets of a public IP (privacy).
func MaskIP(ip string) string {
	if ip == "" {
		return "-"
	}
	parts := strings.Split(strings.TrimSpace(ip), ".")
	if len(parts) == 4 {
		allDigits := true
		for _, p := range parts {
			if _, err := strconv.Atoi(p); err != nil {
				allDigits = false
			}
		}
		if allDigits {
			return parts[0] + "." + parts[1] + ".*.*"
		}
	}
	return ip
}

func siteName(settings map[string]string) string {
	if v := strings.TrimSpace(settings["site_name"]); v != "" {
		return v
	}
	return "CDT 面板"
}

func siteTitle(settings map[string]string) string {
	return "☁️ " + bold(siteName(settings))
}

func tokenOf(settings map[string]string) string {
	return strings.TrimSpace(settings["telegram_token"])
}

func chatIDOf(settings map[string]string) string {
	return strings.TrimSpace(settings["telegram_chat_id"])
}

func enabled(settings map[string]string) bool {
	return settings["bot_enabled"] == "1" && tokenOf(settings) != "" && chatIDOf(settings) != ""
}

// Authorized reports whether chatID is the bound chat.
func Authorized(settings map[string]string, chatID int64) bool {
	bound := chatIDOf(settings)
	return bound != "" && strconv.FormatInt(chatID, 10) == bound
}

// ---- Bot API ----

// httpClient builds a Bot API client whose total timeout is the
// caller's timeout. getUpdates long-polls for PollTimeout seconds, so
// the timeout must be longer than that: a fixed 15s client timeout
// used to abort every idle long poll at 15s ("Client.Timeout exceeded
// while awaiting headers"), so polling never completed a 30s wait and
// logged a timeout every round. sendMessage/editMessageText still pass
// 15s, unchanged.
func (b *Bot) httpClient(settings map[string]string, timeout time.Duration) *http.Client {
	proxy := strings.TrimSpace(settings["notify_proxy"])
	tr := &http.Transport{}
	if proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

func (b *Bot) doHTTP(req *http.Request) (*http.Response, error) {
	if b.HTTPDo != nil {
		return b.HTTPDo(req)
	}
	return http.DefaultClient.Do(req)
}

// api calls one Bot API method; returns the decoded result, or nil on
// any failure (callers treat nil as failure).
func (b *Bot) api(method string, payload map[string]interface{}, settings map[string]string, timeout time.Duration) interface{} {
	token := tokenOf(settings)
	if token == "" {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.telegram.org/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	client := b.httpClient(settings, timeout)
	var resp *http.Response
	if b.HTTPDo != nil {
		resp, err = b.doHTTP(req)
	} else {
		resp, err = client.Do(req)
	}
	if err != nil {
		b.notePollFailure(method, fmt.Sprintf("bot: API %s 请求失败: %v", method, err))
		return nil
	}
	defer resp.Body.Close()
	var data struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil
	}
	if !data.OK {
		b.notePollFailure(method, fmt.Sprintf("bot: API %s 返回失败: %s", method, string(data.Result)))
		return nil
	}
	if method == "getUpdates" {
		b.notePollSuccess()
	}
	var result interface{}
	if len(data.Result) > 0 {
		_ = json.Unmarshal(data.Result, &result)
	}
	return result
}

// notePollFailure records one failed getUpdates round. It logs only the
// first consecutive failure and every 30th, so a Telegram outage logs a
// couple of lines instead of one per poll round; failures of other
// methods are logged every time, as before.
func (b *Bot) notePollFailure(method, msg string) {
	if method != "getUpdates" {
		log.Print(msg)
		return
	}
	b.mu.Lock()
	b.pollFailStreak++
	streak := b.pollFailStreak
	b.mu.Unlock()
	if streak == 1 || streak%30 == 0 {
		log.Printf("%s（连续失败 %d 次）", msg, streak)
	}
}

// notePollSuccess resets the getUpdates failure streak, logging once if
// the poller is recovering from an outage.
func (b *Bot) notePollSuccess() {
	b.mu.Lock()
	streak := b.pollFailStreak
	b.pollFailStreak = 0
	b.mu.Unlock()
	if streak > 0 {
		log.Printf("bot: Telegram 轮询恢复（之前连续失败 %d 次）", streak)
	}
}

func (b *Bot) send(settings map[string]string, text string, markup *InlineKeyboardMarkup) {
	if b.SendFunc != nil {
		_ = b.SendFunc(settings, text, markup)
		return
	}
	payload := map[string]interface{}{"chat_id": chatIDOf(settings), "text": text}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	b.api("sendMessage", payload, settings, 15*time.Second)
}

func (b *Bot) edit(settings map[string]string, chatID, messageID int64, text string, markup *InlineKeyboardMarkup) bool {
	if b.EditFunc != nil {
		return b.EditFunc(settings, chatID, messageID, text, markup)
	}
	payload := map[string]interface{}{"chat_id": chatID, "message_id": messageID, "text": text}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	return b.api("editMessageText", payload, settings, 15*time.Second) != nil
}

func (b *Bot) answerCallback(settings map[string]string, callbackID, text string) {
	payload := map[string]interface{}{"callback_query_id": callbackID}
	if text != "" {
		payload["text"] = text
	}
	b.api("answerCallbackQuery", payload, settings, 15*time.Second)
}

func (b *Bot) registerCommands(settings map[string]string) {
	cmds := make([]map[string]string, 0, len(Commands))
	for _, c := range Commands {
		cmds = append(cmds, map[string]string{"command": c[0], "description": c[1]})
	}
	b.api("setMyCommands", map[string]interface{}{"commands": cmds}, settings, 15*time.Second)
}

// ---- data (public account rows) ----

// PublicAccount is the bot's view of an account: the db row plus the
// status dot/label derived the same way api._public_account does.
type PublicAccount struct {
	db.Account
	GroupIDs    []int64
	UsageRate   *float64
	Evicted     bool
	Serving     bool
	StatusDot   string
	StatusLabel string
	QueueRank   *int
}

func usageRate(a db.Account, settings map[string]string) *float64 {
	if a.TrafficUsedGB == nil {
		return nil
	}
	quota := 200.0
	if a.QuotaGB != nil {
		quota = *a.QuotaGB
	} else if v, err := strconv.ParseFloat(settings["quota_gb"], 64); err == nil {
		quota = v
	}
	if quota == 0 {
		return nil
	}
	r := *a.TrafficUsedGB / quota * 100
	return &r
}

func (b *Bot) publicAccounts(settings map[string]string) []PublicAccount {
	accounts, err := db.ListAccounts()
	if err != nil {
		return nil
	}
	domains, _ := db.ListDomains()
	serving := map[int64]bool{}
	for _, d := range domains {
		if d.CurrentAccountID != nil {
			serving[*d.CurrentAccountID] = true
		}
	}
	evicted, _ := db.ListEvictedAccountIDs()
	// Queue ranks: per group, Running + ddns-enabled + known traffic +
	// not evicted + not serving, ordered by usage rate ascending.
	ranks := map[int64]int{}
	byGroup := map[int64][]PublicAccount{}
	for _, a := range accounts {
		gids, _ := db.GetAccountGroupIDs(a.ID)
		if len(gids) == 0 && a.GroupID != nil {
			gids = []int64{*a.GroupID}
		}
		rate := usageRate(a, settings)
		pa := PublicAccount{Account: a, GroupIDs: gids, UsageRate: rate,
			Evicted: evicted[a.ID], Serving: serving[a.ID]}
		if a.InstanceStatus == "Running" && a.DdnsEnabled != 0 && rate != nil &&
			!pa.Evicted && !pa.Serving {
			gid := int64(1)
			if len(gids) > 0 {
				gid = gids[0]
			} else if a.GroupID != nil {
				gid = *a.GroupID
			}
			byGroup[gid] = append(byGroup[gid], pa)
		}
	}
	for _, rows := range byGroup {
		sort.Slice(rows, func(i, j int) bool {
			ri, rj := rows[i].UsageRate, rows[j].UsageRate
			if ri == nil || rj == nil {
				return rows[i].ID < rows[j].ID
			}
			if *ri != *rj {
				return *ri < *rj
			}
			if rows[i].Priority != rows[j].Priority {
				return rows[i].Priority < rows[j].Priority
			}
			return rows[i].ID < rows[j].ID
		})
		for i, r := range rows {
			ranks[r.ID] = i + 1
		}
	}
	out := make([]PublicAccount, 0, len(accounts))
	for _, a := range accounts {
		gids, _ := db.GetAccountGroupIDs(a.ID)
		if len(gids) == 0 && a.GroupID != nil {
			gids = []int64{*a.GroupID}
		}
		rate := usageRate(a, settings)
		pa := PublicAccount{Account: a, GroupIDs: gids, UsageRate: rate,
			Evicted: evicted[a.ID], Serving: serving[a.ID]}
		if r, ok := ranks[a.ID]; ok {
			r := r
			pa.QueueRank = &r
		}
		pa.StatusDot, pa.StatusLabel = statusDotLabel(pa)
		out = append(out, pa)
	}
	return out
}

var statusDots = map[string]string{
	"green": "🟢", "green_pulse": "🟢", "yellow": "🟡",
	"red": "🔴", "red_pulse": "🔴",
}

// StatusDotEmoji maps a status_dot value to its emoji (gray→⚪ default).
func StatusDotEmoji(dot string) string {
	if e, ok := statusDots[dot]; ok {
		return e
	}
	return "⚪"
}

func statusDotLabel(pa PublicAccount) (string, string) {
	status := strings.TrimSpace(pa.InstanceStatus)
	switch {
	case status == "Starting" || status == "Pending":
		return "green_pulse", "启动中"
	case status == "Stopping":
		return "red_pulse", "停止中"
	case status == "Stopped":
		return "red", "已停机"
	case status != "Running":
		return "red", "离线"
	case pa.Evicted:
		return "gray", "已跳出"
	case len(pa.GroupIDs) == 0:
		return "gray", "离队"
	case pa.DdnsEnabled == 0 && !pa.Serving:
		return "gray", "未参与"
	case pa.UsageRate == nil:
		return "gray", "未知"
	case pa.Serving:
		return "green", "在线"
	default:
		return "yellow", "排队中"
	}
}

func (b *Bot) resolveAccount(settings map[string]string, arg string) *PublicAccount {
	rows := b.publicAccounts(settings)
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return nil
	}
	if n, err := strconv.Atoi(arg); err == nil {
		if n >= 1 && n <= len(rows) {
			return &rows[n-1]
		}
		return nil
	}
	var exact []PublicAccount
	for _, r := range rows {
		if r.Name == arg {
			exact = append(exact, r)
		}
	}
	if len(exact) == 1 {
		return &exact[0]
	}
	var fuzzy []PublicAccount
	for _, r := range rows {
		if strings.Contains(r.Name, arg) {
			fuzzy = append(fuzzy, r)
		}
	}
	if len(fuzzy) == 1 {
		return &fuzzy[0]
	}
	return nil
}

func (b *Bot) resolveGroup(arg string) *db.Group {
	groups, err := db.ListGroups()
	if err != nil {
		return nil
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return nil
	}
	if n, err := strconv.Atoi(arg); err == nil {
		if n >= 1 && n <= len(groups) {
			return &groups[n-1]
		}
		return nil
	}
	var exact []*db.Group
	for i := range groups {
		if groups[i].Name == arg {
			exact = append(exact, &groups[i])
		}
	}
	if len(exact) == 1 {
		return exact[0]
	}
	var fuzzy []*db.Group
	for i := range groups {
		if strings.Contains(groups[i].Name, arg) {
			fuzzy = append(fuzzy, &groups[i])
		}
	}
	if len(fuzzy) == 1 {
		return fuzzy[0]
	}
	return nil
}

func (b *Bot) mustSettings() map[string]string {
	if b.SettingsProvider != nil {
		if s, err := b.SettingsProvider(); err == nil {
			return s
		}
	}
	s, _ := db.GetSettings()
	if s == nil {
		return map[string]string{}
	}
	return s
}

// ---- keyboards ----

func pairRows(buttons [][2]string) [][]InlineButton {
	var rows [][]InlineButton
	for i := 0; i < len(buttons); i += 2 {
		var row []InlineButton
		for _, btn := range buttons[i:min(i+2, len(buttons))] {
			row = append(row, InlineButton{Text: btn[0], CallbackData: btn[1]})
		}
		rows = append(rows, row)
	}
	return rows
}

func backRow(backCB string) []InlineButton {
	row := []InlineButton{}
	if backCB != "" {
		row = append(row, InlineButton{Text: "↩️", CallbackData: backCB})
	}
	row = append(row, InlineButton{Text: "⬅️", CallbackData: "menu:menu"})
	return row
}

func kb(rows [][]InlineButton) *InlineKeyboardMarkup {
	return &InlineKeyboardMarkup{InlineKeyboard: rows}
}

func kbSig(m *InlineKeyboardMarkup) string {
	if m == nil {
		return ""
	}
	b, _ := json.Marshal(m.InlineKeyboard)
	return string(b)
}

func menuKeyboard() *InlineKeyboardMarkup {
	return kb(pairRows([][2]string{
		{"实例列表", "menu:list"},
		{"分组列表", "menu:groups"},
		{"面板更新", "menu:update"},
		{"帮助", "menu:help"},
	}))
}

// ---- commands ----

// Dispatch handles one command (without the leading "/") and returns
// the reply text and optional inline keyboard.
func (b *Bot) Dispatch(settings map[string]string, cmd string, args []string) (string, *InlineKeyboardMarkup) {
	switch cmd {
	case "start":
		return b.cmdStart(settings), nil
	case "menu":
		return siteTitle(settings), menuKeyboard()
	case "list":
		return b.cmdList(settings, args)
	case "groups":
		return b.cmdGroups(settings, args)
	case "timers":
		return b.cmdTimers(settings), kb([][]InlineButton{{InlineButton{Text: "⬅️", CallbackData: "menu:menu"}}})
	case "update":
		return b.cmdUpdate(), kb([][]InlineButton{{InlineButton{Text: "⬅️", CallbackData: "menu:menu"}}})
	case "help":
		return b.cmdHelp(), kb([][]InlineButton{{InlineButton{Text: "⬅️", CallbackData: "menu:menu"}}})
	default:
		return fmt.Sprintf("未知命令：/%s\n输入 /help 查看命令", cmd), nil
	}
}

func (b *Bot) cmdStart(settings map[string]string) string {
	version := "dev"
	if b.CheckUpdate != nil {
		version = b.CheckUpdate().CurrentVersion
	}
	return fmt.Sprintf("%s\n机器人在线\n面板版本：%s\n输入 /help 查看命令",
		siteTitle(settings), version)
}

func (b *Bot) cmdList(settings map[string]string, args []string) (string, *InlineKeyboardMarkup) {
	if len(args) > 0 {
		a := b.resolveAccount(settings, args[0])
		if a == nil {
			return fmt.Sprintf("找不到实例：%s", args[0]), nil
		}
		return b.instanceDetail(*a, settings)
	}
	rows := b.publicAccounts(settings)
	if len(rows) == 0 {
		return "暂无实例", nil
	}
	var btns [][2]string
	for _, r := range rows {
		btns = append(btns, [2]string{
			fmt.Sprintf("%s %s", StatusDotEmoji(r.StatusDot), bold(r.Name)),
			fmt.Sprintf("detail:%d", r.ID)})
	}
	kbRows := pairRows(btns)
	kbRows = append(kbRows, backRow(""))
	return siteTitle(settings), kb(kbRows)
}

func (b *Bot) instanceDetail(a PublicAccount, settings map[string]string) (string, *InlineKeyboardMarkup) {
	rows := b.publicAccounts(settings)
	for _, r := range rows {
		if r.ID == a.ID {
			a = r
			break
		}
	}
	info := fmt.Sprintf("%s %s", StatusDotEmoji(a.StatusDot), bold(a.Name))
	actions := [][2]string{{powerLabel(a), fmt.Sprintf("power:%d", a.ID)}}
	if strings.TrimSpace(a.InstanceStatus) == "Running" {
		actions = append(actions, [2]string{"节省停机", fmt.Sprintf("powersave:%d", a.ID)})
	}
	if !isSWASInstanceID(a.InstanceID) {
		actions = append(actions, [2]string{"更换 EIP", fmt.Sprintf("eip:%d", a.ID)})
	}
	actions = append(actions, [2]string{"定时任务", fmt.Sprintf("timers:%d", a.ID)})
	kbRows := [][]InlineButton{{{Text: info, CallbackData: "noop"}}}
	kbRows = append(kbRows, pairRows(actions)...)
	kbRows = append(kbRows, backRow("menu:list"))
	return siteTitle(settings), kb(kbRows)
}

func powerLabel(a PublicAccount) string {
	if strings.TrimSpace(a.InstanceStatus) == "Stopped" {
		return "开机"
	}
	return "关闭"
}

func (b *Bot) doPower(aid int64) string {
	a, err := db.GetAccount(aid)
	if err != nil || a == nil {
		return "账户不存在"
	}
	stopped := strings.TrimSpace(a.InstanceStatus) == "Stopped"
	var opErr error
	if b.Ops != nil {
		if stopped {
			opErr = b.Ops.Start(aid)
		} else {
			opErr = b.Ops.Stop(aid, false)
		}
	} else {
		opErr = fmt.Errorf("未注入 AccountOps")
	}
	if opErr != nil {
		verb := "停机"
		if stopped {
			verb = "开机"
		}
		return fmt.Sprintf("%s %s失败：%v", bold(a.Name), verb, opErr)
	}
	verb := "停机"
	if stopped {
		verb = "开机"
	}
	return fmt.Sprintf("%s 已发送%s指令", bold(a.Name), verb)
}

func (b *Bot) doPowerSave(aid int64) string {
	a, err := db.GetAccount(aid)
	if err != nil || a == nil {
		return "账户不存在"
	}
	if strings.TrimSpace(a.InstanceStatus) != "Running" {
		return fmt.Sprintf("%s 未运行，无需节省停机", bold(a.Name))
	}
	var opErr error
	if b.Ops != nil {
		opErr = b.Ops.Stop(aid, true)
	} else {
		opErr = fmt.Errorf("未注入 AccountOps")
	}
	if opErr != nil {
		return fmt.Sprintf("%s 节省停机失败：%v", bold(a.Name), opErr)
	}
	return fmt.Sprintf("%s 已发送节省停机指令", bold(a.Name))
}

func (b *Bot) doReplaceEIP(aid int64) string {
	a, err := db.GetAccount(aid)
	if err != nil || a == nil {
		return "账户不存在"
	}
	if b.Ops == nil {
		return fmt.Sprintf("%s 更换 EIP 失败：未注入 AccountOps", bold(a.Name))
	}
	out, err := b.Ops.ReplaceEIP(aid)
	if err != nil {
		return fmt.Sprintf("%s 更换 EIP 失败：%v", bold(a.Name), err)
	}
	msg := fmt.Sprintf("%s EIP 已更换：%s → %s", bold(a.Name), MaskIP(out.OldIP), MaskIP(out.NewIP))
	if len(out.DNSDomains) > 0 {
		msg += "；DNS 已切：" + strings.Join(out.DNSDomains, ", ")
	}
	if out.Warning != "" {
		msg += "；" + out.Warning
	}
	return msg
}

func pendingTimerKey(chatID int64) string {
	return fmt.Sprintf("bot_pending_timer:%d", chatID)
}

func (b *Bot) timersDetail(a PublicAccount, settings map[string]string) (string, *InlineKeyboardMarkup) {
	rows := b.publicAccounts(settings)
	for _, r := range rows {
		if r.ID == a.ID {
			a = r
			break
		}
	}
	cur, _ := db.GetAccount(a.ID)
	enabledFlag := false
	on, off := "08:00", "20:00"
	if cur != nil {
		enabledFlag = cur.DailyScheduleEnabled != 0
		if cur.DailyOnTime != "" {
			on = cur.DailyOnTime
		}
		if cur.DailyOffTime != "" {
			off = cur.DailyOffTime
		}
	}
	enabledText := "未启用"
	if enabledFlag {
		enabledText = "已开启"
	}
	info := fmt.Sprintf("%s %s\n定时：%s　%s 开 / %s 关",
		StatusDotEmoji(a.StatusDot), bold(a.Name), enabledText, on, off)
	toggle := "定时开关：关闭"
	if !enabledFlag {
		toggle = "定时开关：开启"
	}
	actions := [][2]string{
		{toggle, fmt.Sprintf("timer_toggle:%d", a.ID)},
		{fmt.Sprintf("开机时间：%s", on), fmt.Sprintf("timer_set_on:%d", a.ID)},
		{fmt.Sprintf("关机时间：%s", off), fmt.Sprintf("timer_set_off:%d", a.ID)},
	}
	kbRows := [][]InlineButton{{{Text: info, CallbackData: "noop"}}}
	kbRows = append(kbRows, pairRows(actions)...)
	kbRows = append(kbRows, backRow(fmt.Sprintf("detail:%d", a.ID)))
	return siteTitle(settings), kb(kbRows)
}

func (b *Bot) doTimerToggle(aid int64) string {
	cur, err := db.GetAccount(aid)
	if err != nil || cur == nil {
		return "账户不存在"
	}
	enabledFlag := int64(0)
	if cur.DailyScheduleEnabled == 0 {
		enabledFlag = 1
	}
	if b.Ops != nil {
		if err := b.Ops.UpdateAccount(aid, map[string]interface{}{"daily_schedule_enabled": enabledFlag}); err != nil {
			return fmt.Sprintf("%s 定时开关切换失败：%v", bold(cur.Name), err)
		}
	} else if _, err := db.UpdateAccount(aid, map[string]interface{}{"daily_schedule_enabled": enabledFlag}); err != nil {
		return fmt.Sprintf("%s 定时开关切换失败：%v", bold(cur.Name), err)
	}
	state := "关闭"
	if enabledFlag == 1 {
		state = "开启"
	}
	return fmt.Sprintf("%s 定时任务已%s", bold(cur.Name), state)
}

func (b *Bot) cmdGroups(settings map[string]string, args []string) (string, *InlineKeyboardMarkup) {
	groups, err := db.ListGroups()
	if err != nil || len(groups) == 0 {
		return "暂无分组", nil
	}
	if len(args) > 0 {
		g := b.resolveGroup(args[0])
		if g == nil {
			return fmt.Sprintf("找不到分组：%s", args[0]), nil
		}
		return b.groupDetail(*g, settings)
	}
	var btns [][2]string
	for _, g := range groups {
		btns = append(btns, [2]string{bold(g.Name), fmt.Sprintf("group:%d", g.ID)})
	}
	kbRows := pairRows(btns)
	kbRows = append(kbRows, backRow(""))
	return siteTitle(settings), kb(kbRows)
}

func modeLabel(mode, fallback string) string {
	m := strings.TrimSpace(strings.ToLower(mode))
	if m == "" {
		m = strings.TrimSpace(strings.ToLower(fallback))
	}
	switch m {
	case "time":
		return "定时轮巡"
	default:
		return "负载均衡"
	}
}

func (b *Bot) groupDetail(group db.Group, settings map[string]string) (string, *InlineKeyboardMarkup) {
	mode := ""
	if group.SwitchMode != nil {
		mode = *group.SwitchMode
	}
	info := fmt.Sprintf("【%s】（%s）", bold(group.Name), modeLabel(mode, settings["switch_mode"]))
	kbRows := [][]InlineButton{{{Text: info, CallbackData: "noop"}}}
	rows := b.publicAccounts(settings)
	var members []PublicAccount
	for _, r := range rows {
		for _, gid := range r.GroupIDs {
			if gid == group.ID {
				members = append(members, r)
				break
			}
		}
	}
	if len(members) == 0 {
		kbRows = append(kbRows, []InlineButton{{Text: "该分组没有成员", CallbackData: "noop"}})
		kbRows = append(kbRows, backRow("menu:groups"))
		return siteTitle(settings), kb(kbRows)
	}
	var shown []PublicAccount
	for _, m := range members {
		if m.StatusLabel == "在线" || m.StatusLabel == "排队中" {
			shown = append(shown, m)
		}
	}
	if len(shown) == 0 {
		kbRows = append(kbRows, []InlineButton{{Text: "暂无在线或排队中的成员", CallbackData: "noop"}})
		kbRows = append(kbRows, backRow("menu:groups"))
		return siteTitle(settings), kb(kbRows)
	}
	var btns [][2]string
	for _, m := range shown {
		btns = append(btns, [2]string{
			fmt.Sprintf("%s %s", StatusDotEmoji(m.StatusDot), bold(m.Name)), "noop"})
	}
	kbRows = append(kbRows, pairRows(btns)...)
	kbRows = append(kbRows, backRow("menu:groups"))
	return siteTitle(settings), kb(kbRows)
}

func (b *Bot) cmdTimers(settings map[string]string) string {
	rows, err := db.ListAccounts()
	if err != nil {
		return "定时任务"
	}
	lines := []string{"定时任务"}
	for _, a := range rows {
		if a.DailyScheduleEnabled != 0 {
			on := a.DailyOnTime
			if on == "" {
				on = "08:00"
			}
			off := a.DailyOffTime
			if off == "" {
				off = "20:00"
			}
			lines = append(lines, fmt.Sprintf("%s：%s 开 / %s 关", bold(a.Name), on, off))
		} else {
			lines = append(lines, fmt.Sprintf("%s：未启用", bold(a.Name)))
		}
	}
	reportTime := settings["daily_report_time"]
	if reportTime == "" {
		reportTime = "00:00"
	}
	lines = append(lines, "每日推送："+reportTime)
	return strings.Join(lines, "\n")
}

func (b *Bot) cmdUpdate() string {
	if b.CheckUpdate == nil {
		return "已是最新版本\n当前版本：dev"
	}
	st := b.CheckUpdate()
	cur := st.CurrentVersion
	if cur == "" {
		cur = "dev"
	}
	if !st.UpdateAvailable {
		return fmt.Sprintf("已是最新版本\n当前版本：%s", cur)
	}
	if b.StartUpdate == nil {
		return "有新版本，但在线更新未接入"
	}
	started, message, manual := b.StartUpdate()
	if !started {
		msg := message
		if msg == "" {
			msg = "无法在线更新"
		}
		if manual != "" {
			msg += "\n手动更新：" + manual
		}
		return msg
	}
	latest := st.LatestVersion
	if len(latest) > 7 {
		latest = latest[:7]
	}
	if latest == "" {
		latest = "—"
	}
	return fmt.Sprintf("更新已开始，容器将重启\n当前版本：%s\n最新版本：%s\n机器人随容器重启，稍后恢复",
		cur, latest)
}

func (b *Bot) cmdHelp() string {
	lines := []string{"可用命令："}
	for _, c := range Commands {
		lines = append(lines, "/"+c[0]+" "+c[1])
	}
	return strings.Join(lines, "\n")
}

// ---- message / callback handling ----

// HandleMessage processes one incoming message; unauthorized chats are
// silently ignored.
func (b *Bot) HandleMessage(settings map[string]string, msg *Message) {
	if msg == nil || !Authorized(settings, msg.Chat.ID) {
		return
	}
	text := strings.TrimSpace(msg.Text)
	chatID := msg.Chat.ID
	pending := db.GetFlag(pendingTimerKey(chatID))
	if strings.HasPrefix(text, "/") {
		if pending != "" {
			_ = db.DeleteFlag(pendingTimerKey(chatID))
		}
		tokens := strings.Fields(text)
		cmd := strings.ToLower(strings.TrimPrefix(tokens[0], "/"))
		if i := strings.Index(cmd, "@"); i >= 0 {
			cmd = cmd[:i]
		}
		args := tokens[1:]
		reply, markup := b.Dispatch(settings, cmd, args)
		b.send(settings, reply, markup)
		return
	}
	if pending != "" {
		b.handleTimerInput(settings, chatID, pending, text)
		return
	}
	b.send(settings, "请用命令操作，输入 /help 查看命令", nil)
}

func (b *Bot) handleTimerInput(settings map[string]string, chatID int64, pending, text string) {
	key := pendingTimerKey(chatID)
	parts := strings.SplitN(pending, ":", 2)
	if len(parts) != 2 {
		_ = db.DeleteFlag(key)
		return
	}
	aid, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		_ = db.DeleteFlag(key)
		return
	}
	field := parts[1]
	if !hhmmRe.MatchString(strings.TrimSpace(text)) {
		b.send(settings, "时间格式不对，请用 HH:MM 回复（例如 08:00）", nil)
		return
	}
	text = strings.TrimSpace(text)
	cur, err := db.GetAccount(aid)
	if err != nil || cur == nil {
		_ = db.DeleteFlag(key)
		b.send(settings, "账户不存在", nil)
		return
	}
	other := cur.DailyOffTime
	if field == "off" {
		other = cur.DailyOnTime
	}
	if cur.DailyScheduleEnabled != 0 && other == text {
		b.send(settings, "开机时间与关机时间不能相同，请重新回复", nil)
		return
	}
	col := "daily_on_time"
	if field == "off" {
		col = "daily_off_time"
	}
	updateErr := error(nil)
	if b.Ops != nil {
		updateErr = b.Ops.UpdateAccount(aid, map[string]interface{}{col: text})
	} else {
		_, updateErr = db.UpdateAccount(aid, map[string]interface{}{col: text})
	}
	if updateErr != nil {
		b.send(settings, fmt.Sprintf("保存失败：%v", updateErr), nil)
		return
	}
	_ = db.DeleteFlag(key)
	rows := b.publicAccounts(settings)
	for _, r := range rows {
		if r.ID == aid {
			reply, markup := b.timersDetail(r, settings)
			b.send(settings, reply, markup)
			return
		}
	}
}

// HandleCallback processes one callback query; unauthorized chats are
// silently ignored.
func (b *Bot) HandleCallback(settings map[string]string, cb *CallbackQuery) {
	if cb == nil || cb.Message == nil || !Authorized(settings, cb.Message.Chat.ID) {
		return
	}
	b.answerCallback(settings, cb.ID, "")
	data := cb.Data
	chatID := cb.Message.Chat.ID
	messageID := cb.Message.MessageID
	currentText := cb.Message.Text

	show := func(text string, markup *InlineKeyboardMarkup) {
		if text == currentText && kbSig(markup) == kbSig(cb.Message.ReplyMarkup) {
			return
		}
		if messageID != 0 && b.edit(settings, chatID, messageID, text, markup) {
			return
		}
		b.send(settings, text, markup)
	}
	refreshDetail := func(aid int64) {
		for _, r := range b.publicAccounts(settings) {
			if r.ID == aid {
				reply, markup := b.instanceDetail(r, settings)
				show(reply, markup)
				return
			}
		}
	}
	refreshTimers := func(aid int64) {
		for _, r := range b.publicAccounts(settings) {
			if r.ID == aid {
				reply, markup := b.timersDetail(r, settings)
				show(reply, markup)
				return
			}
		}
	}
	if !strings.HasPrefix(data, "timer_set_on:") && !strings.HasPrefix(data, "timer_set_off:") {
		_ = db.DeleteFlag(pendingTimerKey(chatID))
	}
	answer := func(text string) { b.answerCallback(settings, cb.ID, text) }

	switch {
	case data == "noop":
		return
	case strings.HasPrefix(data, "menu:"):
		key := strings.TrimPrefix(data, "menu:")
		mapping := map[string]string{
			"menu": "menu", "list": "list", "groups": "groups",
			"timers": "timers", "update": "update", "help": "help",
		}
		cmd, ok := mapping[key]
		if !ok {
			return
		}
		reply, markup := b.Dispatch(settings, cmd, nil)
		show(reply, markup)
	case strings.HasPrefix(data, "detail:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "detail:"), 10, 64)
		if err != nil {
			return
		}
		for _, r := range b.publicAccounts(settings) {
			if r.ID == aid {
				reply, markup := b.instanceDetail(r, settings)
				show(reply, markup)
				return
			}
		}
		show("实例不存在", nil)
	case strings.HasPrefix(data, "power:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "power:"), 10, 64)
		if err != nil {
			return
		}
		answer(b.doPower(aid))
		refreshDetail(aid)
	case strings.HasPrefix(data, "powersave:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "powersave:"), 10, 64)
		if err != nil {
			return
		}
		answer(b.doPowerSave(aid))
		refreshDetail(aid)
	case strings.HasPrefix(data, "eip:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "eip:"), 10, 64)
		if err != nil {
			return
		}
		answer(b.doReplaceEIP(aid))
		refreshDetail(aid)
	case strings.HasPrefix(data, "timers:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "timers:"), 10, 64)
		if err != nil {
			return
		}
		for _, r := range b.publicAccounts(settings) {
			if r.ID == aid {
				reply, markup := b.timersDetail(r, settings)
				show(reply, markup)
				return
			}
		}
		show("实例不存在", nil)
	case strings.HasPrefix(data, "timer_toggle:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "timer_toggle:"), 10, 64)
		if err != nil {
			return
		}
		answer(b.doTimerToggle(aid))
		refreshTimers(aid)
	case strings.HasPrefix(data, "timer_set_on:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "timer_set_on:"), 10, 64)
		if err != nil {
			return
		}
		for _, r := range b.publicAccounts(settings) {
			if r.ID == aid {
				_ = db.SetFlag(pendingTimerKey(chatID), fmt.Sprintf("%d:on", aid))
				b.send(settings, fmt.Sprintf("请直接回复 %s 的开机时间，格式 HH:MM（例如 08:00）；发送其他命令可取消。", bold(r.Name)), nil)
				return
			}
		}
	case strings.HasPrefix(data, "timer_set_off:"):
		aid, err := strconv.ParseInt(strings.TrimPrefix(data, "timer_set_off:"), 10, 64)
		if err != nil {
			return
		}
		for _, r := range b.publicAccounts(settings) {
			if r.ID == aid {
				_ = db.SetFlag(pendingTimerKey(chatID), fmt.Sprintf("%d:off", aid))
				b.send(settings, fmt.Sprintf("请直接回复 %s 的关机时间，格式 HH:MM（例如 20:00）；发送其他命令可取消。", bold(r.Name)), nil)
				return
			}
		}
	case strings.HasPrefix(data, "group:"):
		gid, err := strconv.ParseInt(strings.TrimPrefix(data, "group:"), 10, 64)
		if err != nil {
			return
		}
		groups, _ := db.ListGroups()
		for _, g := range groups {
			if g.ID == gid {
				reply, markup := b.groupDetail(g, settings)
				show(reply, markup)
				return
			}
		}
		show("分组不存在", nil)
	}
}

// ---- polling ----

// PollOnce runs one getUpdates round; returns false on transport/API
// failure (the loop backs off). The offset is persisted after each
// successful round.
func (b *Bot) PollOnce(settings map[string]string) bool {
	offset := int64(0)
	if v := db.GetFlag(OffsetFlag); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			offset = n
		}
	}
	result := b.api("getUpdates", map[string]interface{}{
		"offset": offset, "timeout": PollTimeout, "limit": 100,
	}, settings, (PollTimeout+10)*time.Second)
	if result == nil {
		return false
	}
	raw, _ := json.Marshal(result)
	var updates []Update
	if err := json.Unmarshal(raw, &updates); err != nil {
		return false
	}
	maxID := offset
	for _, u := range updates {
		if u.UpdateID+1 > maxID {
			maxID = u.UpdateID + 1
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("bot: 处理消息失败: %v", r)
				}
			}()
			if u.Message != nil {
				b.HandleMessage(settings, u.Message)
			} else if u.CallbackQuery != nil {
				b.HandleCallback(settings, u.CallbackQuery)
			}
		}()
	}
	if maxID != offset {
		_ = db.SetFlag(OffsetFlag, strconv.FormatInt(maxID, 10))
	}
	return true
}

func (b *Bot) settings() map[string]string {
	if b.SettingsProvider != nil {
		if s, err := b.SettingsProvider(); err == nil {
			return s
		}
	}
	s, err := db.GetSettings()
	if err != nil || s == nil {
		return map[string]string{}
	}
	return s
}

func (b *Bot) loop() {
	defer close(b.doneCh)
	for {
		select {
		case <-b.stopCh:
			return
		default:
		}
		settings := b.settings()
		if !enabled(settings) {
			select {
			case <-b.stopCh:
				return
			case <-time.After(IdleWaitSeconds * time.Second):
			}
			continue
		}
		b.mu.Lock()
		if !b.commandsRegistered {
			b.registerCommands(settings)
			b.commandsRegistered = true
		}
		b.mu.Unlock()
		if !b.PollOnce(settings) {
			select {
			case <-b.stopCh:
				return
			case <-time.After(ErrorBackoffSeconds * time.Second):
			}
		}
	}
}

// Start launches the polling goroutine (idempotent).
func (b *Bot) Start() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return
	}
	b.stopCh = make(chan struct{})
	b.doneCh = make(chan struct{})
	b.running = true
	go b.loop()
}

// Stop halts polling and waits up to timeout for the loop to exit.
func (b *Bot) Stop(timeout time.Duration) {
	b.mu.Lock()
	if !b.running {
		b.mu.Unlock()
		return
	}
	close(b.stopCh)
	doneCh := b.doneCh
	b.running = false
	b.mu.Unlock()
	select {
	case <-doneCh:
	case <-time.After(timeout):
	}
}

// Wake is a no-op kept for symmetry with the scheduler; the bot loop
// re-reads settings every iteration.
func (b *Bot) Wake() {}

// IsConfigured reports whether a token and chat id are bound (api-facing).
func (b *Bot) IsConfigured() bool {
	s := b.settings()
	return tokenOf(s) != "" && chatIDOf(s) != ""
}

// SendMessage sends a plain-text message to the bound chat (api-facing).
func (b *Bot) SendMessage(ctx context.Context, text string) error {
	_ = ctx
	settings := b.settings()
	if tokenOf(settings) == "" || chatIDOf(settings) == "" {
		return fmt.Errorf("Telegram 未配置")
	}
	if b.SendFunc != nil {
		return b.SendFunc(settings, text, nil)
	}
	payload := map[string]interface{}{"chat_id": chatIDOf(settings), "text": text}
	if b.api("sendMessage", payload, settings, 15*time.Second) == nil {
		return fmt.Errorf("Telegram 发送失败")
	}
	return nil
}

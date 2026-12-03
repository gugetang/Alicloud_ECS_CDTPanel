package bot

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

var (
	testDBOnce sync.Once
	testCfg    *config.Config
)

func setupTestDB(t *testing.T) {
	t.Helper()
	testDBOnce.Do(func() {
		dir, err := os.MkdirTemp("", "cdt-bot-test-")
		if err != nil {
			panic(err)
		}
		testCfg = &config.Config{DBPath: dir + "/cdt.db", TZ: "Asia/Shanghai"}
		if _, err := db.Connect(testCfg.DBPath); err != nil {
			panic(err)
		}
		if err := db.InitDB(testCfg); err != nil {
			panic(err)
		}
	})
}

func testSettings() map[string]string {
	return map[string]string{
		"telegram_token": "tok", "telegram_chat_id": "12345",
		"bot_enabled": "1", "site_name": "CDT 面板",
		"notify_proxy": "", "quota_gb": "200",
	}
}

func addAccount(t *testing.T, name, status, instanceID string) int64 {
	t.Helper()
	a, err := db.CreateAccount(map[string]interface{}{
		"name": name, "instance_status": status, "instance_id": instanceID,
		"public_ip": "47.243.214.192", "traffic_used_gb": 10.0, "quota_gb": 200.0,
		"group_id": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

type fakeOps struct {
	starts []int64
	stops  []struct {
		id int64
		sv bool
	}
	eips       []int64
	updates    map[int64]map[string]interface{}
	replaceErr error
	replaceOut EIPResult
}

func (f *fakeOps) Start(id int64) error {
	f.starts = append(f.starts, id)
	return nil
}
func (f *fakeOps) Stop(id int64, stopCharging bool) error {
	f.stops = append(f.stops, struct {
		id int64
		sv bool
	}{id, stopCharging})
	return nil
}
func (f *fakeOps) ReplaceEIP(id int64) (EIPResult, error) {
	f.eips = append(f.eips, id)
	return f.replaceOut, f.replaceErr
}
func (f *fakeOps) UpdateAccount(id int64, fields map[string]interface{}) error {
	if f.updates == nil {
		f.updates = map[int64]map[string]interface{}{}
	}
	f.updates[id] = fields
	_, err := db.UpdateAccount(id, fields)
	return err
}

func TestMaskIP(t *testing.T) {
	if got := MaskIP("47.243.214.192"); got != "47.243.*.*" {
		t.Errorf("got %q", got)
	}
	if got := MaskIP(""); got != "-" {
		t.Errorf("empty got %q", got)
	}
	if got := MaskIP("2001:db8::1"); got != "2001:db8::1" {
		t.Errorf("ipv6 got %q", got)
	}
}

func TestDispatchHelpAndMenu(t *testing.T) {
	setupTestDB(t)
	b := &Bot{}
	settings := testSettings()
	text, _ := b.Dispatch(settings, "help", nil)
	for _, cmd := range []string{"/start", "/menu", "/list", "/groups", "/timers", "/update", "/help"} {
		if !strings.Contains(text, cmd) {
			t.Errorf("help missing %s: %q", cmd, text)
		}
	}
	text, kb := b.Dispatch(settings, "menu", nil)
	if !strings.Contains(text, "面板") {
		t.Errorf("menu title should carry site name, got %q", text)
	}
	if kb == nil || len(kb.InlineKeyboard) != 2 {
		t.Fatalf("menu keyboard should have 2 rows, got %+v", kb)
	}
	text, _ = b.Dispatch(settings, "unknowncmd", nil)
	if !strings.Contains(text, "未知命令") {
		t.Errorf("unknown command should say 未知命令, got %q", text)
	}
}

func TestUnauthorizedMessageIgnored(t *testing.T) {
	setupTestDB(t)
	sent := 0
	b := &Bot{SendFunc: func(map[string]string, string, *InlineKeyboardMarkup) error {
		sent++
		return nil
	}}
	settings := testSettings()
	// Wrong chat: ignored, no reply.
	b.HandleMessage(settings, &Message{Chat: Chat{ID: 999}, Text: "/help"})
	if sent != 0 {
		t.Errorf("unauthorized chat got %d replies, want 0", sent)
	}
	// Bound chat: answered.
	b.HandleMessage(settings, &Message{Chat: Chat{ID: 12345}, Text: "/help"})
	if sent != 1 {
		t.Errorf("authorized chat got %d replies, want 1", sent)
	}
}

func TestListAndDetail(t *testing.T) {
	setupTestDB(t)
	id := addAccount(t, "hk-1", "Stopped", "i-abc123")
	defer func() { _ = db.DeleteAccount(id) }()
	b := &Bot{}
	settings := testSettings()
	text, kb := b.Dispatch(settings, "list", nil)
	if kb == nil {
		t.Fatalf("list should return a keyboard")
	}
	found := false
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			if btn.CallbackData == fmt.Sprintf("detail:%d", id) {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("list keyboard missing detail button for %d: %+v", id, kb)
	}
	// Unknown instance arg.
	text, _ = b.Dispatch(settings, "list", []string{"不存在的名字"})
	if !strings.Contains(text, "找不到实例") {
		t.Errorf("unknown account should say 找不到实例, got %q", text)
	}
	// Detail page shows 开机 for a stopped instance and 更换 EIP for ECS.
	text, kb = b.Dispatch(settings, "list", []string{"hk-1"})
	if kb == nil {
		t.Fatalf("detail should return a keyboard")
	}
	flat := ""
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			flat += btn.Text + "|" + btn.CallbackData + "\n"
		}
	}
	if !strings.Contains(flat, "开机") {
		t.Errorf("stopped instance detail should offer 开机: %q", flat)
	}
	if !strings.Contains(flat, "更换 EIP") {
		t.Errorf("ECS instance detail should offer 更换 EIP: %q", flat)
	}
	_ = text
}

func TestPowerCallbackUsesOps(t *testing.T) {
	setupTestDB(t)
	id := addAccount(t, "hk-2", "Stopped", "i-def456")
	defer func() { _ = db.DeleteAccount(id) }()
	ops := &fakeOps{}
	b := &Bot{
		Ops: ops,
		// Stub the Bot API so no real network is used.
		HTTPDo: func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200,
				Body:   io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`)),
				Header: http.Header{}}, nil
		},
		SendFunc: func(map[string]string, string, *InlineKeyboardMarkup) error { return nil },
	}
	settings := testSettings()
	b.HandleCallback(settings, &CallbackQuery{
		ID:      "cb1",
		Message: &Message{MessageID: 7, Chat: Chat{ID: 12345}, Text: "old"},
		Data:    fmt.Sprintf("power:%d", id),
	})
	if len(ops.starts) != 1 || ops.starts[0] != id {
		t.Errorf("power callback on stopped instance should Start(%d), got %+v", id, ops.starts)
	}
}

func TestTimerInputValidation(t *testing.T) {
	setupTestDB(t)
	id := addAccount(t, "hk-3", "Running", "i-ghi789")
	defer func() { _ = db.DeleteAccount(id) }()
	var sent []string
	b := &Bot{
		Ops: &fakeOps{},
		SendFunc: func(_ map[string]string, text string, _ *InlineKeyboardMarkup) error {
			sent = append(sent, text)
			return nil
		},
	}
	settings := testSettings()
	_ = db.SetFlag(pendingTimerKey(12345), fmt.Sprintf("%d:on", id))
	// Invalid HH:MM → error message, flag kept.
	b.HandleMessage(settings, &Message{Chat: Chat{ID: 12345}, Text: "25:00"})
	if len(sent) == 0 || !strings.Contains(sent[len(sent)-1], "时间格式不对") {
		t.Errorf("invalid time should warn, got %v", sent)
	}
	if db.GetFlag(pendingTimerKey(12345)) == "" {
		t.Errorf("pending flag should be kept after invalid input")
	}
	// Valid HH:MM → saved, flag cleared.
	b.HandleMessage(settings, &Message{Chat: Chat{ID: 12345}, Text: "07:30"})
	if db.GetFlag(pendingTimerKey(12345)) != "" {
		t.Errorf("pending flag should be cleared after valid input")
	}
	a, _ := db.GetAccount(id)
	if a.DailyOnTime != "07:30" {
		t.Errorf("daily_on_time = %q, want 07:30", a.DailyOnTime)
	}
}

func TestUnauthorizedCallbackIgnored(t *testing.T) {
	setupTestDB(t)
	ops := &fakeOps{}
	b := &Bot{Ops: ops}
	settings := testSettings()
	b.HandleCallback(settings, &CallbackQuery{
		ID:      "cb2",
		Message: &Message{MessageID: 1, Chat: Chat{ID: 999}},
		Data:    "power:1",
	})
	if len(ops.starts) != 0 || len(ops.stops) != 0 {
		t.Errorf("unauthorized callback executed ops: %+v %+v", ops.starts, ops.stops)
	}
}

// TestHTTPClientTimeoutFollowsCallTimeout: 客户端超时必须跟随调用方
// 的超时。getUpdates 长轮询 30s，以前客户端固定 15s，每次空闲轮询
// 都在 15s 被掐断、刷一条超时日志，30s 长轮询永远等不到返回。
func TestHTTPClientTimeoutFollowsCallTimeout(t *testing.T) {
	b := &Bot{}
	longPoll := (PollTimeout + 10) * time.Second
	if got := b.httpClient(testSettings(), longPoll).Timeout; got != longPoll {
		t.Fatalf("长轮询客户端超时 = %v，应为 %v", got, longPoll)
	}
	if got := b.httpClient(testSettings(), 15*time.Second).Timeout; got != 15*time.Second {
		t.Fatalf("普通调用客户端超时 = %v，应为 15s", got)
	}
}

// TestPollOnceFailureLogThrottled: getUpdates 连续失败时只记一次
// 日志，恢复时记一次，恢复后再次失败重新记。
func TestPollOnceFailureLogThrottled(t *testing.T) {
	setupTestDB(t)
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(oldOut)
	failDo := func(req *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("dial timeout")
	}
	b := &Bot{HTTPDo: failDo}
	settings := testSettings()
	for i := 0; i < 3; i++ {
		if b.PollOnce(settings) {
			t.Fatal("HTTPDo 失败时 PollOnce 应返回 false")
		}
	}
	if n := strings.Count(buf.String(), "API getUpdates 请求失败"); n != 1 {
		t.Fatalf("连续 3 次失败应只记 1 次日志，got %d：%s", n, buf.String())
	}
	b.HTTPDo = func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":[]}`)),
		}, nil
	}
	if !b.PollOnce(settings) {
		t.Fatal("HTTPDo 成功时 PollOnce 应返回 true")
	}
	if n := strings.Count(buf.String(), "轮询恢复"); n != 1 {
		t.Fatalf("恢复应记 1 次日志，got %d：%s", n, buf.String())
	}
	b.HTTPDo = failDo
	if b.PollOnce(settings) {
		t.Fatal("HTTPDo 失败时 PollOnce 应返回 false")
	}
	if n := strings.Count(buf.String(), "API getUpdates 请求失败"); n != 2 {
		t.Fatalf("恢复后再次失败应重新记日志，got %d", n)
	}
}

// TestHTTPClientSurvivesLongPoll: 模拟 Telegram 长轮询（服务端 20s
// 后返回）：新客户端（超时 40s）必须等到返回；旧的固定 15s 客户端
// 会在 15s 被掐断，这正是线上 getUpdates 每轮超时的原因。
func TestHTTPClientSurvivesLongPoll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Second)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	defer srv.Close()
	b := &Bot{}
	client := b.httpClient(testSettings(), (PollTimeout+10)*time.Second)
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("40s 超时客户端应等完 20s 长轮询，got: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("长轮询返回不对：%s", body)
	}
}

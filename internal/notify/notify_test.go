package notify

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func TestMaskIP(t *testing.T) {
	cases := []struct{ in, want string }{
		{"47.243.214.192", "47.243.*.*"},
		{"1.2.3.4", "1.2.*.*"},
		{"", "—"},
		{"2001:db8::1", "2001:db8::1"},
		{"not-an-ip", "not-an-ip"},
	}
	for _, c := range cases {
		if got := MaskIP(c.in); got != c.want {
			t.Errorf("MaskIP(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFormatMoney(t *testing.T) {
	if got := FormatMoney(nil, "USD"); got != "—" {
		t.Errorf("nil money = %q, want —", got)
	}
	if got := FormatMoney(f64(12.5), "USD"); got != "$12.50" {
		t.Errorf("USD = %q", got)
	}
	if got := FormatMoney(f64(12.5), "CNY"); got != "¥12.50" {
		t.Errorf("CNY = %q", got)
	}
}

func TestBuildDailyReportChunkingAndMasking(t *testing.T) {
	var accounts []ReportAccount
	for i := 0; i < 12; i++ {
		accounts = append(accounts, ReportAccount{
			Name: fmt.Sprintf("实例-%02d", i+1), InstanceStatus: "Running",
			PublicIP: "47.243.214.192", TrafficUsedGB: f64(10.5), QuotaGB: f64(200),
			BillingMonthCost: f64(1.23), BillingCurrency: "USD",
			BillingBalance: f64(5), BillingBalanceCurrency: "USD",
		})
	}
	chunks := BuildDailyReport(accounts, "2026-12-03", "CDT 面板")
	if len(chunks) != 3 {
		t.Fatalf("12 accounts → %d chunks, want 3 (5/5/2)", len(chunks))
	}
	if chunks[0].Accounts != 5 || chunks[1].Accounts != 5 || chunks[2].Accounts != 2 {
		t.Fatalf("chunk sizes = %d/%d/%d, want 5/5/2",
			chunks[0].Accounts, chunks[1].Accounts, chunks[2].Accounts)
	}
	for i, ch := range chunks {
		if n := len([]rune(ch.HTML)); n > DailyMaxChars {
			t.Errorf("chunk %d HTML is %d runes, want ≤ %d", i, n, DailyMaxChars)
		}
		if !strings.Contains(ch.Text, "47.243.*.*") {
			t.Errorf("chunk %d text does not mask IP: %q", i, ch.Text)
		}
		if strings.Contains(ch.Text, "47.243.214.192") {
			t.Errorf("chunk %d leaks full IP", i)
		}
	}
	if !strings.Contains(chunks[0].HTML, "（第 1/3 部分）") {
		t.Errorf("first chunk missing part label: %q", chunks[0].HTML[:120])
	}
	// 7 lines per account: count the emoji-led lines of the first account.
	lines := strings.Split(chunks[0].Text, "\n")
	accountLines := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "👤") || strings.HasPrefix(l, "💻") || strings.HasPrefix(l, "🌐") ||
			strings.HasPrefix(l, "📊") || strings.HasPrefix(l, "💰") || strings.HasPrefix(l, "💬") {
			accountLines++
		}
	}
	if accountLines != 5*7 {
		t.Errorf("first chunk has %d account lines, want %d (5 accounts × 7)", accountLines, 5*7)
	}
	// Single account report has no part label.
	one := BuildDailyReport(accounts[:1], "2026-12-03", "")
	if len(one) != 1 || strings.Contains(one[0].HTML, "部分") {
		t.Errorf("single-account report should have no part label, got %q", one[0].HTML)
	}
	if !strings.Contains(one[0].HTML, "[AliCloud每日报告]") {
		t.Errorf("empty site name should fall back to [AliCloud每日报告], got %q", one[0].HTML)
	}
}

func TestFilterDailyReportAccounts(t *testing.T) {
	accounts := []ReportAccount{{Name: "a"}}
	if got := FilterDailyReportAccounts(accounts, map[string]string{"daily_report_enabled": "0"}, false); len(got) != 0 {
		t.Errorf("disabled global switch should filter all, got %d", len(got))
	}
	if got := FilterDailyReportAccounts(accounts, map[string]string{"daily_report_enabled": "0"}, true); len(got) != 1 {
		t.Errorf("force should include all, got %d", len(got))
	}
	if got := FilterDailyReportAccounts(accounts, map[string]string{}, false); len(got) != 1 {
		t.Errorf("missing key defaults to enabled, got %d", len(got))
	}
}

func TestSendRespectsToggleAndLogOnly(t *testing.T) {
	calls := 0
	n := &Notifier{
		Settings: map[string]string{
			"telegram_enabled": "1", "telegram_token": "tok", "telegram_chat_id": "123",
			"notify_instance_status": "0",
		},
		HTTPDo: func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
		},
	}
	// Toggle off → no send.
	if sent := n.Send("instance_start", "t", "d", false); len(sent) != 0 || calls != 0 {
		t.Errorf("toggle off: sent=%v calls=%d", sent, calls)
	}
	// LOG_ONLY_EVENTS never pushes without force.
	if sent := n.Send("error", "t", "d", false); len(sent) != 0 || calls != 0 {
		t.Errorf("log-only: sent=%v calls=%d", sent, calls)
	}
	// force bypasses the toggle (test send).
	if sent := n.Send("instance_start", "t", "d", true); len(sent) != 1 || calls != 1 {
		t.Errorf("force: sent=%v calls=%d", sent, calls)
	}
}

func TestTelegram429RetryOnce(t *testing.T) {
	calls := 0
	slept := time.Duration(0)
	n := &Notifier{
		Settings: map[string]string{
			"telegram_enabled": "1", "telegram_token": "tok", "telegram_chat_id": "123",
		},
		Sleep: func(d time.Duration) { slept = d },
		HTTPDo: func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				body := `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":7}}`
				return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: http.Header{}}, nil
		},
	}
	sent := n.Send("instance_start", "t", "d", true)
	if len(sent) != 1 || calls != 2 {
		t.Fatalf("429 retry: sent=%v calls=%d, want 1 channel / 2 calls", sent, calls)
	}
	if slept != 7*time.Second {
		t.Errorf("slept %v, want 7s (retry_after)", slept)
	}
}

func TestTelegram429NoRetryAfterNoRetry(t *testing.T) {
	calls := 0
	n := &Notifier{
		Settings: map[string]string{
			"telegram_enabled": "1", "telegram_token": "tok", "telegram_chat_id": "123",
		},
		HTTPDo: func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(`{"ok":false}`)), Header: http.Header{}}, nil
		},
	}
	sent := n.Send("instance_start", "t", "d", true)
	if len(sent) != 0 || calls != 1 {
		t.Errorf("429 without retry_after: sent=%v calls=%d, want no retry", sent, calls)
	}
	if _, ok := n.LastErrors["telegram"]; !ok {
		t.Errorf("expected telegram last_error to be recorded")
	}
}

func TestCheckTelegramSteps(t *testing.T) {
	// Missing config → single failed step.
	res := CheckTelegram(map[string]string{})
	if res.OK || len(res.Steps) != 1 || res.Steps[0].Name != "配置" || res.Steps[0].OK {
		t.Fatalf("missing config: %+v", res)
	}
	old := tgCheckGet
	defer func() { tgCheckGet = old }()
	tgCheckGet = func(rawURL, proxy string) (int, []byte, error) {
		switch {
		case strings.HasSuffix(rawURL, "/getMe"):
			return 200, []byte(`{"ok":true,"result":{"username":"cdbot"}}`), nil
		case strings.Contains(rawURL, "/getChat"):
			return 200, []byte(`{"ok":true,"result":{"title":"My Group"}}`), nil
		default:
			return 200, []byte(`{}`), nil
		}
	}
	res = CheckTelegram(map[string]string{"telegram_token": "tok", "telegram_chat_id": "123"})
	if !res.OK || len(res.Steps) != 3 {
		t.Fatalf("happy path: ok=%v steps=%+v", res.OK, res.Steps)
	}
	if res.Steps[1].Name != "Token" || !strings.Contains(res.Steps[1].Detail, "@cdbot") {
		t.Errorf("token step: %+v", res.Steps[1])
	}
	if res.Steps[2].Name != "Chat ID" || !strings.Contains(res.Steps[2].Detail, "My Group") {
		t.Errorf("chat step: %+v", res.Steps[2])
	}
	// Bad token → stops at the Token step.
	tgCheckGet = func(rawURL, proxy string) (int, []byte, error) {
		if strings.HasSuffix(rawURL, "/getMe") {
			return 401, []byte(`{"ok":false,"description":"Unauthorized"}`), nil
		}
		return 200, []byte(`{}`), nil
	}
	res = CheckTelegram(map[string]string{"telegram_token": "bad", "telegram_chat_id": "123"})
	if res.OK || len(res.Steps) != 2 || res.Steps[1].OK {
		t.Fatalf("bad token should stop at Token step: %+v", res)
	}
}

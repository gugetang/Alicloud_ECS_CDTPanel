package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

// doReqIP is doReq with a distinct X-Forwarded-For so login rate
// limiting in one test cannot lock out another test (the limiter is
// a process-global in-memory store keyed by client IP).
func doReqIP(t *testing.T, h http.Handler, method, path string, body interface{}, token, ip string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ip != "" {
		req.Header.Set("X-Forwarded-For", ip)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func setupToken(t *testing.T, h http.Handler, ip string) string {
	t.Helper()
	rec := doReqIP(t, h, "POST", "/api/auth/setup", map[string]string{"password": "secret123"}, "", ip)
	if rec.Code != 200 {
		t.Fatalf("setup = %d, %s", rec.Code, rec.Body.String())
	}
	return decode(t, rec)["token"].(string)
}

func decodeArr(t *testing.T, rec *httptest.ResponseRecorder) []interface{} {
	t.Helper()
	var arr []interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
		t.Fatalf("decode array %q: %v", rec.Body.String(), err)
	}
	return arr
}

// H-A1: login with no admin password set must be 400, not a token.
func TestHighA1LoginWithoutPassword(t *testing.T) {
	_, h := testServer(t)
	rec := doReqIP(t, h, "POST", "/api/auth/login", map[string]string{"username": "admin", "password": "whatever"}, "", "10.0.0.1")
	if rec.Code != 400 {
		t.Fatalf("login without password = %d, %s", rec.Code, rec.Body.String())
	}
	m := decode(t, rec)
	if m["detail"] != "尚未设置管理员密码" {
		t.Fatalf("detail = %v", m)
	}
	if _, ok := m["error"]; ok {
		t.Fatalf("error body must use detail, got %v", m)
	}
	if _, ok := m["token"]; ok {
		t.Fatalf("must not issue a token, got %v", m)
	}
}

// H-A2: empty username must not bypass a configured admin_name.
func TestHighA2EmptyUsernameRejected(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.0.2")
	_ = token
	hash, err := security.HashPassword("secret123")
	if err != nil {
		t.Fatal(err)
	}
	mustSetFlag(t, "admin_password_hash", hash)
	mustSetFlag(t, "admin_name", "boss")
	// Empty username + right password: 401.
	rec := doReqIP(t, h, "POST", "/api/auth/login", map[string]string{"username": "", "password": "secret123"}, "", "10.0.0.3")
	if rec.Code != 401 {
		t.Fatalf("empty username login = %d, %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["detail"] != "账号或密码错误" {
		t.Fatalf("detail = %s", rec.Body.String())
	}
	// Wrong name + right password: 401.
	rec = doReqIP(t, h, "POST", "/api/auth/login", map[string]string{"username": "someone", "password": "secret123"}, "", "10.0.0.4")
	if rec.Code != 401 {
		t.Fatalf("wrong name login = %d, %s", rec.Code, rec.Body.String())
	}
	// Right name + right password: 200 with token.
	rec = doReqIP(t, h, "POST", "/api/auth/login", map[string]string{"username": "boss", "password": "secret123"}, "", "10.0.0.5")
	if rec.Code != 200 || decode(t, rec)["token"] == nil {
		t.Fatalf("correct login = %d, %s", rec.Code, rec.Body.String())
	}
}

// H-A3: GET /api/logs returns a bare array.
func TestHighA3LogsBareArray(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.0.6")
	if _, err := db.AddEvent("info", "t1", "d1", nil, nil, 1700000000); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, h, "GET", "/api/logs?limit=100", nil, token)
	if rec.Code != 200 {
		t.Fatalf("logs = %d, %s", rec.Code, rec.Body.String())
	}
	arr := decodeArr(t, rec)
	if len(arr) != 1 {
		t.Fatalf("logs len = %d, %s", len(arr), rec.Body.String())
	}
}

// H-A4: GET /api/timezones returns current + value/Chinese labels.
func TestHighA4TimezonesShape(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.0.7")
	mustSetSettings(t, map[string]string{"timezone": "Asia/Tokyo"})
	rec := doReq(t, h, "GET", "/api/timezones", nil, token)
	if rec.Code != 200 {
		t.Fatalf("timezones = %d, %s", rec.Code, rec.Body.String())
	}
	m := decode(t, rec)
	if m["current"] != "Asia/Tokyo" {
		t.Fatalf("current = %v", m["current"])
	}
	tzs, _ := m["timezones"].([]interface{})
	if len(tzs) != 15 {
		t.Fatalf("timezones len = %d", len(tzs))
	}
	first, _ := tzs[0].(map[string]interface{})
	if first["value"] != "Asia/Shanghai" || first["label"] != "上海 Asia/Shanghai" {
		t.Fatalf("first tz = %v", first)
	}
}

// H-A5: GET /api/settings carries the *_configured/*_bound flags.
func TestHighA5SettingsConfiguredFlags(t *testing.T) {
	s, h := testServer(t)
	token := setupToken(t, h, "10.0.0.8")
	enc, err := s.MasterKey.EncryptSecret("gsecret")
	if err != nil {
		t.Fatal(err)
	}
	mustSetSettings(t, map[string]string{
		"cloudflare_token": "cf", "email_password": "em",
		"telegram_token":         "tg",
		"google_oauth_client_id": "gid", "google_oauth_client_secret": enc,
	})
	mustSetFlag(t, "admin_oauth_identity", "google:12345")
	rec := doReq(t, h, "GET", "/api/settings", nil, token)
	if rec.Code != 200 {
		t.Fatalf("settings = %d, %s", rec.Code, rec.Body.String())
	}
	m := decode(t, rec)
	for k, want := range map[string]interface{}{
		"cloudflare_configured": true, "email_configured": true,
		"telegram_configured": true, "google_oauth_configured": true,
		"github_oauth_configured": false, "google_oauth_bound": true,
		"github_oauth_bound": false,
	} {
		if m[k] != want {
			t.Fatalf("%s = %v, want %v (body keys present: %v)", k, m[k], want, m)
		}
	}
}

// H-A6: account rows carry protection_threshold_pct_raw.
func TestHighA6ThresholdRaw(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.0.9")
	if _, err := db.CreateAccount(map[string]interface{}{"name": "A", "protection_threshold_pct": 80.0}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateAccount(map[string]interface{}{"name": "B"}); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, h, "GET", "/api/accounts", nil, token)
	if rec.Code != 200 {
		t.Fatalf("accounts = %d, %s", rec.Code, rec.Body.String())
	}
	m := decode(t, rec)
	rows, _ := m["accounts"].([]interface{})
	if len(rows) != 2 {
		t.Fatalf("accounts len = %d", len(rows))
	}
	byName := map[string]map[string]interface{}{}
	for _, r := range rows {
		rm, _ := r.(map[string]interface{})
		byName[rm["name"].(string)] = rm
	}
	if byName["A"]["protection_threshold_pct_raw"] != 80.0 {
		t.Fatalf("A raw threshold = %v", byName["A"]["protection_threshold_pct_raw"])
	}
	if _, ok := byName["B"]["protection_threshold_pct_raw"]; !ok {
		t.Fatalf("B must carry the raw key (null), got %v", byName["B"])
	}
	if byName["B"]["protection_threshold_pct_raw"] != nil {
		t.Fatalf("B raw threshold = %v, want null", byName["B"]["protection_threshold_pct_raw"])
	}
}

// H-A7: stop defaults to stop_charging=true; explicit false is honoured.
func TestHighA7StopCharging(t *testing.T) {
	s, h := testServer(t)
	token := setupToken(t, h, "10.0.0.10")
	fa := &fakeAliyun{}
	s.Aliyun = fa
	a, err := db.CreateAccount(map[string]interface{}{"name": "A"})
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("/api/accounts/%d/stop", a.ID)
	rec := doReq(t, h, "POST", url, map[string]interface{}{}, token)
	if rec.Code != 200 {
		t.Fatalf("stop default = %d, %s", rec.Code, rec.Body.String())
	}
	if !fa.lastStopCharging {
		t.Fatalf("default stop must be stop_charging=true")
	}
	rec = doReq(t, h, "POST", url, map[string]interface{}{"stop_charging": false}, token)
	if rec.Code != 200 {
		t.Fatalf("stop false = %d, %s", rec.Code, rec.Body.String())
	}
	if fa.lastStopCharging {
		t.Fatalf("explicit stop_charging=false must reach the client")
	}
}

// H-A9: error bodies use {"detail"} and bad path params are 422.
func TestHighA9ErrorDetailAnd422(t *testing.T) {
	_, h := testServer(t)
	token := setupToken(t, h, "10.0.0.11")
	rec := doReq(t, h, "GET", "/api/accounts/abc", nil, token)
	_ = rec
	// PUT /api/accounts/xyz is routed (chi matches {aid}); bad id -> 422.
	rec = doReq(t, h, "PUT", "/api/accounts/xyz", map[string]interface{}{"name": "x"}, token)
	if rec.Code != 422 {
		t.Fatalf("bad aid = %d, %s", rec.Code, rec.Body.String())
	}
	m := decode(t, rec)
	if _, ok := m["detail"]; !ok {
		t.Fatalf("error body must have detail, got %v", m)
	}
	if _, ok := m["error"]; ok {
		t.Fatalf("error body must not have error key, got %v", m)
	}
	// Malformed JSON body -> 422.
	rec = doReq(t, h, "POST", "/api/accounts", "{bad json", token)
	if rec.Code != 422 {
		t.Fatalf("malformed body = %d, %s", rec.Code, rec.Body.String())
	}
}

// fakeScheduler implements SchedulerIface for shape tests.
type fakeScheduler struct {
	accounts []db.Account
}

func (f *fakeScheduler) RunOnce(ctx context.Context, dryRun bool) (map[string]interface{}, error) {
	return map[string]interface{}{"ok": true}, nil
}
func (f *fakeScheduler) RefreshCloudStatus(ctx context.Context) ([]db.Account, error) {
	return f.accounts, nil
}
func (f *fakeScheduler) Pause(ctx context.Context, paused bool) error { return nil }
func (f *fakeScheduler) Wake(ctx context.Context) error               { return nil }
func (f *fakeScheduler) RequestImmediateCompare()                     {}

// H-A10: POST /api/cloud/status returns full public account rows.
func TestHighA10CloudStatusRows(t *testing.T) {
	s, h := testServer(t)
	token := setupToken(t, h, "10.0.0.12")
	a, err := db.CreateAccount(map[string]interface{}{"name": "A", "protection_threshold_pct": 77.0})
	if err != nil {
		t.Fatal(err)
	}
	fresh, _ := db.GetAccount(a.ID)
	s.Scheduler = &fakeScheduler{accounts: []db.Account{*fresh}}
	rec := doReq(t, h, "POST", "/api/cloud/status", map[string]interface{}{}, token)
	if rec.Code != 200 {
		t.Fatalf("cloud/status = %d, %s", rec.Code, rec.Body.String())
	}
	arr := decodeArr(t, rec)
	if len(arr) != 1 {
		t.Fatalf("cloud/status len = %d, %s", len(arr), rec.Body.String())
	}
	row, _ := arr[0].(map[string]interface{})
	if row["name"] != "A" || row["protection_threshold_pct_raw"] != 77.0 {
		t.Fatalf("cloud/status row = %v", row)
	}
	if _, ok := row["status_dot"]; !ok {
		t.Fatalf("cloud/status row lacks status_dot: %v", row)
	}
}

// fakeWebDAV implements WebDAVClient with canned download bytes.
type fakeWebDAV struct {
	download    []byte
	downloadErr error
}

func (f *fakeWebDAV) Status(ctx context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{"configured": true}, nil
}
func (f *fakeWebDAV) Test(ctx context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{"ok": true}, nil
}
func (f *fakeWebDAV) Upload(ctx context.Context, filename string, data []byte) error { return nil }
func (f *fakeWebDAV) Download(ctx context.Context, filename string) ([]byte, error) {
	return f.download, f.downloadErr
}

// fakeBackup implements BackupIface with canned restore counts.
type fakeBackup struct {
	restoreCounts map[string]interface{}
	restoreErr    error
	exportData    []byte
}

func (f *fakeBackup) Export(ctx context.Context) ([]byte, error) { return f.exportData, nil }
func (f *fakeBackup) Restore(ctx context.Context, data []byte) (map[string]interface{}, error) {
	return map[string]interface{}{"ok": true, "counts": f.restoreCounts}, f.restoreErr
}

// H-A11: WebDAV download restores and returns counts + an event.
func TestHighA11WebDAVDownloadRestores(t *testing.T) {
	s, h := testServer(t)
	token := setupToken(t, h, "10.0.0.13")
	s.WebDAV = &fakeWebDAV{download: []byte(`{"version":1}`)}
	s.Backup = &fakeBackup{restoreCounts: map[string]interface{}{"accounts": 2, "groups": 1, "domains": 3}}
	rec := doReq(t, h, "POST", "/api/backup/webdav/download", nil, token)
	if rec.Code != 200 {
		t.Fatalf("webdav download = %d, %s", rec.Code, rec.Body.String())
	}
	m := decode(t, rec)
	if m["ok"] != true {
		t.Fatalf("ok = %v", m)
	}
	counts, _ := m["counts"].(map[string]interface{})
	if counts["accounts"] != 2.0 || counts["domains"] != 3.0 {
		t.Fatalf("counts = %v", m["counts"])
	}
	// A "云端恢复" event must be recorded.
	events, err := db.ListEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Title == "云端恢复" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no 云端恢复 event, events = %v", events)
	}
}

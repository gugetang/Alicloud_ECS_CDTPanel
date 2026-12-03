package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

func testServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir:       dir,
		DBPath:        filepath.Join(dir, "cdt.db"),
		MasterKeyPath: filepath.Join(dir, "master.key"),
		TZ:            "Asia/Shanghai",
		Version:       "0.1.0",
	}
	if _, err := db.Connect(cfg.DBPath); err != nil {
		t.Fatalf("db.Connect: %v", err)
	}
	if err := db.InitDB(cfg); err != nil {
		t.Fatalf("db.InitDB: %v", err)
	}
	s := New(cfg, security.NewMasterKey(cfg.MasterKeyPath))
	return s, s.Router()
}

func doReq(t *testing.T, h http.Handler, method, path string, body interface{}, token string) *httptest.ResponseRecorder {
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
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

func TestRouteCount(t *testing.T) {
	_, h := testServer(t)
	r, ok := h.(chi.Router)
	if !ok {
		t.Fatal("Router() is not a chi.Router")
	}
	n := 0
	_ = chi.Walk(r, func(method, route string, handler http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		n++
		return nil
	})
	if n != 70 {
		t.Fatalf("注册路由数 = %d, 期望 70", n)
	}
}

func TestAPI(t *testing.T) {
	_, h := testServer(t)

	// 1. 健康检查（公开）
	rec := doReq(t, h, "GET", "/api/health", nil, "")
	if rec.Code != 200 {
		t.Fatalf("health status = %d", rec.Code)
	}
	if got := decode(t, rec); got["status"] != "ok" || got["version"] != "0.1.0" {
		t.Fatalf("health body = %v", got)
	}

	// 2. 未设置密码前为开放模式：/api/status 不 401
	rec = doReq(t, h, "GET", "/api/status", nil, "")
	if rec.Code != 200 {
		t.Fatalf("open-mode status = %d, body %s", rec.Code, rec.Body.String())
	}

	// 3. setup：短密码 400
	rec = doReq(t, h, "POST", "/api/auth/setup", map[string]string{"password": "123"}, "")
	if rec.Code != 400 {
		t.Fatalf("setup short password = %d", rec.Code)
	}
	// setup 成功并自动登录
	rec = doReq(t, h, "POST", "/api/auth/setup", map[string]string{"password": "secret123"}, "")
	if rec.Code != 200 {
		t.Fatalf("setup = %d, %s", rec.Code, rec.Body.String())
	}
	token := decode(t, rec)["token"].(string)
	if token == "" {
		t.Fatal("setup 未返回 token")
	}
	// 重复 setup 400
	rec = doReq(t, h, "POST", "/api/auth/setup", map[string]string{"password": "secret123"}, "")
	if rec.Code != 400 {
		t.Fatalf("second setup = %d", rec.Code)
	}

	// 4. 设置密码后，未登录 401
	rec = doReq(t, h, "GET", "/api/status", nil, "")
	if rec.Code != 401 {
		t.Fatalf("unauthenticated status = %d, 期望 401", rec.Code)
	}
	rec = doReq(t, h, "GET", "/api/groups", nil, "")
	if rec.Code != 401 {
		t.Fatalf("unauthenticated groups = %d, 期望 401", rec.Code)
	}

	// 5. login：错密码 401，对密码 200
	rec = doReq(t, h, "POST", "/api/auth/login", map[string]string{"password": "wrongpass"}, "")
	if rec.Code != 401 {
		t.Fatalf("login wrong = %d", rec.Code)
	}
	rec = doReq(t, h, "POST", "/api/auth/login", map[string]string{"password": "secret123"}, "")
	if rec.Code != 200 {
		t.Fatalf("login = %d, %s", rec.Code, rec.Body.String())
	}
	token = decode(t, rec)["token"].(string)

	// 6. settings 校验：非法 fixed_switch_time 400
	rec = doReq(t, h, "PUT", "/api/settings", map[string]interface{}{"fixed_switch_time": "25:00"}, token)
	if rec.Code != 400 {
		t.Fatalf("illegal fixed_switch_time = %d, 期望 400", rec.Code)
	}
	rec = doReq(t, h, "PUT", "/api/settings", map[string]interface{}{"fixed_switch_time": "08:30"}, token)
	if rec.Code != 200 {
		t.Fatalf("legal fixed_switch_time = %d", rec.Code)
	}
	// null 按空串处理，不存成 "None"
	rec = doReq(t, h, "PUT", "/api/settings", `{"fixed_switch_time": null, "site_name": "Test"}`, token)
	if rec.Code != 200 {
		t.Fatalf("null settings = %d, %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/settings", nil, token)
	got := decode(t, rec)
	if got["fixed_switch_time"] != "" {
		t.Fatalf("fixed_switch_time after null = %q, 期望空串", got["fixed_switch_time"])
	}
	if got["site_name"] != "Test" {
		t.Fatalf("site_name = %v", got["site_name"])
	}
	// 脱敏：设置 token 后 GET 应为 ********
	rec = doReq(t, h, "PUT", "/api/settings", map[string]interface{}{"cloudflare_token": "cf-secret-123"}, token)
	if rec.Code != 200 {
		t.Fatalf("put token = %d", rec.Code)
	}
	rec = doReq(t, h, "GET", "/api/settings", nil, token)
	if decode(t, rec)["cloudflare_token"] != "********" {
		t.Fatalf("cloudflare_token 未脱敏: %v", decode(t, rec)["cloudflare_token"])
	}
	// PUT 传回 ******** 不应覆盖原值
	rec = doReq(t, h, "PUT", "/api/settings", map[string]interface{}{"cloudflare_token": "********", "site_name": "Test2"}, token)
	if rec.Code != 200 {
		t.Fatalf("put placeholder = %d", rec.Code)
	}
	rec = doReq(t, h, "GET", "/api/settings", nil, token)
	if decode(t, rec)["cloudflare_token"] != "********" {
		t.Fatalf("placeholder 覆盖了原 secret")
	}

	// 7. 时区 15 个
	rec = doReq(t, h, "GET", "/api/timezones", nil, token)
	if rec.Code != 200 {
		t.Fatalf("timezones = %d", rec.Code)
	}
	if tz, ok := decode(t, rec)["timezones"].([]interface{}); !ok || len(tz) != 15 {
		t.Fatalf("timezones 数量 = %v", decode(t, rec)["timezones"])
	}

	// 8. 建账户，检查公开 status 打码与派生字段
	rec = doReq(t, h, "POST", "/api/accounts", map[string]interface{}{
		"name": "acc1", "region": "cn-hongkong", "instance_id": "i-abcdef123456",
		"public_ip": "1.2.3.4", "quota_gb": 200, "traffic_used_gb": 100,
		"access_key_id": "LTAIxxx", "access_key_secret": "s3cr3t",
		"instance_status": "Running",
	}, token)
	if rec.Code != 201 {
		t.Fatalf("create account = %d, %s", rec.Code, rec.Body.String())
	}
	acc := decode(t, rec)
	if _, ok := acc["access_key_secret_enc"]; ok {
		t.Fatal("admin 账户返回含 access_key_secret_enc")
	}
	if acc["has_secret"] != true {
		t.Fatalf("has_secret = %v", acc["has_secret"])
	}
	if acc["usage_rate"] != 50.0 {
		t.Fatalf("usage_rate = %v, 期望 50", acc["usage_rate"])
	}
	// acc1: Running, traffic known, in the default group (CreateAccount
	// falls back to the first group), not serving any domain -> queued
	// (yellow) under Python _public_account, not green.
	if acc["status_dot"] != "yellow" {
		t.Fatalf("status_dot = %v, 期望 yellow（排队中）", acc["status_dot"])
	}
	if acc["status_label"] != "排队中" {
		t.Fatalf("status_label = %v, 期望 排队中", acc["status_label"])
	}
	rec = doReq(t, h, "GET", "/api/public/status", nil, "")
	if rec.Code != 200 {
		t.Fatalf("public status = %d", rec.Code)
	}
	pubBody := rec.Body.String()
	if strings.Contains(pubBody, "s3cr3t") || strings.Contains(pubBody, "LTAIxxx") ||
		strings.Contains(pubBody, "1.2.3.4") || strings.Contains(pubBody, "i-abcdef123456") {
		t.Fatalf("公开 status 泄露了明文 secret/IP/完整 instance_id: %s", pubBody)
	}
	if !strings.Contains(pubBody, "1.2.*.*") {
		t.Fatalf("公开 status IP 未打码: %s", pubBody)
	}
	if !strings.Contains(pubBody, "i-ab****3456") {
		t.Fatalf("公开 status instance_id 未截断打码: %s", pubBody)
	}

	// 9. 日志 limit 钳制：负数 -> 1
	for i := 0; i < 3; i++ {
		_, _ = db.AddEvent("info", "t", "", nil, nil, 1700000000+int64(i))
	}
	rec = doReq(t, h, "GET", "/api/logs?limit=-5", nil, token)
	if rec.Code != 200 {
		t.Fatalf("logs = %d", rec.Code)
	}
	if logs, ok := decode(t, rec)["logs"].([]interface{}); !ok || len(logs) != 1 {
		t.Fatalf("logs limit=-5 应返回 1 条, 得 %v", decode(t, rec)["logs"])
	}

	// 10. 未注入依赖 -> 501
	for _, tc := range []struct{ method, path string }{
		{"POST", "/api/auth/webauthn/authenticate/begin"},
		{"POST", "/api/auth/webauthn/register/begin"},
		{"POST", "/api/schedule/run"},
		{"POST", "/api/notify/test"},
		{"POST", "/api/update/check"},
		{"POST", "/api/cloud/status"},
		{"POST", "/api/aliyun/regions"},
		{"GET", "/api/auth/oauth/google/login"},
	} {
		rec = doReq(t, h, tc.method, tc.path, map[string]interface{}{}, token)
		if rec.Code != 501 {
			t.Fatalf("%s %s = %d, 期望 501", tc.method, tc.path, rec.Code)
		}
		if decode(t, rec)["error"] != NotImplemented {
			t.Fatalf("%s %s 501 body 错误: %s", tc.method, tc.path, rec.Body.String())
		}
	}

	// 11. 不存在的任务 404
	rec = doReq(t, h, "GET", "/api/jobs/999999", nil, token)
	if rec.Code != 404 {
		t.Fatalf("job 404 = %d", rec.Code)
	}

	// 12. 分组 CRUD
	rec = doReq(t, h, "POST", "/api/groups", map[string]interface{}{"name": "g2"}, token)
	if rec.Code != 201 {
		t.Fatalf("create group = %d, %s", rec.Code, rec.Body.String())
	}
	gid := int(decode(t, rec)["id"].(float64))
	rec = doReq(t, h, "PUT", "/api/groups/"+itoa(gid), map[string]interface{}{"name": "g2-renamed"}, token)
	if rec.Code != 200 {
		t.Fatalf("update group = %d, %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/groups", nil, token)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "g2-renamed") {
		t.Fatalf("list groups = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "DELETE", "/api/groups/"+itoa(gid), nil, token)
	if rec.Code != 200 {
		t.Fatalf("delete group = %d", rec.Code)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

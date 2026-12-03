package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/aliyun"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// fakeAliyun implements AliyunIface with canned region results for
// shape tests. Unused methods fail loudly instead of panicking.
type fakeAliyun struct {
	regions          []aliyun.Region
	regionsErr       error
	discover         map[string]interface{}
	discoverErr      error
	lastStopCharging bool
	stopErr          error
	replaceRes       map[string]interface{}
	replaceErr       error
}

func (f *fakeAliyun) RefreshAccount(ctx context.Context, a *db.Account) (map[string]interface{}, error) {
	return nil, fmt.Errorf("unused")
}

func (f *fakeAliyun) StartInstance(ctx context.Context, a *db.Account) error {
	return fmt.Errorf("unused")
}

func (f *fakeAliyun) StopInstance(ctx context.Context, a *db.Account, stopCharging bool) error {
	f.lastStopCharging = stopCharging
	return f.stopErr
}

func (f *fakeAliyun) RestartInstance(ctx context.Context, a *db.Account) error {
	return fmt.Errorf("unused")
}

func (f *fakeAliyun) ReplaceEIP(ctx context.Context, a *db.Account) (map[string]interface{}, error) {
	if f.replaceErr != nil {
		return nil, f.replaceErr
	}
	if f.replaceRes != nil {
		return f.replaceRes, nil
	}
	return nil, fmt.Errorf("unused")
}

func (f *fakeAliyun) ListRegions(ctx context.Context, site string) ([]aliyun.Region, error) {
	return f.regions, f.regionsErr
}

func (f *fakeAliyun) DiscoverRegions(ctx context.Context, accessKeyID, accessKeySecret, site string) (map[string]interface{}, error) {
	return f.discover, f.discoverErr
}

func (f *fakeAliyun) FindInstanceRegion(ctx context.Context, instanceID, accessKeyID, accessKeySecret, site string) (map[string]interface{}, error) {
	return nil, fmt.Errorf("unused")
}

func mustSetSettings(t *testing.T, values map[string]string) {
	t.Helper()
	if _, err := db.SetSettings(values); err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
}

func mustSetFlag(t *testing.T, key, value string) {
	t.Helper()
	if err := db.SetFlag(key, value); err != nil {
		t.Fatalf("SetFlag %s: %v", key, err)
	}
}

func authStatus(t *testing.T, h http.Handler) map[string]interface{} {
	t.Helper()
	rec := doReq(t, h, "GET", "/api/auth/status", nil, "")
	if rec.Code != 200 {
		t.Fatalf("auth/status = %d, %s", rec.Code, rec.Body.String())
	}
	return decode(t, rec)
}

func oauthMap(t *testing.T, m map[string]interface{}) map[string]interface{} {
	t.Helper()
	o, ok := m["oauth"].(map[string]interface{})
	if !ok {
		t.Fatalf("auth/status 缺 oauth 对象: %v", m)
	}
	return o
}

// TestAuthStatusShape: /api/auth/status 返回 Python auth_status 的
// 6 个字段（N1），且取值与 Python 语义一致。
func TestAuthStatusShape(t *testing.T) {
	s, h := testServer(t)

	// 未配置时：全部为“未设置”值，前端 checkAuth 应进 setup。
	// site_logo 例外：没上传 logo 时回退到内嵌的默认 logo
	// （logo/cdt-logo.svg），与 Python _display_logo_path 一致，
	// 所以 auth/status 直接就是 true。
	got := authStatus(t, h)
	if got["admin_configured"] != false {
		t.Fatalf("admin_configured = %v, 期望 false", got["admin_configured"])
	}
	if got["admin_name"] != "" {
		t.Fatalf("admin_name = %v, 期望空串", got["admin_name"])
	}
	if got["site_name"] != "CDT 面板" {
		t.Fatalf("site_name = %v, 期望 CDT 面板", got["site_name"])
	}
	if got["site_logo"] != true {
		t.Fatalf("site_logo = %v, 期望 true（默认 logo）", got["site_logo"])
	}
	if o := oauthMap(t, got); o["google"] != false || o["github"] != false {
		t.Fatalf("oauth = %v, 期望 google/github 均为 false", o)
	}
	if got["webauthn"] != false {
		t.Fatalf("webauthn = %v, 期望 false", got["webauthn"])
	}

	// site_name 与 OAuth：只配 Google（明文 secret）时仅 google 为 true。
	mustSetSettings(t, map[string]string{
		"site_name":                  "我的面板",
		"google_oauth_client_id":     "gid",
		"google_oauth_client_secret": "gsec",
	})
	got = authStatus(t, h)
	if got["site_name"] != "我的面板" {
		t.Fatalf("site_name = %v, 期望 我的面板", got["site_name"])
	}
	if o := oauthMap(t, got); o["google"] != true || o["github"] != false {
		t.Fatalf("oauth = %v, 期望 google=true github=false", o)
	}

	// 只有 client_id、没有 secret 时不算已配置。
	mustSetSettings(t, map[string]string{
		"google_oauth_client_id":     "",
		"google_oauth_client_secret": "",
		"github_oauth_client_id":     "hid",
		"github_oauth_client_secret": "",
	})
	if o := oauthMap(t, authStatus(t, h)); o["google"] != false || o["github"] != false {
		t.Fatalf("oauth = %v, 缺 secret 时应全为 false", o)
	}

	// Python 写的加密 secret（aesgcm$）同样能识别为已配置。
	enc, err := s.MasterKey.EncryptSecret("hsec")
	if err != nil {
		t.Fatalf("EncryptSecret: %v", err)
	}
	mustSetSettings(t, map[string]string{
		"github_oauth_client_id":     "hid",
		"github_oauth_client_secret": enc,
	})
	if o := oauthMap(t, authStatus(t, h)); o["github"] != true {
		t.Fatalf("oauth = %v, 加密 secret 也应算 github=true", o)
	}

	// 管理员名与密码：设 flag 后 admin_configured 为 true。
	mustSetFlag(t, "admin_name", "Lang")
	mustSetFlag(t, "admin_password_hash", "x")
	got = authStatus(t, h)
	if got["admin_configured"] != true {
		t.Fatalf("admin_configured = %v, 设密码后期望 true", got["admin_configured"])
	}
	if got["admin_name"] != "Lang" {
		t.Fatalf("admin_name = %v, 期望 Lang", got["admin_name"])
	}

	// 上传 logo 后 site_logo 为 true（与 GET /api/settings/logo 一致）。
	if err := os.WriteFile(filepath.Join(s.Config.DataDir, "logo.png"), []byte("x"), 0644); err != nil {
		t.Fatalf("写 logo: %v", err)
	}
	if got := authStatus(t, h); got["site_logo"] != true {
		t.Fatalf("site_logo = %v, 有 logo 文件时期望 true", got["site_logo"])
	}
}

// TestAuthStatusOAuthBound: 仅绑定 OAuth（无密码）也算已配置，与
// Python _any_oauth_bound 一致；分渠道键与旧版单键都算。
func TestAuthStatusOAuthBound(t *testing.T) {
	_, h := testServer(t)
	mustSetFlag(t, "admin_oauth_identity:github", "sub123")
	if got := authStatus(t, h); got["admin_configured"] != true {
		t.Fatalf("admin_configured = %v, 绑定 OAuth 后期望 true", got["admin_configured"])
	}

	_, h2 := testServer(t)
	mustSetFlag(t, "admin_oauth_identity", "google:sub456")
	if got := authStatus(t, h2); got["admin_configured"] != true {
		t.Fatalf("admin_configured = %v, 旧版单键绑定后期望 true", got["admin_configured"])
	}
}

// TestWebAuthnListBareArray: /api/auth/webauthn/list 返回裸数组（N5），
// 字段与 Python webauthn_list 一致；空时为 [] 而非 null。
func TestWebAuthnListBareArray(t *testing.T) {
	_, h := testServer(t)

	rec := doReq(t, h, "GET", "/api/auth/webauthn/list", nil, "")
	if rec.Code != 200 {
		t.Fatalf("webauthn/list = %d, %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "[]\n" {
		t.Fatalf("空凭证列表 body = %q, 期望 []", rec.Body.String())
	}

	if err := db.AddWebAuthnCredential("cred-1", "pub", 1, "internal", "指纹", 1700000000); err != nil {
		t.Fatalf("AddWebAuthnCredential: %v", err)
	}
	rec = doReq(t, h, "GET", "/api/auth/webauthn/list", nil, "")
	if rec.Code != 200 {
		t.Fatalf("webauthn/list = %d, %s", rec.Code, rec.Body.String())
	}
	var arr []map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
		t.Fatalf("webauthn/list 不是裸数组: %s: %v", rec.Body.String(), err)
	}
	if len(arr) != 1 {
		t.Fatalf("webauthn/list 长度 = %d, 期望 1", len(arr))
	}
	if arr[0]["credential_id"] != "cred-1" || arr[0]["label"] != "指纹" || arr[0]["created_at"] != float64(1700000000) {
		t.Fatalf("webauthn/list[0] = %v", arr[0])
	}

	// 有凭证后 auth/status 的 webauthn 也为 true（前端显示指纹按钮）。
	if got := authStatus(t, h); got["webauthn"] != true {
		t.Fatalf("webauthn = %v, 有凭证时期望 true", got["webauthn"])
	}
}

// TestAliyunRegionsShape: /api/aliyun/regions 返回对象数组（N4），
// 失败时 502 + fallback_regions。
func TestAliyunRegionsShape(t *testing.T) {
	s, h := testServer(t)
	fake := &fakeAliyun{regions: []aliyun.Region{
		{RegionID: "cn-hongkong", LocalName: "中国香港", Endpoint: "ecs.cn-hongkong.aliyuncs.com"},
		{RegionID: "cn-beijing", LocalName: "北京", Endpoint: "ecs.cn-beijing.aliyuncs.com"},
	}}
	s.Aliyun = fake

	rec := doReq(t, h, "POST", "/api/aliyun/regions", map[string]interface{}{"site": "global"}, "")
	if rec.Code != 200 {
		t.Fatalf("aliyun/regions = %d, %s", rec.Code, rec.Body.String())
	}
	got := decode(t, rec)
	if got["site"] != "global" {
		t.Fatalf("site = %v, 期望 global", got["site"])
	}
	regions, ok := got["regions"].([]interface{})
	if !ok || len(regions) != 2 {
		t.Fatalf("regions = %v, 期望 2 个对象", got["regions"])
	}
	r0, ok := regions[0].(map[string]interface{})
	if !ok || r0["region_id"] != "cn-hongkong" || r0["local_name"] != "中国香港" || r0["endpoint"] != "ecs.cn-hongkong.aliyuncs.com" {
		t.Fatalf("regions[0] = %v, 期望对象 {region_id, local_name, endpoint}", regions[0])
	}

	// nil 列表时返回 [] 而非 null。
	fake.regions = nil
	got = decode(t, doReq(t, h, "POST", "/api/aliyun/regions", map[string]interface{}{}, ""))
	if regions, ok := got["regions"].([]interface{}); !ok || len(regions) != 0 {
		t.Fatalf("regions = %v, 空时期望 []", got["regions"])
	}

	// 失败时 502 + detail + fallback_regions（内置对象数组）。
	fake.regionsErr = fmt.Errorf("boom")
	rec = doReq(t, h, "POST", "/api/aliyun/regions", map[string]interface{}{}, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("aliyun/regions 失败 = %d, 期望 502", rec.Code)
	}
	got = decode(t, rec)
	if got["detail"] == nil {
		t.Fatalf("502 body 缺 detail: %v", got)
	}
	fb, ok := got["fallback_regions"].([]interface{})
	if !ok || len(fb) != len(aliyun.BuiltinRegions) {
		t.Fatalf("fallback_regions = %v, 期望 %d 个内置对象", got["fallback_regions"], len(aliyun.BuiltinRegions))
	}
	fb0, ok := fb[0].(map[string]interface{})
	if !ok || fb0["region_id"] != "cn-hongkong" || fb0["local_name"] != "中国香港" || fb0["endpoint"] == "" {
		t.Fatalf("fallback_regions[0] = %v", fb[0])
	}
}

// TestAliyunDiscoverRegionsShape: /api/aliyun/discover-regions 的
// owned/all 均为对象数组（N4），owned 带 owned:true；失败时 502 +
// fallback_regions。
func TestAliyunDiscoverRegionsShape(t *testing.T) {
	s, h := testServer(t)
	s.Aliyun = &fakeAliyun{discover: map[string]interface{}{
		"owned": []map[string]interface{}{
			{"region_id": "cn-hongkong", "local_name": "中国香港", "endpoint": "ecs.cn-hongkong.aliyuncs.com", "owned": true},
		},
		"all": []aliyun.Region{
			{RegionID: "cn-hongkong", LocalName: "中国香港", Endpoint: "ecs.cn-hongkong.aliyuncs.com"},
			{RegionID: "cn-beijing", LocalName: "北京", Endpoint: "ecs.cn-beijing.aliyuncs.com"},
		},
		"source": "aliyun",
	}}

	rec := doReq(t, h, "POST", "/api/aliyun/discover-regions", map[string]interface{}{"site": "global"}, "")
	if rec.Code != 200 {
		t.Fatalf("discover-regions = %d, %s", rec.Code, rec.Body.String())
	}
	got := decode(t, rec)
	owned, ok := got["owned"].([]interface{})
	if !ok || len(owned) != 1 {
		t.Fatalf("owned = %v, 期望 1 个对象", got["owned"])
	}
	o0, ok := owned[0].(map[string]interface{})
	if !ok || o0["region_id"] != "cn-hongkong" || o0["owned"] != true || o0["local_name"] != "中国香港" {
		t.Fatalf("owned[0] = %v, 期望带 owned:true 的对象", owned[0])
	}
	all, ok := got["all"].([]interface{})
	if !ok || len(all) != 2 {
		t.Fatalf("all = %v, 期望 2 个对象", got["all"])
	}
	a0, ok := all[0].(map[string]interface{})
	if !ok || a0["region_id"] != "cn-hongkong" || a0["local_name"] != "中国香港" || a0["endpoint"] == "" {
		t.Fatalf("all[0] = %v, 期望对象 {region_id, local_name, endpoint}", all[0])
	}

	s.Aliyun = &fakeAliyun{discoverErr: fmt.Errorf("boom")}
	rec = doReq(t, h, "POST", "/api/aliyun/discover-regions", map[string]interface{}{}, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("discover-regions 失败 = %d, 期望 502", rec.Code)
	}
	got = decode(t, rec)
	if got["detail"] == nil {
		t.Fatalf("502 body 缺 detail: %v", got)
	}
	if fb, ok := got["fallback_regions"].([]interface{}); !ok || len(fb) != len(aliyun.BuiltinRegions) {
		t.Fatalf("fallback_regions = %v, 期望 %d 个内置对象", got["fallback_regions"], len(aliyun.BuiltinRegions))
	}
}

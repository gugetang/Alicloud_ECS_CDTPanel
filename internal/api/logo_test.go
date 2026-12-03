package api

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestDefaultLogoMatchesRepoLogo guards the embed copy against drift:
// internal/api/assets/default-logo.svg must stay byte-identical to the
// canonical repo logo/cdt-logo.svg.
func TestDefaultLogoMatchesRepoLogo(t *testing.T) {
	repoLogo, err := os.ReadFile(filepath.Join("..", "..", "logo", "cdt-logo.svg"))
	if err != nil {
		t.Fatalf("读仓库 logo: %v", err)
	}
	if !bytes.Equal(defaultLogoSVG, repoLogo) {
		t.Fatalf("内嵌默认 logo 与 logo/cdt-logo.svg 不一致（%d vs %d 字节），请同步拷贝",
			len(defaultLogoSVG), len(repoLogo))
	}
	if len(defaultLogoSVG) == 0 {
		t.Fatal("内嵌默认 logo 为空")
	}
}

func uploadLogo(t *testing.T, h http.Handler, token, filename string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("logo", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("写 multipart: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart: %v", err)
	}
	req := httptest.NewRequest("POST", "/api/settings/logo", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func getSettingsAdmin(t *testing.T, h http.Handler, token string) map[string]interface{} {
	t.Helper()
	rec := doReq(t, h, "GET", "/api/settings", nil, token)
	if rec.Code != 200 {
		t.Fatalf("GET /api/settings = %d, %s", rec.Code, rec.Body.String())
	}
	return decode(t, rec)
}

// TestDefaultLogoServed: no uploaded logo -> GET /api/settings/logo
// returns the embedded default logo (200, image/svg+xml) instead of
// 404, auth/status site_logo is true, and admin settings reports
// site_logo_default=true (delete button stays hidden: it only looks
// at the uploaded site_logo). After uploading a custom logo the
// uploaded file wins; after deleting it the default returns.
func TestDefaultLogoServed(t *testing.T) {
	_, h := testServer(t)

	// 未上传：默认 logo。
	rec := doReq(t, h, "GET", "/api/settings/logo", nil, "")
	if rec.Code != 200 {
		t.Fatalf("未上传时 GET logo = %d, 期望 200（默认 logo）", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("默认 logo Content-Type = %q, 期望 image/svg+xml", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), defaultLogoSVG) {
		t.Fatal("未上传时 GET logo 返回的不是内嵌默认 logo")
	}
	if got := authStatus(t, h); got["site_logo"] != true {
		t.Fatalf("未上传时 auth/status site_logo = %v, 期望 true", got["site_logo"])
	}

	// 管理员设置：site_logo 为空（未上传，删除按钮隐藏），
	// site_logo_default 为 true（有默认 logo 可显示）。
	rec = doReq(t, h, "POST", "/api/auth/setup", map[string]string{"password": "secret123"}, "")
	token := decode(t, rec)["token"].(string)
	st := getSettingsAdmin(t, h, token)
	if st["site_logo"] != "" {
		t.Fatalf("未上传时 settings site_logo = %v, 期望空串", st["site_logo"])
	}
	if st["site_logo_default"] != true {
		t.Fatalf("未上传时 settings site_logo_default = %v, 期望 true", st["site_logo_default"])
	}

	// 上传自定义 logo：上传的优先。
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 'c', 'u', 's', 't', 'o', 'm'}
	rec = uploadLogo(t, h, token, "my.png", png)
	if rec.Code != 200 {
		t.Fatalf("上传 logo = %d, %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/settings/logo", nil, "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("上传后 GET logo = %d %q, 期望 200 image/png", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !bytes.Equal(rec.Body.Bytes(), png) {
		t.Fatal("上传后 GET logo 返回的不是上传的文件")
	}
	st = getSettingsAdmin(t, h, token)
	if st["site_logo"] != "logo.png" {
		t.Fatalf("上传后 settings site_logo = %v, 期望 logo.png", st["site_logo"])
	}
	if st["site_logo_default"] != false {
		t.Fatalf("上传后 settings site_logo_default = %v, 期望 false", st["site_logo_default"])
	}
	if got := authStatus(t, h); got["site_logo"] != true {
		t.Fatalf("上传后 auth/status site_logo = %v, 期望 true", got["site_logo"])
	}

	// 删除上传的 logo：回落到默认 logo。
	rec = doReq(t, h, "DELETE", "/api/settings/logo", nil, token)
	if rec.Code != 200 {
		t.Fatalf("删除 logo = %d, %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/settings/logo", nil, "")
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), defaultLogoSVG) {
		t.Fatalf("删除后 GET logo = %d, 期望 200 且为默认 logo", rec.Code)
	}
	if st := getSettingsAdmin(t, h, token); st["site_logo_default"] != true {
		t.Fatalf("删除后 settings site_logo_default = %v, 期望 true", st["site_logo_default"])
	}
}

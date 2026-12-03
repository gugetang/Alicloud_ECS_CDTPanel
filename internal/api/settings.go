package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// secretSettings are desensitized on GET and never overwritten with the
// "********" placeholder on PUT.
var secretSettings = map[string]bool{
	"cloudflare_token":           true,
	"telegram_token":             true,
	"google_oauth_client_secret": true,
	"github_oauth_client_secret": true,
	"email_password":             true,
	"webdav_password":            true,
}

const secretPlaceholder = "********"

// desensitizeSettings masks secret values that are set, and never
// exposes password hashes at all.
func desensitizeSettings(st map[string]string) map[string]string {
	out := make(map[string]string, len(st)+1)
	for k, v := range st {
		if k == "admin_password_hash" || k == "password_hash" || k == "admin_password" {
			continue
		}
		if secretSettings[k] && v != "" {
			out[k] = secretPlaceholder
		} else {
			out[k] = v
		}
	}
	out["has_admin_password"] = strconv.FormatBool(adminPasswordHash(st) != "")
	return out
}

// stringifySetting converts a JSON value to its stored string form.
// JSON null becomes "" (never the literal "None").
func stringifySetting(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "1"
		}
		return "0"
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	// Python GET /api/settings also carries master_key {status, detail}
	// (N9); the Go booleans are not part of the Python shape.
	out := make(map[string]interface{}, len(st)+2)
	for k, v := range desensitizeSettings(st) {
		out[k] = v
	}
	mk := map[string]string{"status": "ok", "detail": ""}
	if s.MasterKey != nil {
		mk = s.MasterKey.Status()
	}
	out["master_key"] = mk
	out["site_logo_default"] = s.siteLogoDefault()
	writeOK(w, out)
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	raw, err := decodeMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	// H1: validate fixed_switch_time; empty / null is legal.
	if v, ok := raw["fixed_switch_time"]; ok {
		nv, err := db.NormFixedSwitchTime(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		raw["fixed_switch_time"] = nv
	}
	values := make(map[string]string, len(raw))
	for k, v := range raw {
		if k == "admin_password_hash" || k == "password_hash" {
			continue // passwords are never set through settings
		}
		if secretSettings[k] {
			if str, _ := v.(string); str == secretPlaceholder {
				continue // placeholder means "keep the stored secret"
			}
		}
		values[k] = stringifySetting(v)
	}
	if _, err := db.SetSettings(values); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存设置失败")
		return
	}
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	writeOK(w, desensitizeSettings(st))
}

// ---- logo ----

var logoExts = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
	".ico": "image/x-icon",
}

const maxLogoBytes = 2 << 20 // 2 MB

func (s *Server) logoPathFor(ext string) string {
	return filepath.Join(s.Config.DataDir, "logo"+ext)
}

// logoFile returns the stored logo path, if any. The path is built only
// from the allowlisted extension / stored basename, so no traversal
// from user input can reach outside the data dir.
func (s *Server) logoFile() (string, string) {
	st, err := s.settingsMap()
	if err == nil {
		if name := strings.TrimSpace(st["site_logo"]); name != "" {
			base := filepath.Base(name)
			ext := strings.ToLower(filepath.Ext(base))
			if base == "logo"+ext {
				if ct, ok := logoExts[ext]; ok {
					p := s.logoPathFor(ext)
					if _, err := os.Stat(p); err == nil {
						return p, ct
					}
				}
			}
		}
	}
	for ext, ct := range logoExts {
		p := s.logoPathFor(ext)
		if _, err := os.Stat(p); err == nil {
			return p, ct
		}
	}
	return "", ""
}

func (s *Server) handleGetLogo(w http.ResponseWriter, r *http.Request) {
	if p, ct := s.logoFile(); p != "" {
		w.Header().Set("Content-Type", ct)
		http.ServeFile(w, r, p)
		return
	}
	// No uploaded logo: fall back to the embedded default logo
	// (Python: DEFAULT_LOGO logo/cdt-logo.svg) instead of 404, so a
	// fresh deployment shows a logo without an upload.
	if len(defaultLogoSVG) > 0 {
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write(defaultLogoSVG)
		return
	}
	writeErr(w, http.StatusNotFound, "未设置 Logo")
}

// siteLogoDefault mirrors Python get_settings: true only when no logo
// was uploaded but the embedded default logo exists. The frontend
// uses it to decide whether to show the default logo; the delete
// button only looks at the uploaded site_logo setting.
func (s *Server) siteLogoDefault() bool {
	if p, _ := s.logoFile(); p != "" {
		return false
	}
	return len(defaultLogoSVG) > 0
}

func (s *Server) handleUploadLogo(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(maxLogoBytes + (1 << 20)); err != nil {
		writeErr(w, http.StatusBadRequest, "上传解析失败")
		return
	}
	f, hdr, err := r.FormFile("logo")
	if err != nil {
		f, hdr, err = r.FormFile("file")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "缺少 logo 文件")
			return
		}
	}
	defer f.Close()
	if hdr.Size > maxLogoBytes {
		writeErr(w, http.StatusBadRequest, "Logo 不超过 2MB")
		return
	}
	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	ct, ok := logoExts[ext]
	if !ok {
		writeErr(w, http.StatusBadRequest, "仅支持 png/jpg/jpeg/gif/webp/svg/ico")
		return
	}
	if err := os.MkdirAll(s.Config.DataDir, 0755); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存 Logo 失败")
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLogoBytes+1))
	if err != nil || int64(len(data)) > maxLogoBytes {
		writeErr(w, http.StatusBadRequest, "Logo 不超过 2MB")
		return
	}
	// Remove other logo variants first so only one logo exists.
	for e := range logoExts {
		_ = os.Remove(s.logoPathFor(e))
	}
	p := s.logoPathFor(ext)
	if err := os.WriteFile(p, data, 0644); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存 Logo 失败")
		return
	}
	_, _ = db.SetSettings(map[string]string{"site_logo": "logo" + ext})
	writeOK(w, map[string]interface{}{"ok": true, "site_logo": "logo" + ext, "content_type": ct})
}

func (s *Server) handleDeleteLogo(w http.ResponseWriter, r *http.Request) {
	for ext := range logoExts {
		_ = os.Remove(s.logoPathFor(ext))
	}
	_, _ = db.SetSettings(map[string]string{"site_logo": ""})
	writeOK(w, map[string]interface{}{"ok": true})
}

// ---- timezones / status ----

// timezones is the fixed 15-zone list served by GET /api/timezones.
var timezones = []map[string]string{
	{"id": "Asia/Shanghai", "label": "Asia/Shanghai (UTC+08:00)"},
	{"id": "Asia/Hong_Kong", "label": "Asia/Hong_Kong (UTC+08:00)"},
	{"id": "Asia/Taipei", "label": "Asia/Taipei (UTC+08:00)"},
	{"id": "Asia/Tokyo", "label": "Asia/Tokyo (UTC+09:00)"},
	{"id": "Asia/Seoul", "label": "Asia/Seoul (UTC+09:00)"},
	{"id": "Asia/Singapore", "label": "Asia/Singapore (UTC+08:00)"},
	{"id": "UTC", "label": "UTC (UTC+00:00)"},
	{"id": "Europe/London", "label": "Europe/London (UTC+00:00/+01:00)"},
	{"id": "Europe/Berlin", "label": "Europe/Berlin (UTC+01:00/+02:00)"},
	{"id": "Europe/Paris", "label": "Europe/Paris (UTC+01:00/+02:00)"},
	{"id": "America/New_York", "label": "America/New_York (UTC-05:00/-04:00)"},
	{"id": "America/Chicago", "label": "America/Chicago (UTC-06:00/-05:00)"},
	{"id": "America/Denver", "label": "America/Denver (UTC-07:00/-06:00)"},
	{"id": "America/Los_Angeles", "label": "America/Los_Angeles (UTC-08:00/-07:00)"},
	{"id": "Australia/Sydney", "label": "Australia/Sydney (UTC+10:00/+11:00)"},
}

func (s *Server) handleTimezones(w http.ResponseWriter, r *http.Request) {
	writeOK(w, map[string]interface{}{"timezones": timezones})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	payload, err := s.buildStatusPayload()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取状态失败")
		return
	}
	writeOK(w, payload)
}

func (s *Server) handlePublicStatus(w http.ResponseWriter, r *http.Request) {
	payload, err := s.narrowPublicPayload()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取状态失败")
		return
	}
	writeOK(w, payload)
}

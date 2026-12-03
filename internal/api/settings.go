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

// oauthBound mirrors Python _oauth_bound without mutating: bound when
// the per-provider flag is set, or when the legacy single flag carries
// this provider's "provider:sub" prefix (migration itself happens on
// the OAuth callback path, H-C3).
func oauthBound(provider string) bool {
	if db.GetFlag("admin_oauth_identity:"+provider) != "" {
		return true
	}
	if legacy := db.GetFlag("admin_oauth_identity"); strings.HasPrefix(legacy, provider+":") && len(legacy) > len(provider)+1 {
		return true
	}
	return false
}

// settingsView builds the GET/PUT /api/settings response: desensitized
// settings plus the *_configured/*_bound booleans the settings page
// reads (H-A5, Python app/api.py get_settings) and master_key.
func (s *Server) settingsView(st map[string]string) map[string]interface{} {
	out := make(map[string]interface{}, len(st)+10)
	for k, v := range desensitizeSettings(st) {
		out[k] = v
	}
	out["cloudflare_configured"] = strings.TrimSpace(st["cloudflare_token"]) != ""
	out["email_configured"] = strings.TrimSpace(st["email_password"]) != ""
	out["telegram_configured"] = strings.TrimSpace(st["telegram_token"]) != ""
	// webdav_configured: the backup dialog's password mask reads this
	// (the Python-era frontend reads it too, but neither backend
	// returned it, so the mask never showed).
	out["webdav_configured"] = strings.TrimSpace(st["webdav_url"]) != ""
	out["google_oauth_configured"] = s.oauthConfigured(st, "google")
	out["github_oauth_configured"] = s.oauthConfigured(st, "github")
	out["google_oauth_bound"] = oauthBound("google")
	out["github_oauth_bound"] = oauthBound("github")
	mk := map[string]string{"status": "ok", "detail": ""}
	if s.MasterKey != nil {
		mk = s.MasterKey.Status()
	}
	out["master_key"] = mk
	out["site_logo_default"] = s.siteLogoDefault()
	return out
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	writeOK(w, s.settingsView(st))
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	raw, err := decodeMap(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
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
	// Auto-backup time (new feature): HH:MM, empty means the 02:00 default.
	if v, ok := raw["auto_backup_time"]; ok {
		nv, err := db.NormFixedSwitchTime(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "auto_backup_time 非法，需为 HH:MM")
			return
		}
		if nv == "" {
			nv = "02:00"
		}
		raw["auto_backup_time"] = nv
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
	writeOK(w, s.settingsView(st))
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
// Shape mirrors Python app/api.py TIMEZONES + list_timezones:
// {"current": <configured tz or Asia/Shanghai>, "timezones":
// [{"value", "label": Chinese}]} — the frontend renders
// <option value={tz.value}> so "id" would leave every value undefined.
var timezones = []map[string]string{
	{"value": "Asia/Shanghai", "label": "上海 Asia/Shanghai"},
	{"value": "Asia/Hong_Kong", "label": "香港 Asia/Hong_Kong"},
	{"value": "Asia/Taipei", "label": "台北 Asia/Taipei"},
	{"value": "Asia/Singapore", "label": "新加坡 Asia/Singapore"},
	{"value": "Asia/Tokyo", "label": "东京 Asia/Tokyo"},
	{"value": "Asia/Seoul", "label": "首尔 Asia/Seoul"},
	{"value": "UTC", "label": "UTC 协调世界时"},
	{"value": "Europe/London", "label": "伦敦 Europe/London"},
	{"value": "Europe/Berlin", "label": "柏林 Europe/Berlin"},
	{"value": "Europe/Paris", "label": "巴黎 Europe/Paris"},
	{"value": "America/New_York", "label": "纽约 America/New_York"},
	{"value": "America/Chicago", "label": "芝加哥 America/Chicago"},
	{"value": "America/Denver", "label": "丹佛 America/Denver"},
	{"value": "America/Los_Angeles", "label": "洛杉矶 America/Los_Angeles"},
	{"value": "Australia/Sydney", "label": "悉尼 Australia/Sydney"},
}

func (s *Server) handleTimezones(w http.ResponseWriter, r *http.Request) {
	current := "Asia/Shanghai"
	if st, err := s.settingsMap(); err == nil {
		if tz := strings.TrimSpace(st["timezone"]); tz != "" {
			current = tz
		}
	}
	writeOK(w, map[string]interface{}{"current": current, "timezones": timezones})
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

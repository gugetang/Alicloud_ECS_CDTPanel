package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeOK(w, map[string]string{"status": "ok", "version": config.Version})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	providers := []string{}
	if s.OAuth != nil {
		providers = s.OAuth.BoundProviders()
	}
	creds, _ := db.ListWebAuthnCredentials()
	writeOK(w, map[string]interface{}{
		"logged_in":       s.isAuthenticated(r),
		"has_password":    adminPasswordHash(st) != "",
		"has_oauth":       s.hasOAuthBinding(st),
		"oauth_providers": providers,
		"webauthn_count":  len(creds),
		"is_setup":        adminPasswordHash(st) != "" || s.hasOAuthBinding(st),
	})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password  string `json:"password"`
		AdminName string `json:"admin_name"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	if len(body.Password) < 6 {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	if len(body.AdminName) > 64 {
		writeErr(w, http.StatusBadRequest, "管理员名过长")
		return
	}
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	if adminPasswordHash(st) != "" {
		writeErr(w, http.StatusBadRequest, "管理员密码已设置")
		return
	}
	hash, err := security.HashPassword(body.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "设置密码失败")
		return
	}
	// Python stores the admin hash/name in flags, not settings.
	if err := db.SetFlag("admin_password_hash", hash); err != nil {
		writeErr(w, http.StatusInternalServerError, "设置密码失败")
		return
	}
	if body.AdminName != "" {
		if err := db.SetFlag("admin_name", body.AdminName); err != nil {
			writeErr(w, http.StatusInternalServerError, "设置密码失败")
			return
		}
	}
	tok := security.NewSession()
	setSessionCookie(w, tok)
	writeOK(w, map[string]interface{}{"ok": true, "token": tok})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if security.LoginLocked(ip) {
		writeErr(w, http.StatusTooManyRequests, "登录失败次数过多，请 15 分钟后再试")
		return
	}
	var body struct {
		Username  string `json:"username"`
		AdminName string `json:"admin_name"`
		Password  string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	hash := adminPasswordHash(st)
	fail := func() {
		if security.RecordLoginFail(ip) {
			writeErr(w, http.StatusTooManyRequests, "登录失败次数过多，请 15 分钟后再试")
			return
		}
		writeErr(w, http.StatusUnauthorized, "密码错误")
	}
	if hash == "" {
		// No admin password set: login is meaningless; treat as open.
		// Still require a session token to be issued for consistency.
		tok := security.NewSession()
		setSessionCookie(w, tok)
		writeOK(w, map[string]interface{}{"ok": true, "token": tok})
		return
	}
	if !security.VerifyPassword(body.Password, hash) {
		fail()
		return
	}
	// If an admin name is set, the username must match it.
	if name := adminName(); name != "" {
		given := body.Username
		if given == "" {
			given = body.AdminName
		}
		if given != "" && given != name {
			fail()
			return
		}
	}
	security.ClearLoginFails(ip)
	tok := security.NewSession()
	setSessionCookie(w, tok)
	writeOK(w, map[string]interface{}{"ok": true, "token": tok})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if tok := s.sessionToken(r); tok != "" {
		security.RevokeSession(tok)
	}
	clearSessionCookie(w)
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
		// Tolerate alternate field names (Python uses current_password).
		Old     string `json:"oldPassword"`
		New     string `json:"newPassword"`
		Current string `json:"current_password"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	if body.OldPassword == "" {
		body.OldPassword = body.Old
	}
	if body.OldPassword == "" {
		body.OldPassword = body.Current
	}
	if body.NewPassword == "" {
		body.NewPassword = body.New
	}
	if len(body.NewPassword) < 6 {
		writeErr(w, http.StatusBadRequest, "新密码至少 6 位")
		return
	}
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	hash := adminPasswordHash(st)
	if hash != "" && !security.VerifyPassword(body.OldPassword, hash) {
		writeErr(w, http.StatusUnauthorized, "原密码错误")
		return
	}
	newHash, err := security.HashPassword(body.NewPassword)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "修改密码失败")
		return
	}
	if err := db.SetFlag("admin_password_hash", newHash); err != nil {
		writeErr(w, http.StatusInternalServerError, "修改密码失败")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

// ---- OAuth ----

func (s *Server) handleOAuthLogin(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil {
		notImplemented(w)
		return
	}
	provider := chi.URLParam(r, "provider")
	url, err := s.OAuth.LoginURL(provider, r.URL.Query().Get("state"))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "获取 OAuth 授权地址失败")
		return
	}
	http.Redirect(w, r, url, http.StatusFound)
}

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil {
		notImplemented(w)
		return
	}
	provider := chi.URLParam(r, "provider")
	if _, err := s.OAuth.HandleCallback(r.Context(), provider,
		r.URL.Query().Get("code"), r.URL.Query().Get("state")); err != nil {
		writeErr(w, http.StatusBadGateway, "OAuth 回调失败")
		return
	}
	tok := security.NewSession()
	setSessionCookie(w, tok)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) handleOAuthUnbind(w http.ResponseWriter, r *http.Request) {
	if s.OAuth == nil {
		notImplemented(w)
		return
	}
	if err := s.OAuth.Unbind(chi.URLParam(r, "provider")); err != nil {
		writeErr(w, http.StatusBadGateway, "解绑失败")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

// ---- WebAuthn ----
// begin/finish are 501 stubs: they need a go-webauthn integration
// (challenge store + credential verification) that is not wired up yet.
// List/delete work against the stored credentials table.

func (s *Server) handleWebAuthnAuthenticateBegin(w http.ResponseWriter, r *http.Request) {
	notImplemented(w)
}

func (s *Server) handleWebAuthnAuthenticateFinish(w http.ResponseWriter, r *http.Request) {
	notImplemented(w)
}

func (s *Server) handleWebAuthnRegisterBegin(w http.ResponseWriter, r *http.Request) {
	notImplemented(w)
}

func (s *Server) handleWebAuthnRegisterFinish(w http.ResponseWriter, r *http.Request) {
	notImplemented(w)
}

func (s *Server) handleWebAuthnList(w http.ResponseWriter, r *http.Request) {
	creds, err := db.ListWebAuthnCredentials()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取凭证失败")
		return
	}
	out := make([]map[string]interface{}, 0, len(creds))
	for _, c := range creds {
		out = append(out, map[string]interface{}{
			"credential_id": c.CredentialID,
			"label":         c.Label,
			"transports":    c.Transports,
			"sign_count":    c.SignCount,
			"created_at":    c.CreatedAt,
		})
	}
	writeOK(w, map[string]interface{}{"credentials": out})
}

func (s *Server) handleWebAuthnDelete(w http.ResponseWriter, r *http.Request) {
	credID := chi.URLParam(r, "credential_id")
	if credID == "" {
		writeErr(w, http.StatusBadRequest, "缺少 credential_id")
		return
	}
	creds, err := db.ListWebAuthnCredentials()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取凭证失败")
		return
	}
	found := false
	for _, c := range creds {
		if c.CredentialID == credID {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "凭证不存在")
		return
	}
	if err := db.DeleteWebAuthnCredential(credID); err != nil {
		writeErr(w, http.StatusInternalServerError, "删除凭证失败")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

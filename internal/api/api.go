// Package api ports Python app/api.py (70 routes) to Go HTTP handlers
// on github.com/go-chi/chi/v5.
//
// Auth rule (_admin_required): every route except the public ones
// listed in Router requires a session — Cookie "cdt_session" or
// "Authorization: Bearer <token>" validated by security.CheckSession.
// If no admin password is set and no OAuth provider is bound, the
// panel is in open (un-setup) mode and auth is skipped.
//
// Dependencies that live in other packages (scheduler, Aliyun,
// notifier, backup, updater, OAuth, WebDAV, bot) are injected as
// small interfaces on Server. When one is nil the handler answers
// 501 {"error":"Go 版尚未实现该功能"} instead of panicking.
// WebAuthn begin/finish are 501 stubs: they need a go-webauthn
// integration that is not wired up yet.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/aliyun"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

// NotImplemented is the 501 body for not-yet-wired dependencies.
const NotImplemented = "Go 版尚未实现该功能"

// ---- injectable dependencies (small interfaces, real implementations
// live in other packages and are wired in main) ----

// SchedulerIface is the subset of the scheduler the API needs.
type SchedulerIface interface {
	RunOnce(ctx context.Context, dryRun bool) (map[string]interface{}, error)
	RefreshCloudStatus(ctx context.Context) (map[string]interface{}, error)
	Pause(ctx context.Context, paused bool) error
	Wake(ctx context.Context) error
}

// AliyunIface is the subset of the Aliyun client the API needs.
type AliyunIface interface {
	RefreshAccount(ctx context.Context, a *db.Account) (map[string]interface{}, error)
	StartInstance(ctx context.Context, a *db.Account) error
	StopInstance(ctx context.Context, a *db.Account) error
	RestartInstance(ctx context.Context, a *db.Account) error
	ReplaceEIP(ctx context.Context, a *db.Account) (map[string]interface{}, error)
	ListRegions(ctx context.Context, site string) ([]aliyun.Region, error)
	DiscoverRegions(ctx context.Context, accessKeyID, accessKeySecret, site string) (map[string]interface{}, error)
	FindInstanceRegion(ctx context.Context, instanceID, accessKeyID, accessKeySecret, site string) (map[string]interface{}, error)
}

// NotifierIface is the subset of the notifier the API needs.
type NotifierIface interface {
	Test(ctx context.Context) error
	CheckTelegram(ctx context.Context) (map[string]interface{}, error)
	DailyPreview(ctx context.Context) (string, error)
	TestDaily(ctx context.Context) error
	SendDaily(ctx context.Context) error
}

// BackupIface is the subset of the backup service the API needs.
// When nil, export/restore are handled locally in backup.go.
type BackupIface interface {
	Export(ctx context.Context) ([]byte, error)
	Restore(ctx context.Context, data []byte) (map[string]interface{}, error)
}

// UpdaterIface is the subset of the updater the API needs.
type UpdaterIface interface {
	Status(ctx context.Context) (map[string]interface{}, error)
	Check(ctx context.Context) (map[string]interface{}, error)
	Run(ctx context.Context) (map[string]interface{}, error)
}

// OAuthIface is the subset of the OAuth service the API needs.
type OAuthIface interface {
	LoginURL(provider, state string) (string, error)
	HandleCallback(ctx context.Context, provider, code, state string) (string, error)
	HasBinding(provider string) bool
	BoundProviders() []string
	Unbind(provider string) error
}

// WebDAVClient is the subset of the WebDAV client the API needs.
type WebDAVClient interface {
	Status(ctx context.Context) (map[string]interface{}, error)
	Test(ctx context.Context) (map[string]interface{}, error)
	Upload(ctx context.Context, filename string, data []byte) error
	Download(ctx context.Context, filename string) ([]byte, error)
}

// BotIface is the subset of the Telegram bot the API needs.
type BotIface interface {
	IsConfigured() bool
	SendMessage(ctx context.Context, text string) error
}

// Server holds the API's dependencies.
type Server struct {
	Config    *config.Config
	MasterKey *security.MasterKey

	Scheduler SchedulerIface
	Aliyun    AliyunIface
	Notifier  NotifierIface
	Backup    BackupIface
	Updater   UpdaterIface
	OAuth     OAuthIface
	WebDAV    WebDAVClient
	Bot       BotIface
}

// New builds a Server. cfg and mk may be nil only in tests that do not
// touch settings/logo/master-key paths; production passes real ones.
func New(cfg *config.Config, mk *security.MasterKey) *Server {
	if cfg == nil {
		cfg = config.Load()
	}
	if mk == nil {
		mk = security.NewMasterKey(cfg.MasterKeyPath)
	}
	return &Server{Config: cfg, MasterKey: mk}
}

// Router registers all 70 routes and returns the handler.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)

	// ---- public ----
	r.Get("/api/health", s.handleHealth)
	r.Get("/api/auth/status", s.handleAuthStatus)
	r.Post("/api/auth/setup", s.handleSetup)
	r.Post("/api/auth/login", s.handleLogin)
	r.Post("/api/auth/logout", s.handleLogout)
	r.Get("/api/auth/oauth/{provider}/login", s.handleOAuthLogin)
	r.Get("/api/auth/oauth/{provider}/callback", s.handleOAuthCallback)
	r.Post("/api/auth/webauthn/authenticate/begin", s.handleWebAuthnAuthenticateBegin)
	r.Post("/api/auth/webauthn/authenticate/finish", s.handleWebAuthnAuthenticateFinish)
	r.Get("/api/public/status", s.handlePublicStatus)
	r.Get("/api/settings/logo", s.handleGetLogo)

	// ---- authenticated ----
	r.Group(func(r chi.Router) {
		r.Use(s.requireAuth)
		r.Post("/api/auth/change-password", s.handleChangePassword)
		r.Post("/api/auth/oauth/{provider}/unbind", s.handleOAuthUnbind)
		r.Post("/api/auth/webauthn/register/begin", s.handleWebAuthnRegisterBegin)
		r.Post("/api/auth/webauthn/register/finish", s.handleWebAuthnRegisterFinish)
		r.Get("/api/auth/webauthn/list", s.handleWebAuthnList)
		r.Delete("/api/auth/webauthn/{credential_id}", s.handleWebAuthnDelete)

		r.Get("/api/groups", s.handleListGroups)
		r.Post("/api/groups", s.handleCreateGroup)
		r.Put("/api/groups/{gid}", s.handleUpdateGroup)
		r.Delete("/api/groups/{gid}", s.handleDeleteGroup)
		r.Post("/api/groups/reorder", s.handleReorderGroups)
		r.Post("/api/groups/{gid}/bind-domain", s.handleBindDomain)

		r.Get("/api/status", s.handleStatus)

		r.Get("/api/accounts", s.handleListAccounts)
		r.Post("/api/accounts", s.handleCreateAccount)
		r.Put("/api/accounts/{aid}", s.handleUpdateAccount)
		r.Delete("/api/accounts/{aid}", s.handleDeleteAccount)
		r.Post("/api/accounts/reorder", s.handleReorderAccounts)
		r.Post("/api/accounts/{aid}/refresh", s.handleRefreshAccount)
		r.Post("/api/accounts/{aid}/start", s.handleStartAccount)
		r.Post("/api/accounts/{aid}/restart", s.handleRestartAccount)
		r.Post("/api/accounts/{aid}/stop", s.handleStopAccount)
		r.Post("/api/accounts/{aid}/threshold-action-override", s.handleThresholdOverride)
		r.Post("/api/accounts/{aid}/replace-eip", s.handleReplaceEIP)

		r.Get("/api/domains", s.handleListDomains)
		r.Post("/api/domains", s.handleCreateDomain)
		r.Put("/api/domains/{did}", s.handleUpdateDomain)
		r.Delete("/api/domains/{did}", s.handleDeleteDomain)
		r.Post("/api/domains/reorder", s.handleReorderDomains)

		r.Get("/api/timezones", s.handleTimezones)

		r.Get("/api/settings", s.handleGetSettings)
		r.Put("/api/settings", s.handlePutSettings)
		r.Post("/api/settings/logo", s.handleUploadLogo)
		r.Delete("/api/settings/logo", s.handleDeleteLogo)

		r.Get("/api/notify", s.handleNotifyStatus)
		r.Post("/api/notify/test", s.handleNotifyTest)
		r.Get("/api/notify/telegram-check", s.handleTelegramCheck)
		r.Get("/api/notify/daily-preview", s.handleDailyPreview)
		r.Post("/api/notify/test-daily", s.handleTestDaily)
		r.Post("/api/notify/send-daily", s.handleSendDaily)

		r.Get("/api/backup/export", s.handleBackupExport)
		r.Post("/api/backup/restore", s.handleBackupRestore)
		r.Get("/api/backup/webdav/status", s.handleWebDAVStatus)
		r.Post("/api/backup/webdav/test", s.handleWebDAVTest)
		r.Post("/api/backup/webdav/upload", s.handleWebDAVUpload)
		r.Post("/api/backup/webdav/download", s.handleWebDAVDownload)

		r.Post("/api/schedule/run", s.handleScheduleRun)
		r.Post("/api/schedule/dry-run", s.handleScheduleDryRun)
		r.Post("/api/schedule/pause", s.handleSchedulePause)

		r.Post("/api/maintenance/cleanup", s.handleCleanup)

		r.Get("/api/update/status", s.handleUpdateStatus)
		r.Post("/api/update/check", s.handleUpdateCheck)
		r.Post("/api/update/run", s.handleUpdateRun)

		r.Get("/api/logs", s.handleLogs)

		r.Post("/api/cloud/status", s.handleCloudStatus)

		r.Post("/api/aliyun/regions", s.handleAliyunRegions)
		r.Post("/api/aliyun/discover-regions", s.handleAliyunDiscoverRegions)
		r.Post("/api/aliyun/find-instance-region", s.handleAliyunFindInstanceRegion)

		r.Get("/api/jobs/{job_id}", s.handleGetJob)
	})
	return r
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeOK(w http.ResponseWriter, v interface{}) { writeJSON(w, http.StatusOK, v) }

// decodeBody decodes a JSON object body; an empty body yields an empty map.
func decodeBody(r *http.Request, v interface{}) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		// Empty body is fine for handlers that take an optional map.
		if err.Error() == "EOF" {
			return nil
		}
		return err
	}
	return nil
}

func decodeMap(r *http.Request) (map[string]interface{}, error) {
	m := map[string]interface{}{}
	if err := decodeBody(r, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]interface{}{}
	}
	return m, nil
}

func chiInt(r *http.Request, name string) (int64, error) {
	return strconv.ParseInt(chi.URLParam(r, name), 10, 64)
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := splitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func splitHostPort(addr string) (string, string, error) {
	// net.SplitHostPort without importing net for one call site.
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return addr, "", fmt.Errorf("no port")
	}
	return addr[:i], addr[i+1:], nil
}

// settingsMap returns stored settings; on DB error it returns an error.
func (s *Server) settingsMap() (map[string]string, error) {
	return db.GetSettings()
}

// adminPasswordHash reads the admin hash from flags (Python-compatible:
// flags.admin_password_hash), falling back to the settings table for
// databases written by earlier Go builds.
func adminPasswordHash(settings map[string]string) string {
	if v := db.GetFlag("admin_password_hash"); v != "" {
		return v
	}
	for _, k := range []string{"admin_password_hash", "password_hash", "admin_password"} {
		if v := settings[k]; v != "" {
			return v
		}
	}
	return ""
}

// adminName reads the admin display name from flags (Python-compatible).
func adminName() string {
	return db.GetFlag("admin_name")
}

// hasOAuthBinding reports whether any OAuth provider is bound, from
// settings keys and (when injected) the OAuth service.
func (s *Server) hasOAuthBinding(settings map[string]string) bool {
	for _, k := range []string{
		"google_oauth_bound", "github_oauth_bound",
		"google_oauth_user_id", "github_oauth_user_id",
		"google_oauth_sub", "github_oauth_sub",
		"oauth_google_bound", "oauth_github_bound",
	} {
		if v := settings[k]; v != "" && v != "0" {
			return true
		}
	}
	if s.OAuth != nil && len(s.OAuth.BoundProviders()) > 0 {
		return true
	}
	return false
}

// isSetup reports whether an admin password or an OAuth binding exists.
func (s *Server) isSetup() bool {
	st, err := s.settingsMap()
	if err != nil {
		return true // fail closed on DB error
	}
	return adminPasswordHash(st) != "" || s.hasOAuthBinding(st)
}

func (s *Server) sessionToken(r *http.Request) string {
	if c, err := r.Cookie("cdt_session"); err == nil && c.Value != "" {
		return c.Value
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	return ""
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	return security.CheckSession(s.sessionToken(r))
}

// requireAuth is the _admin_required middleware: open access while the
// panel is un-setup, otherwise a valid session is required (401).
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isSetup() {
			next.ServeHTTP(w, r)
			return
		}
		if !s.isAuthenticated(r) {
			writeErr(w, http.StatusUnauthorized, "未登录")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func setSessionCookie(w http.ResponseWriter, tok string) {
	http.SetCookie(w, &http.Cookie{
		Name: "cdt_session", Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Expires: time.Now().Add(security.SessionTTL),
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: "cdt_session", Value: "", Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}

// toMap converts a struct to map[string]interface{} via JSON.
func toMap(v interface{}) map[string]interface{} {
	b, _ := json.Marshal(v)
	var m map[string]interface{}
	_ = json.Unmarshal(b, &m)
	return m
}

func round2(f float64) float64 {
	return float64(int(f*100+0.5)) / 100
}

// ---- public transforms (survey: _public_account / _public_group) ----

// publicAccount is the admin-facing account view: access_key_secret_enc
// removed, derived fields added (has_secret, group_ids, usage_rate,
// status_dot, secret_decryptable / needs_secret_reentry).
func (s *Server) publicAccount(a db.Account) map[string]interface{} {
	m := toMap(a)
	delete(m, "access_key_secret_enc")
	m["has_secret"] = a.AccessKeySecretEnc != ""
	gids, _ := db.GetAccountGroupIDs(a.ID)
	merged := map[int64]bool{}
	if a.GroupID != nil {
		merged[*a.GroupID] = true
	}
	for _, g := range gids {
		merged[g] = true
	}
	var ids []int64
	for g := range merged {
		ids = append(ids, g)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if ids == nil {
		ids = []int64{}
	}
	m["group_ids"] = ids
	used := 0.0
	if a.TrafficUsedGB != nil {
		used = *a.TrafficUsedGB
	} else if a.NicUsedGB != nil {
		used = *a.NicUsedGB
	}
	if a.QuotaGB != nil && *a.QuotaGB > 0 {
		m["usage_rate"] = round2(used / *a.QuotaGB * 100)
	} else {
		m["usage_rate"] = nil
	}
	m["status_dot"] = statusDot(a.InstanceStatus, a.StopReason)
	decryptable := true
	if s.MasterKey != nil {
		decryptable = s.MasterKey.SecretDecryptable(a.AccessKeySecretEnc)
	}
	m["secret_decryptable"] = decryptable
	m["needs_secret_reentry"] = a.AccessKeySecretEnc != "" && !decryptable
	// Python name for the same flag (N9): H3 marks the account invalid
	// when its stored AK can no longer be decrypted.
	m["secret_invalid"] = a.AccessKeySecretEnc != "" && !decryptable
	return m
}

func statusDot(instanceStatus, stopReason string) string {
	if stopReason != "" {
		return "red"
	}
	switch strings.ToLower(instanceStatus) {
	case "running":
		return "green"
	case "starting", "pending":
		return "yellow"
	case "stopped", "stopping":
		return "red"
	default:
		return "gray"
	}
}

// publicGroup is the admin-facing group view: bound domain + account count.
func (s *Server) publicGroup(g db.Group) map[string]interface{} {
	m := toMap(g)
	dom, _ := db.GroupDomain(g.ID)
	if dom != nil {
		m["domain"] = map[string]interface{}{"id": dom["id"], "name": dom["name"]}
	} else {
		m["domain"] = nil
	}
	accounts, _ := db.ListAccounts()
	count := 0
	var ids []int64
	for _, a := range accounts {
		gids, _ := db.GetAccountGroupIDs(a.ID)
		in := false
		if a.GroupID != nil && *a.GroupID == g.ID {
			in = true
		}
		for _, gid := range gids {
			if gid == g.ID {
				in = true
			}
		}
		if in {
			count++
			ids = append(ids, a.ID)
		}
	}
	if ids == nil {
		ids = []int64{}
	}
	m["account_count"] = count
	m["account_ids"] = ids
	return m
}

// maskIP keeps only the first two octets (public payload).
func maskIP(ip string) string {
	if ip == "" {
		return ""
	}
	if strings.Contains(ip, ".") {
		parts := strings.Split(ip, ".")
		if len(parts) == 4 {
			return parts[0] + "." + parts[1] + ".*.*"
		}
	}
	if strings.Contains(ip, ":") {
		return strings.Split(ip, ":")[0] + "::****"
	}
	return "****"
}

// maskInstanceID truncates an instance id, keeping head/tail.
func maskInstanceID(id string) string {
	switch {
	case id == "":
		return ""
	case len(id) > 8:
		return id[:4] + "****" + id[len(id)-4:]
	case len(id) > 4:
		return id[:2] + "****"
	default:
		return "****"
	}
}

// narrowPublicAccount is the unauthenticated public view of an account.
func (s *Server) narrowPublicAccount(a db.Account) map[string]interface{} {
	pub := s.publicAccount(a)
	return map[string]interface{}{
		"id":              pub["id"],
		"name":            pub["name"],
		"region":          pub["region"],
		"site":            pub["site"],
		"instance_status": pub["instance_status"],
		"instance_id":     maskInstanceID(a.InstanceID),
		"public_ip":       maskIP(a.PublicIP),
		"quota_gb":        pub["quota_gb"],
		"usage_rate":      pub["usage_rate"],
		"status_dot":      pub["status_dot"],
		"group_ids":       pub["group_ids"],
	}
}

// narrowPublicGroup is the unauthenticated public view of a group.
func (s *Server) narrowPublicGroup(g db.Group) map[string]interface{} {
	pub := s.publicGroup(g)
	name := ""
	if d, ok := pub["domain"].(map[string]interface{}); ok && d != nil {
		name, _ = d["name"].(string)
	}
	return map[string]interface{}{
		"id":            pub["id"],
		"name":          pub["name"],
		"switch_mode":   pub["switch_mode"],
		"paused":        pub["paused"],
		"domain_name":   name,
		"account_count": pub["account_count"],
	}
}

// buildStatusPayload is _build_status_payload: full admin status.
func (s *Server) buildStatusPayload() (map[string]interface{}, error) {
	st, err := s.settingsMap()
	if err != nil {
		return nil, err
	}
	groups, err := db.ListGroups()
	if err != nil {
		return nil, err
	}
	accounts, err := db.ListAccounts()
	if err != nil {
		return nil, err
	}
	domains, err := db.ListDomains()
	if err != nil {
		return nil, err
	}
	events, _ := db.ListEvents(50)
	pubGroups := make([]map[string]interface{}, 0, len(groups))
	for _, g := range groups {
		pubGroups = append(pubGroups, s.publicGroup(g))
	}
	pubAccounts := make([]map[string]interface{}, 0, len(accounts))
	for _, a := range accounts {
		pubAccounts = append(pubAccounts, s.publicAccount(a))
	}
	evicted, _ := db.ListEvictedAccountIDs()
	var evictedIDs []int64
	for id := range evicted {
		evictedIDs = append(evictedIDs, id)
	}
	sort.Slice(evictedIDs, func(i, j int) bool { return evictedIDs[i] < evictedIDs[j] })
	if evictedIDs == nil {
		evictedIDs = []int64{}
	}
	mk := map[string]interface{}{"status": "ok", "detail": "", "recovered_from_backup": false, "rotated": false}
	if s.MasterKey != nil {
		st := s.MasterKey.Status()
		mk["status"] = st["status"]
		mk["detail"] = st["detail"]
		mk["recovered_from_backup"] = s.MasterKey.RecoveredFromBackup
		mk["rotated"] = s.MasterKey.Rotated
	}
	return map[string]interface{}{
		"site_name":        st["site_name"],
		"site_intro":       st["site_intro"],
		"timezone":         st["timezone"],
		"scheduler_paused": st["scheduler_paused"] == "1",
		"version":          config.Version,
		"server_time":      time.Now().Unix(),
		"groups":           pubGroups,
		"accounts":         pubAccounts,
		"domains":          domains,
		"events":           events,
		"counts": map[string]int{
			"groups": len(groups), "accounts": len(accounts), "domains": len(domains),
		},
		"master_key":          mk,
		"evicted_account_ids": evictedIDs,
		"has_admin_password":  adminPasswordHash(st) != "",
	}, nil
}

// narrowPublicPayload is _narrow_public_payload: the unauthenticated
// /api/public/status view — no secrets, masked IPs / instance ids.
func (s *Server) narrowPublicPayload() (map[string]interface{}, error) {
	st, err := s.settingsMap()
	if err != nil {
		return nil, err
	}
	groups, err := db.ListGroups()
	if err != nil {
		return nil, err
	}
	accounts, err := db.ListAccounts()
	if err != nil {
		return nil, err
	}
	domains, err := db.ListDomains()
	if err != nil {
		return nil, err
	}
	pubGroups := make([]map[string]interface{}, 0, len(groups))
	for _, g := range groups {
		pubGroups = append(pubGroups, s.narrowPublicGroup(g))
	}
	pubAccounts := make([]map[string]interface{}, 0, len(accounts))
	for _, a := range accounts {
		pubAccounts = append(pubAccounts, s.narrowPublicAccount(a))
	}
	pubDomains := make([]map[string]interface{}, 0, len(domains))
	for _, d := range domains {
		pubDomains = append(pubDomains, map[string]interface{}{
			"id":              d.ID,
			"name":            d.Name,
			"record_type":     d.RecordType,
			"current_ip":      maskIP(d.CurrentIP),
			"fallback_active": d.FallbackActive,
			"enabled":         d.Enabled,
		})
	}
	return map[string]interface{}{
		"site_name":   st["site_name"],
		"site_intro":  st["site_intro"],
		"timezone":    st["timezone"],
		"server_time": time.Now().Unix(),
		"groups":      pubGroups,
		"accounts":    pubAccounts,
		"domains":     pubDomains,
	}, nil
}

// parseReorder accepts {"ids":[...]}, {"order":[...]},
// {"items":[{"id":..,"priority":..}]} or a bare [id,...] array.
func parseReorder(r *http.Request) ([]int64, error) {
	var raw json.RawMessage
	if err := decodeBody(r, &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("缺少排序数据")
	}
	var arr []int64
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, nil
	}
	var obj struct {
		IDs   []int64 `json:"ids"`
		Order []int64 `json:"order"`
		Items []struct {
			ID       int64 `json:"id"`
			Priority int64 `json:"priority"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	switch {
	case len(obj.IDs) > 0:
		return obj.IDs, nil
	case len(obj.Order) > 0:
		return obj.Order, nil
	case len(obj.Items) > 0:
		sort.Slice(obj.Items, func(i, j int) bool { return obj.Items[i].Priority < obj.Items[j].Priority })
		out := make([]int64, 0, len(obj.Items))
		for _, it := range obj.Items {
			out = append(out, it.ID)
		}
		return out, nil
	}
	return nil, fmt.Errorf("缺少排序数据")
}

// notImplemented writes the standard 501 for an un-injected dependency.
func notImplemented(w http.ResponseWriter) {
	writeErr(w, http.StatusNotImplemented, NotImplemented)
}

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
// 501 {"detail":"Go 版尚未实现该功能"} instead of panicking.
// WebAuthn begin/finish are implemented with go-webauthn (webauthn.go).
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/aliyun"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

// NotImplemented is the 501 body for not-yet-wired dependencies.
const NotImplemented = "Go 版尚未实现该功能"

// ---- injectable dependencies (small interfaces, real implementations
// live in other packages and are wired in main) ----

// SchedulerIface is the subset of the scheduler the API needs.
type SchedulerIface interface {
	RunOnce(ctx context.Context, dryRun bool) (map[string]interface{}, error)
	// RefreshCloudStatus refreshes due accounts and returns the updated
	// rows (H-A10: Python cloud_status returns full public account rows,
	// not just a count).
	RefreshCloudStatus(ctx context.Context) ([]db.Account, error)
	Pause(ctx context.Context, paused bool) error
	Wake(ctx context.Context) error
	// RequestImmediateCompare asks the scheduler to re-compare group
	// allocation soon (Python: scheduler.request_immediate_compare,
	// fired after a group membership change).
	RequestImmediateCompare()
}

// AliyunIface is the subset of the Aliyun client the API needs.
type AliyunIface interface {
	RefreshAccount(ctx context.Context, a *db.Account) (map[string]interface{}, error)
	StartInstance(ctx context.Context, a *db.Account) error
	StopInstance(ctx context.Context, a *db.Account, stopCharging bool) error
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
	// origin is the request-derived public origin (H-C2, Python
	// _origin); the adapter falls back to CDT_PUBLIC_ORIGIN / the
	// listen address when it is empty.
	LoginURL(provider, state, origin string) (string, error)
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
	// H-A9: error body key is {"detail"} like Python FastAPI, so the
	// frontend (web/src/api.ts reads d?.detail) shows the message.
	writeJSON(w, status, map[string]string{"detail": msg})
}

// writeValidationErr writes a 422 validation error (FastAPI parity:
// a malformed path param or request body is 422 {"detail": ...},
// while semantic rejections stay 400).
func writeValidationErr(w http.ResponseWriter, msg string) {
	writeErr(w, http.StatusUnprocessableEntity, msg)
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

// recoveryHysteresisPct mirrors engine.RecoveryHysteresisPct (2%):
// an evicted account only recovers below threshold - 2%.
const recoveryHysteresisPct = 2.0

// statusContext mirrors Python _status_context + _rate_and_threshold:
// which accounts are serving which domain, queue ranks within each
// group, usage rates and eviction flags. It is built once per payload
// (not per account) so list endpoints do not re-derive it N times.
type statusContext struct {
	settings  map[string]string
	serving   map[int64]string // account id -> domain name
	ranks     map[int64]int    // account id -> queue rank (1 = first to take over)
	rates     map[int64]*float64
	evicted   map[int64]bool
	threshold map[int64]float64
	groupIDs  map[int64][]int64
	groups    map[int64]db.Group
}

func (s *Server) buildStatusContext(st map[string]string, accounts []db.Account) *statusContext {
	ctx := &statusContext{
		settings:  st,
		serving:   map[int64]string{},
		ranks:     map[int64]int{},
		rates:     map[int64]*float64{},
		evicted:   map[int64]bool{},
		threshold: map[int64]float64{},
		groupIDs:  map[int64][]int64{},
		groups:    map[int64]db.Group{},
	}
	evictedSet, _ := db.ListEvictedAccountIDs()
	if gs, err := db.ListGroups(); err == nil {
		for _, g := range gs {
			ctx.groups[g.ID] = g
		}
	}
	domains, _ := db.ListDomains()
	for _, d := range domains {
		if d.CurrentAccountID != nil {
			if _, ok := ctx.serving[*d.CurrentAccountID]; !ok {
				ctx.serving[*d.CurrentAccountID] = d.Name
			}
		}
	}
	for _, a := range accounts {
		// group_ids: account_groups rows merged with the primary group_id.
		merged := map[int64]bool{}
		if a.GroupID != nil {
			merged[*a.GroupID] = true
		}
		if gids, err := db.GetAccountGroupIDs(a.ID); err == nil {
			for _, g := range gids {
				merged[g] = true
			}
		}
		var ids []int64
		for g := range merged {
			ids = append(ids, g)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		if ids == nil {
			ids = []int64{}
		}
		ctx.groupIDs[a.ID] = ids
		// quota falls back to the global setting (Python: settings quota_gb,
		// default 200); usage_rate is traffic/quota only — nil traffic means
		// unknown, never fall back to NIC counters.
		quota := quotaOf(a, st)
		thr := thresholdOf(a, st)
		ctx.threshold[a.ID] = thr
		var rate *float64
		if a.TrafficUsedGB != nil && quota > 0 {
			r := round2(*a.TrafficUsedGB / quota * 100)
			rate = &r
		}
		ctx.rates[a.ID] = rate
		evicted := false
		if rate != nil {
			if *rate >= thr {
				evicted = true
			} else if evictedSet[a.ID] && *rate >= thr-recoveryHysteresisPct {
				// Recovery hysteresis (Python _rate_and_threshold): an
				// account evicted last round only recovers below
				// threshold - 2%.
				evicted = true
			}
		}
		ctx.evicted[a.ID] = evicted
	}
	// Queue ranks: per primary group, allocatable accounts (Running,
	// DDNS enabled, traffic known, not evicted, not serving), ordered by
	// usage rate ascending, then priority, then id.
	byGroup := map[int64][]db.Account{}
	for _, a := range accounts {
		if strings.TrimSpace(a.InstanceStatus) != "Running" {
			continue
		}
		if a.DdnsEnabled == 0 {
			continue
		}
		if ctx.rates[a.ID] == nil || ctx.evicted[a.ID] {
			continue
		}
		if _, serving := ctx.serving[a.ID]; serving {
			continue
		}
		gid := int64(1)
		if a.GroupID != nil {
			gid = *a.GroupID
		}
		byGroup[gid] = append(byGroup[gid], a)
	}
	for _, rows := range byGroup {
		sort.Slice(rows, func(i, j int) bool {
			ri, rj := ctx.rates[rows[i].ID], ctx.rates[rows[j].ID]
			vi, vj := 0.0, 0.0
			if ri != nil {
				vi = *ri
			}
			if rj != nil {
				vj = *rj
			}
			if vi != vj {
				return vi < vj
			}
			if rows[i].Priority != rows[j].Priority {
				return rows[i].Priority < rows[j].Priority
			}
			return rows[i].ID < rows[j].ID
		})
		for i, a := range rows {
			ctx.ranks[a.ID] = i + 1
		}
	}
	return ctx
}

// quotaOf mirrors Python _public_account: per-account quota, else the
// global quota_gb setting, else 200.
func quotaOf(a db.Account, st map[string]string) float64 {
	if a.QuotaGB != nil && *a.QuotaGB > 0 {
		return *a.QuotaGB
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(st["quota_gb"]), 64); err == nil && f > 0 {
		return f
	}
	return 200
}

// thresholdOf mirrors Python _rate_and_threshold: per-account protection
// threshold, else the global setting, else 95.
func thresholdOf(a db.Account, st map[string]string) float64 {
	if a.ProtectionThresholdPct != nil {
		return *a.ProtectionThresholdPct
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(st["protection_threshold_pct"]), 64); err == nil {
		return f
	}
	return 95
}

// statusFields mirrors Python _public_account's status-dot mapping
// (one dot per account, fixed priority): starting / stopping /
// stopped / offline / evicted / left-group / not-participating /
// unknown / serving / queued.
func (ctx *statusContext) statusFields(a db.Account) (dot, label, detail string, serving bool, servingDomain string, queueRank *int) {
	rate := ctx.rates[a.ID]
	evicted := ctx.evicted[a.ID]
	thr := ctx.threshold[a.ID]
	_, isServing := ctx.serving[a.ID]
	serving = isServing
	servingDomain = ctx.serving[a.ID]
	if r, ok := ctx.ranks[a.ID]; ok {
		rank := r
		queueRank = &rank
	}
	evictedNote := ""
	if evicted && rate != nil {
		evictedNote = fmt.Sprintf("；同时已跳出池子（使用率 %.2f%% ≥ 阈值 %.0f%%）", *rate, thr)
	}
	status := strings.TrimSpace(a.InstanceStatus)
	switch {
	case status == "Starting" || status == "Pending":
		return "green_pulse", "启动中", "实例启动中，正在拉起", serving, servingDomain, queueRank
	case status == "Stopping":
		return "red_pulse", "停止中", "实例停止中", serving, servingDomain, queueRank
	case status == "Stopped":
		return "red", "已停机", "实例已停机（离线）" + evictedNote, serving, servingDomain, queueRank
	case status != "Running":
		return "red", "离线", "实例状态未知 / 查询不到" + evictedNote, serving, servingDomain, queueRank
	case evicted:
		return "gray", "已跳出", fmt.Sprintf("使用率 %.2f%% ≥ 阈值 %.0f%%，已跳出池子不再参与 DDNS；用量回落后自动恢复", *rate, thr), serving, servingDomain, queueRank
	case len(ctx.groupIDs[a.ID]) == 0:
		return "gray", "离队", "未被任何分组选中，不参与域名分配；在分组管理里点选即可加入", serving, servingDomain, queueRank
	case a.DdnsEnabled == 0 && !serving:
		return "gray", "未参与", "未选中参与 DDNS，不参与域名分配；在分组管理里点选即可加入", serving, servingDomain, queueRank
	case rate == nil:
		return "gray", "未知", "实例运行中，但流量未知（保守不动）", serving, servingDomain, queueRank
	case serving:
		if servingDomain != "" {
			return "green", "在线", "当前在线，正在为域名 " + servingDomain + " 提供服务", serving, servingDomain, queueRank
		}
		return "green", "在线", "当前在线，正在为域名提供服务", serving, servingDomain, queueRank
	default:
		if queueRank != nil {
			return "yellow", "排队中", fmt.Sprintf("池内排队待命，第 %d 位（按使用率升序），可随时接替", *queueRank), serving, servingDomain, queueRank
		}
		return "yellow", "排队中", "池内排队待命，可随时接替", serving, servingDomain, queueRank
	}
}

// stopReasonLabel mirrors Python _public_account: only a stopped
// instance with a manual / threshold / idle stop reason shows it.
func stopReasonLabel(a db.Account) string {
	sr := strings.ToLower(strings.TrimSpace(a.StopReason))
	if strings.TrimSpace(a.InstanceStatus) != "Stopped" {
		return ""
	}
	switch sr {
	case "manual":
		return "手动停机，保活不拉起"
	case "threshold":
		return "阈值停机，保活不拉起"
	case "idle":
		return "闲时停机，保活不拉起"
	default:
		return ""
	}
}

// publicAccount is the admin-facing account view: access_key_secret_enc
// removed, derived fields added (has_secret, group_ids, usage_rate,
// status_dot/status_label/status_detail, serving, queue_rank,
// secret_decryptable / needs_secret_reentry / secret_invalid).
// The context-aware form shares one statusContext across a list;
// the single-account form builds it on the fly.
func (s *Server) publicAccount(a db.Account) map[string]interface{} {
	st, _ := s.settingsMap()
	accounts, _ := db.ListAccounts()
	return s.publicAccountCtx(a, s.buildStatusContext(st, accounts))
}

func (s *Server) publicAccountCtx(a db.Account, ctx *statusContext) map[string]interface{} {
	m := toMap(a)
	delete(m, "access_key_secret_enc")
	m["has_secret"] = a.AccessKeySecretEnc != ""
	m["group_ids"] = ctx.groupIDs[a.ID]
	// Traffic is shown with 2 decimals (Python rounds it in
	// _public_account); quota falls back to the global setting.
	if a.TrafficUsedGB != nil {
		m["traffic_used_gb"] = round2(*a.TrafficUsedGB)
	}
	if a.NicInUsedGB != nil {
		m["nic_in_used_gb"] = round2(*a.NicInUsedGB)
	}
	m["quota_gb_raw"] = a.QuotaGB
	m["quota_gb"] = quotaOf(a, ctx.settings)
	// H-A6: raw per-account threshold (nil = follow global). The
	// frontend decides custom-vs-follow from this field; without it
	// every account looked "follow" and an auto-save would PUT null
	// and silently clear a custom threshold.
	m["protection_threshold_pct_raw"] = a.ProtectionThresholdPct
	if r := ctx.rates[a.ID]; r != nil {
		m["usage_rate"] = *r
	} else {
		m["usage_rate"] = nil
	}
	m["evicted"] = ctx.evicted[a.ID]
	m["protection_threshold_pct"] = ctx.threshold[a.ID]
	dot, label, detail, serving, servingDomain, queueRank := ctx.statusFields(a)
	m["status_dot"] = dot
	m["status_label"] = label
	m["status_detail"] = detail
	m["serving"] = serving
	m["serving_domain"] = servingDomain
	if servingDomain == "" {
		m["serving_domain"] = nil
	}
	if queueRank != nil && !serving && len(ctx.groupIDs[a.ID]) > 0 {
		m["queue_rank"] = *queueRank
	} else {
		m["queue_rank"] = nil
	}
	m["stop_reason_label"] = stopReasonLabel(a)
	// Effective policy values (Python _public_account): the account's
	// primary group wins, then the global setting, then the default.
	// Primary group = first member group, else the primary group_id,
	// else the default group 1.
	var primGroup *db.Group
	primGID := int64(1)
	if ids := ctx.groupIDs[a.ID]; len(ids) > 0 {
		primGID = ids[0]
	} else if a.GroupID != nil {
		primGID = *a.GroupID
	}
	if g, ok := ctx.groups[primGID]; ok {
		primGroup = &g
	}
	strVal := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	groupVal := func(get func(db.Group) *string) string {
		if primGroup != nil {
			return strVal(get(*primGroup))
		}
		return ""
	}
	m["exclusion_action_effective"] = engine.NormExclusion(firstNonEmpty(groupVal(func(g db.Group) *string { return g.ExclusionAction }), ctx.settings["exclusion_action"]))
	m["idle_action_effective"] = engine.NormIdleAction(firstNonEmpty(groupVal(func(g db.Group) *string { return g.IdleAction }), ctx.settings["idle_action"]))
	m["recovery_action_effective"] = firstNonEmpty(groupVal(func(g db.Group) *string { return g.RecoveryAction }), ctx.settings["threshold_recovery_action"], "start")
	m["switch_diff_mode_effective"] = firstNonEmpty(strVal(a.SwitchDiffMode), ctx.settings["switch_diff_mode"], "percent")
	// Per-account threshold override (valid this month only): an
	// override action of "none" for the current month means the
	// threshold action is "kick out of DDNS only, do not stop".
	ovMonth := strings.TrimSpace(a.ThresholdOverrideMonth)
	m["threshold_override_month"] = ovMonth
	m["threshold_override_active"] = strings.ToLower(strings.TrimSpace(a.ThresholdOverrideAction)) == "none" && ovMonth != "" && ovMonth == monthKey(ctx.settings)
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
	ctx := s.buildStatusContext(st, accounts)
	pubGroups := make([]map[string]interface{}, 0, len(groups))
	for _, g := range groups {
		pubGroups = append(pubGroups, s.publicGroup(g))
	}
	pubAccounts := make([]map[string]interface{}, 0, len(accounts))
	for _, a := range accounts {
		pubAccounts = append(pubAccounts, s.publicAccountCtx(a, ctx))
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
	// Monthly traffic / cost totals (Python _build_status_payload):
	// only accounts with known traffic count toward the totals.
	totalUsed := 0.0
	known := 0
	totalCost := map[string]float64{}
	for _, a := range accounts {
		if a.TrafficUsedGB != nil {
			totalUsed += *a.TrafficUsedGB
			known++
		}
		if a.BillingMonthCost != nil {
			cur := a.BillingCurrency
			if cur == "" {
				cur = "USD"
			}
			totalCost[cur] = round6(totalCost[cur] + *a.BillingMonthCost)
		}
	}
	refreshMin := refreshMinutesSetting(st)
	// dns_confirmed 只数本轮调度实读 DNS 后确认一致的域名。以前这里
	// 只看数据库里 current_ip 非空——记录错了也报“已确认”，正是
	// premium.kadi.eu.org 错指到 C 却显示正常的遮羞布。flag 由调度器
	// 每轮写入（scheduler.dnsCheckFlagKey），未核对过的不计入。
	dnsConfirmed := 0
	for _, d := range domains {
		if db.GetFlag(fmt.Sprintf("dns_check:%d", d.ID)) == "ok" {
			dnsConfirmed++
		}
	}
	return map[string]interface{}{
		"site_name":        st["site_name"],
		"site_intro":       st["site_intro"],
		"timezone":         st["timezone"],
		"scheduler_paused": st["scheduler_paused"] == "1",
		"version":          config.Version,
		"server_time":      time.Now().Unix(),
		"switch_mode":      firstNonEmpty(st["switch_mode"], "both"),
		"scheduler": map[string]interface{}{
			"paused":                 st["scheduler_paused"] == "1" || refreshMin == 0,
			"api_refresh_minutes":    refreshMin,
			"check_interval_minutes": checkIntervalMinutes(st),
			"last_run":               s.schedulerLastRun(),
		},
		"month":          monthKey(st),
		"total_used_gb":  round2(totalUsed),
		"accounts_known": known,
		"accounts_total": len(accounts),
		"total_cost":     totalCost,
		"groups":         pubGroups,
		"accounts":       pubAccounts,
		"domains":        domains,
		"events":         events,
		"counts": map[string]int{
			"groups": len(groups), "accounts": len(accounts), "domains": len(domains),
		},
		"master_key":          mk,
		"evicted_account_ids": evictedIDs,
		"dns_confirmed":       dnsConfirmed,
		"dns_total":           len(domains),
		"cleanup":             lastCleanup(),
		"has_admin_password":  adminPasswordHash(st) != "",
	}, nil
}

// refreshMinutesSetting mirrors Python scheduler._refresh_minutes:
// api_refresh_minutes first, check_interval_minutes as fallback;
// 0 disables refresh; invalid values fall back to 60.
func refreshMinutesSetting(st map[string]string) int {
	for _, key := range []string{"api_refresh_minutes", "check_interval_minutes"} {
		if v, ok := st[key]; ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				n := int(f)
				if n >= 0 && n <= 1440 {
					return n
				}
			}
		}
	}
	return 60
}

// checkIntervalMinutes mirrors Python _build_status_payload: the raw
// check_interval_minutes setting, default 60 when missing/invalid.
func checkIntervalMinutes(st map[string]string) int {
	if f, err := strconv.ParseFloat(strings.TrimSpace(st["check_interval_minutes"]), 64); err == nil {
		return int(f)
	}
	return 60
}

func firstNonEmpty(v string, defs ...string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	for _, d := range defs {
		if strings.TrimSpace(d) != "" {
			return d
		}
	}
	return ""
}

// monthKey mirrors Python scheduler._now().strftime("%Y-%m"): the
// current month in the configured timezone.
func monthKey(st map[string]string) string {
	tz := strings.TrimSpace(st["timezone"])
	if tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return time.Now().In(loc).Format("2006-01")
		}
	}
	return time.Now().Format("2006-01")
}

// schedulerLastRun returns the scheduler's last round (Python
// scheduler.last_run(), initially {}). The Scheduler interface does
// not expose it, so it is read via a type assertion; a nil or
// non-exposing scheduler yields an empty map.
func (s *Server) schedulerLastRun() map[string]interface{} {
	type lastRunner interface{ LastRun() map[string]interface{} }
	if s.Scheduler != nil {
		if lr, ok := s.Scheduler.(lastRunner); ok {
			if out := lr.LastRun(); out != nil {
				return out
			}
		}
	}
	return map[string]interface{}{}
}

// lastCleanup mirrors Python _last_cleanup: the flags.cleanup_last
// JSON object, or nil when absent/invalid.
func lastCleanup() interface{} {
	raw := db.GetFlag("cleanup_last")
	if raw == "" {
		return nil
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return nil
	}
	return out
}

func round6(f float64) float64 {
	return float64(int(f*1e6+0.5)) / 1e6
}

// narrowPublicPayload is _narrow_public_payload + public_status:
// the same full payload as /api/status, narrowed for unauthenticated
// readers (AK ids removed, IPs / instance ids masked), plus the
// public settings block the overview page renders.
func (s *Server) narrowPublicPayload() (map[string]interface{}, error) {
	payload, err := s.buildStatusPayload()
	if err != nil {
		return nil, err
	}
	for _, a := range payload["accounts"].([]map[string]interface{}) {
		delete(a, "access_key_id")
		if ip, _ := a["public_ip"].(string); ip != "" {
			a["public_ip"] = maskIP(ip)
		}
		if id, _ := a["instance_id"].(string); id != "" {
			a["instance_id"] = maskInstanceID(id)
		}
	}
	for _, g := range payload["groups"].([]map[string]interface{}) {
		if dom, ok := g["domain"].(map[string]interface{}); ok && dom != nil {
			if name, _ := dom["name"].(string); name != "" {
				g["domain_name"] = name
			}
			if ip, _ := dom["current_ip"].(string); ip != "" {
				dom["current_ip"] = maskIP(ip)
			}
		}
	}
	domains, _ := db.ListDomains()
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
	payload["domains"] = pubDomains
	// Events are []db.Event structs in the admin payload; mask IPs in
	// their title/detail by re-encoding through the same narrowing.
	if events, ok := payload["events"].([]db.Event); ok {
		masked := make([]map[string]interface{}, 0, len(events))
		for _, e := range events {
			masked = append(masked, map[string]interface{}{
				"id": e.ID, "kind": e.Kind,
				"title": maskIPv4Text(e.Title), "detail": maskIPv4Text(e.Detail),
				"account_id": e.AccountID, "domain_id": e.DomainID,
				"created_at": e.CreatedAt,
			})
		}
		payload["events"] = masked
	}
	st, err := s.settingsMap()
	if err != nil {
		return nil, err
	}
	payload["settings"] = map[string]interface{}{
		"site_name":                firstNonEmpty(st["site_name"], "CDT 面板"),
		"site_logo":                s.hasLogo(),
		"site_intro":               st["site_intro"],
		"exchange_rate_usd_cny":    st["exchange_rate_usd_cny"],
		"settlement_currency":      firstNonEmpty(st["settlement_currency"], "USD"),
		"protection_threshold_pct": st["protection_threshold_pct"],
		// Traffic source decides the traffic cell format on the
		// public page (NIC: in/out; CDT: single value).
		"traffic_source": firstNonEmpty(st["traffic_source"], "cdt"),
	}
	return payload, nil
}

var ipv4Re = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)

// maskIPv4Text mirrors Python _mask_public_text: IPv4 addresses in
// free text are masked with the same A.B.*.* rule.
func maskIPv4Text(s string) string {
	return ipv4Re.ReplaceAllStringFunc(s, func(m string) string { return maskIP(m) })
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

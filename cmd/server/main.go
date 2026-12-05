// Command server is the panel entrypoint, mirroring Python
// app/main.py: chi + /api + frontend static files + background
// scheduler/bot (CDT_NO_SCHEDULER=1 skips them).
//
// Wiring: api.New(cfg, mk) builds the server; the ported services
// are injected through the small interfaces api defines on Server
// (Backup/Updater/OAuth/WebDAV/Scheduler/Aliyun/Notifier/Bot). The
// adapters in wiring.go bridge the ported packages to those
// interfaces.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/api"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/backup"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/bot"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/notify"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/oauth"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/scheduler"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/update"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/webdav"
)

// proxyHeaders mirrors Python _PROXY_HEADERS: a request is treated
// as coming through a reverse proxy when it carries at least one.
var proxyHeaders = []string{"X-Forwarded-For", "X-Forwarded-Proto", "CF-Connecting-IP"}

var loopbackHosts = map[string]bool{
	"127.0.0.1": true,
	"localhost": true,
	"::1":       true,
}

// proxyOnlyMiddleware mirrors Python _ProxyOnlyMiddleware: with
// CDT_PROXY_ONLY=1, only loopback clients (health checks) or
// requests carrying a proxy forwarding header are accepted;
// direct IP:port access gets 403.
func proxyOnlyMiddleware(enabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !enabled {
				next.ServeHTTP(w, r)
				return
			}
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			if loopbackHosts[strings.ToLower(host)] {
				next.ServeHTTP(w, r)
				return
			}
			for _, h := range proxyHeaders {
				if r.Header.Get(h) != "" {
					next.ServeHTTP(w, r)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"detail":"请通过域名访问本站点或联系管理员"}`))
		})
	}
}

// findStaticDir resolves the frontend directory: CDT_STATIC_DIR
// first, then ./app/static (vite outDir), then ./web/dist.
// "" means no frontend: API-only mode.
func findStaticDir() string {
	if d := os.Getenv("CDT_STATIC_DIR"); d != "" {
		if st, err := os.Stat(filepath.Join(d, "index.html")); err == nil && !st.IsDir() {
			return d
		}
	}
	for _, d := range []string{"./app/static", "./web/dist"} {
		if st, err := os.Stat(filepath.Join(d, "index.html")); err == nil && !st.IsDir() {
			return d
		}
	}
	return ""
}

// cacheControl wraps a handler with a fixed Cache-Control header.
func cacheControl(value string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", value)
		next.ServeHTTP(w, r)
	})
}

// mountStatic serves the SPA: hashed /assets/* with a long immutable
// cache, index.html without caching, and any other unmatched path
// falling back to a static file or index.html. /api is mounted
// separately and never reaches the fallback.
func mountStatic(r chi.Router, dir string) {
	if st, err := os.Stat(filepath.Join(dir, "assets")); err == nil && st.IsDir() {
		r.Handle("/assets/*", cacheControl("public, max-age=31536000, immutable",
			http.StripPrefix("/assets/", http.FileServer(http.Dir(filepath.Join(dir, "assets"))))))
	}
	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, req, filepath.Join(dir, "index.html"))
	})
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		p := strings.TrimPrefix(req.URL.Path, "/")
		candidate := filepath.Join(dir, p)
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			http.ServeFile(w, req, candidate)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, req, filepath.Join(dir, "index.html"))
	})
}

// toMap converts a struct to map[string]interface{} via JSON.
func toMap(v interface{}) map[string]interface{} {
	b, _ := json.Marshal(v)
	var m map[string]interface{}
	_ = json.Unmarshal(b, &m)
	if m == nil {
		m = map[string]interface{}{}
	}
	return m
}

// ---- adapters: ported services -> api's small interfaces ----

// backupAdapter adapts backup.Service to api.BackupIface.
type backupAdapter struct{ svc *backup.Service }

func (a *backupAdapter) Export(ctx context.Context) ([]byte, error) {
	data, err := a.svc.BuildBackup()
	if err != nil {
		return nil, err
	}
	return json.Marshal(data)
}

func (a *backupAdapter) Restore(ctx context.Context, data []byte) (map[string]interface{}, error) {
	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("备份文件不是合法的 JSON")
	}
	counts, err := a.svc.RestoreBackup(doc)
	if err != nil {
		return nil, err
	}
	restored := make(map[string]interface{}, len(counts))
	for k, v := range counts {
		restored[k] = v
	}
	// Python webdav_download / backup restore answer {"ok","counts"}.
	return map[string]interface{}{"ok": true, "counts": restored}, nil
}

// updaterAdapter adapts update.Updater to api.UpdaterIface.
type updaterAdapter struct{ u *update.Updater }

func (a *updaterAdapter) Status(ctx context.Context) (map[string]interface{}, error) {
	return toMap(a.u.Status()), nil
}

func (a *updaterAdapter) Check(ctx context.Context) (map[string]interface{}, error) {
	return toMap(a.u.Check()), nil
}

func (a *updaterAdapter) Run(ctx context.Context) (map[string]interface{}, error) {
	res := a.u.StartUpdate()
	out := map[string]interface{}{
		"started": res.Started,
		"message": res.Message,
	}
	if res.Manual != "" {
		out["manual"] = res.Manual
	}
	return out, nil
}

// oauthAdapter adapts oauth.Service to api.OAuthIface. Binding state
// lives in flags (admin_oauth_identity:<provider>, with the legacy
// single admin_oauth_identity migrated on first use); the client
// secret is stored encrypted in settings and decrypted with the
// master key, mirroring Python api._oauth_*.
type oauthAdapter struct {
	svc *oauth.Service
	mk  *security.MasterKey
	cfg *config.Config
}

func oauthBoundKey(provider string) string { return "admin_oauth_identity:" + provider }

// originBase is the public origin used for the OAuth redirect URI.
// H-C2: like Python _origin, the origin is derived from the request
// (Origin -> same-origin Referer -> Host + X-Forwarded-Proto, public
// domains default to https) so a reverse proxy deployment works
// without configuration; CDT_PUBLIC_ORIGIN still wins when set
// explicitly, and the listen address is only a last resort.
func (a *oauthAdapter) originBase(reqOrigin string) string {
	if v := strings.TrimSpace(os.Getenv("CDT_PUBLIC_ORIGIN")); v != "" {
		return strings.TrimRight(v, "/")
	}
	if reqOrigin != "" {
		return strings.TrimRight(reqOrigin, "/")
	}
	host := a.cfg.ListenHost
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d", host, a.cfg.ListenPort)
}

func (a *oauthAdapter) LoginURL(provider, state, origin string) (string, error) {
	// state is caller-supplied; the service generates its own state
	// (as Python does) and the callback consumes it, so it is ignored.
	st, err := db.GetSettings()
	if err != nil {
		return "", err
	}
	clientID := strings.TrimSpace(st[provider+"_oauth_client_id"])
	if clientID == "" {
		return "", fmt.Errorf("未配置 %s OAuth Client ID", provider)
	}
	redirectURI := a.originBase(origin) + "/api/auth/oauth/" + provider + "/callback"
	return a.svc.LoginURL(oauth.Provider(provider), clientID, redirectURI)
}

func (a *oauthAdapter) HandleCallback(ctx context.Context, provider, code, state string) (string, error) {
	rec, ok := a.svc.ConsumeState(state, oauth.Provider(provider))
	if !ok {
		return "", fmt.Errorf("state 无效或已过期")
	}
	st, err := db.GetSettings()
	if err != nil {
		return "", err
	}
	clientID := strings.TrimSpace(st[provider+"_oauth_client_id"])
	clientSecret := a.mk.DecryptSecret(st[provider+"_oauth_client_secret"])
	tok, err := a.svc.ExchangeCode(oauth.Provider(provider), code, clientID, clientSecret, rec.RedirectURI)
	if err != nil {
		return "", err
	}
	access, _ := tok["access_token"].(string)
	info, err := a.svc.FetchUserinfo(oauth.Provider(provider), access)
	if err != nil {
		return "", err
	}
	if info.Sub == "" {
		return "", fmt.Errorf("取用户信息失败：缺少 sub")
	}
	// First login binds the identity as admin; later logins must
	// match the same identity.
	// H-C3: the legacy single binding (admin_oauth_identity) migrates
	// ONLY when it starts with this provider's prefix (Python
	// _oauth_bound); a bare sub or another provider's "provider:sub"
	// must never be copied into this channel's key, or the next login
	// fails with identity_mismatch and locks the user out.
	key := oauthBoundKey(provider)
	bound := db.GetFlag(key)
	if bound == "" {
		if legacy := db.GetFlag("admin_oauth_identity"); legacy != "" {
			if sub, ok := strings.CutPrefix(legacy, provider+":"); ok {
				bound = sub
				_ = db.SetFlag(key, sub)
				_ = db.DeleteFlag("admin_oauth_identity")
			}
		}
	}
	if bound == "" {
		if err := db.SetFlag(key, info.Sub); err != nil {
			return "", err
		}
	} else if bound != info.Sub {
		return "", fmt.Errorf("identity_mismatch")
	}
	return info.Sub, nil
}

func (a *oauthAdapter) HasBinding(provider string) bool {
	if db.GetFlag(oauthBoundKey(provider)) != "" {
		return true
	}
	// H-C3: a legacy binding only counts for its own provider.
	legacy := db.GetFlag("admin_oauth_identity")
	return strings.HasPrefix(legacy, provider+":") && len(legacy) > len(provider)+1
}

func (a *oauthAdapter) BoundProviders() []string {
	out := []string{}
	for _, p := range oauth.Providers {
		if a.HasBinding(string(p)) {
			out = append(out, string(p))
		}
	}
	return out
}

func (a *oauthAdapter) Unbind(provider string) error {
	if provider != string(oauth.ProviderGoogle) && provider != string(oauth.ProviderGitHub) {
		return fmt.Errorf("不支持的 OAuth 渠道：%s", provider)
	}
	if !a.HasBinding(provider) {
		return fmt.Errorf("该渠道未绑定")
	}
	st, err := db.GetSettings()
	if err != nil {
		return err
	}
	hasPassword := false
	for _, k := range []string{"admin_password_hash", "password_hash", "admin_password"} {
		if st[k] != "" {
			hasPassword = true
		}
	}
	otherBound := false
	for _, p := range oauth.Providers {
		if string(p) != provider && db.GetFlag(oauthBoundKey(string(p))) != "" {
			otherBound = true
		}
	}
	if !hasPassword && !otherBound {
		return fmt.Errorf("至少保留一种登录方式")
	}
	if err := db.DeleteFlag(oauthBoundKey(provider)); err != nil {
		return err
	}
	// Only clear the legacy flag when it belongs to this provider;
	// deleting it unconditionally would unbind the other channel.
	if legacy := db.GetFlag("admin_oauth_identity"); strings.HasPrefix(legacy, provider+":") {
		_ = db.DeleteFlag("admin_oauth_identity")
	}
	return nil
}

// webdavAdapter adapts webdav.Client to api.WebDAVClient. A fresh
// client is built from the current settings on every call, because
// settings can change at runtime.
type webdavAdapter struct{}

func (webdavAdapter) client() (*webdav.Client, map[string]string, error) {
	st, err := db.GetSettings()
	if err != nil {
		return nil, nil, err
	}
	c, err := webdav.ClientFromSettings(st)
	if err != nil {
		return nil, st, err
	}
	return c, st, nil
}

func (w webdavAdapter) Status(ctx context.Context) (map[string]interface{}, error) {
	c, st, err := w.client()
	out := map[string]interface{}{
		"enabled":    st["webdav_enabled"] == "1",
		"configured": st["webdav_url"] != "",
		"url":        st["webdav_url"],
		"backup_dir": st["webdav_backup_dir"],
		"username":   st["webdav_username"],
	}
	if err != nil {
		// Unconfigured: report the settings, not an error, so the
		// status page shows "未配置" instead of failing.
		out["exists"] = false
		return out, nil
	}
	res, err := c.Propfind()
	if err != nil {
		return nil, err
	}
	out["exists"] = res.Exists
	out["size"] = res.Size
	out["modified"] = res.Modified
	return out, nil
}

func (w webdavAdapter) Test(ctx context.Context) (map[string]interface{}, error) {
	c, _, err := w.client()
	if err != nil {
		return nil, err
	}
	res, err := c.Propfind()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"ok": true, "exists": res.Exists, "size": res.Size, "modified": res.Modified,
	}, nil
}

func (w webdavAdapter) Upload(ctx context.Context, filename string, data []byte) error {
	c, _, err := w.client()
	if err != nil {
		return err
	}
	// filename is ignored: the backup file name is fixed
	// (cdt-backup.json), mirroring Python.
	_, err = c.Put(data)
	return err
}

func (w webdavAdapter) Download(ctx context.Context, filename string) ([]byte, error) {
	c, _, err := w.client()
	if err != nil {
		return nil, err
	}
	return c.Get()
}

func main() {
	// `cdt-server swap` is the detached update helper's entry point:
	// it must not initialise the DB or start the server.
	if len(os.Args) > 1 && os.Args[1] == "swap" {
		os.Exit(runSwapMain(os.Args[2:]))
	}
	cfg := config.Load()
	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		log.Fatalf("创建数据目录失败：%v", err)
	}
	if err := db.InitDB(cfg); err != nil {
		log.Fatalf("初始化数据库失败：%v", err)
	}
	// H3-both: auto-restore from backup when corrupt, never refuse
	// to start when no valid backup exists (a fresh key is generated
	// and accounts whose AK no longer decrypts are flagged for
	// re-entry by the api layer).
	mk := security.NewMasterKey(cfg.MasterKeyPath)
	if _, err := mk.Get(); err != nil {
		log.Fatalf("主密钥不可用：%v", err)
	}
	switch {
	case mk.RecoveredFromBackup:
		log.Printf("主密钥已损坏，已用备份自动恢复（RecoveredFromBackup）")
	case mk.Rotated:
		log.Printf("主密钥已损坏且无有效备份，已生成新密钥启动（Rotated），旧加密 AK 需重新录入")
	default:
		log.Printf("主密钥正常")
	}
	sqlDB, err := db.Connect(cfg.DBPath)
	if err != nil {
		log.Fatalf("连接数据库失败：%v", err)
	}

	backupSvc := backup.New(sqlDB, mk)
	updater := update.NewWithDataDir(cfg.Version, cfg.CommitSHA, cfg.DataDir)
	// A previous update's result survives restarts via
	// last_update.json; load it so the popup can show it.
	updater.LoadLastRun()
	oauthSvc := oauth.New()

	srv := api.New(cfg, mk)
	srv.Backup = &backupAdapter{svc: backupSvc}
	srv.Updater = &updaterAdapter{u: updater}
	srv.OAuth = &oauthAdapter{svc: oauthSvc, mk: mk, cfg: cfg}
	srv.WebDAV = webdavAdapter{}

	// Wire scheduler / notifier / bot / aliyun.
	cloud := &cloudAdapter{mk: mk}
	dns := dnsOps{}
	cloud.dns = dns
	notifier := &notify.Notifier{}
	sched := &scheduler.Scheduler{
		Engine:   scheduler.DefaultEngine{},
		Cloud:    cloud,
		DNS:      dns,
		Notifier: notifier,
		SecretNeedsReentry: func(enc string) bool {
			return enc != "" && !mk.SecretDecryptable(enc)
		},
		UpdateChecker: func() (scheduler.UpdateStatus, error) {
			st := updater.Status()
			return scheduler.UpdateStatus{
				Available:      st.LatestVersion != "" && st.LatestVersion != st.CurrentVersion,
				CurrentVersion: st.CurrentVersion,
				LatestVersion:  st.LatestVersion,
			}, nil
		},
		// 自动备份：每天到点把完整备份上传到 WebDAV（走手动上传同一条
		// 路）。未配置 WebDAV 时调度器侧直接跳过并记一次事件。
		AutoBackup: func(ctx context.Context) (map[string]interface{}, error) {
			st, err := db.GetSettings()
			if err != nil {
				return nil, err
			}
			c, err := webdav.ClientFromSettings(st)
			if err != nil {
				return nil, err
			}
			return c.UploadBackup(backupSvc)
		},
	}
	srv.Scheduler = scheduler.APIAdapter{S: sched}
	srv.Aliyun = cloud
	srv.Notifier = notifierAdapter{}
	telegramBot := &bot.Bot{
		Ops: botOps{cloud: cloud},
		CheckUpdate: func() bot.UpdateInfo {
			st := updater.Status()
			return bot.UpdateInfo{
				CurrentVersion:  st.CurrentVersion,
				LatestVersion:   st.LatestVersion,
				UpdateAvailable: st.LatestVersion != "" && st.LatestVersion != st.CurrentVersion,
			}
		},
		StartUpdate: func() (bool, string, string) {
			res := updater.StartUpdate()
			return res.Started, res.Message, res.Manual
		},
	}
	srv.Bot = botAdapter{b: telegramBot}

	r := chi.NewRouter()
	r.Use(proxyOnlyMiddleware(cfg.ProxyOnly))
	r.Use(middleware.Compress(5))
	// api.Router registers the full /api/... paths itself.
	r.Mount("/", srv.Router())
	if dir := findStaticDir(); dir != "" {
		log.Printf("静态文件目录：%s", dir)
		mountStatic(r, dir)
	} else {
		log.Printf("未找到前端静态目录（CDT_STATIC_DIR / ./app/static / ./web/dist），仅提供 API")
	}

	if cfg.NoScheduler {
		log.Printf("CDT_NO_SCHEDULER=1，调度与机器人不启动")
	} else {
		sched.Start()
		telegramBot.Start()
		log.Printf("调度器与 Telegram 机器人已启动")
	}

	addr := fmt.Sprintf("%s:%d", cfg.ListenHost, cfg.ListenPort)
	log.Printf("CDT 面板启动：http://%s（版本 %s，提交 %s）", addr, cfg.Version, cfg.CommitSHA)
	if err := http.ListenAndServe(addr, r); err != nil {
		log.Fatalf("服务退出：%v", err)
	}
}

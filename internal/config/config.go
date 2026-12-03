// Package config holds runtime configuration: environment variables,
// the data directory, and the default settings table (57 keys, all
// stored as strings in SQLite, mirroring Python app/settings.py).
package config

import (
	"os"
	"path/filepath"
	"strconv"
)

const (
	AppName = "alicloud_ECS_CDT"
	Version = "0.1.0"
)

// Config is resolved once at startup.
type Config struct {
	DataDir       string // CDT_DATA_DIR, default ./data
	DBPath        string // <DataDir>/cdt.db
	MasterKeyPath string // <DataDir>/master.key
	ListenHost    string // CDT_LISTEN_HOST, default 0.0.0.0
	ListenPort    int    // CDT_LISTEN_PORT, default 1999
	TZ            string // TZ, default Asia/Shanghai
	ProxyOnly     bool   // CDT_PROXY_ONLY == "1"
	NoScheduler   bool   // CDT_NO_SCHEDULER == "1"
	Version       string // CDT_VERSION, default dev
	CommitSHA     string // CDT_COMMIT_SHA, default dev
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// Load resolves the config from the environment.
func Load() *Config {
	dataDir, _ := filepath.Abs(env("CDT_DATA_DIR", "./data"))
	port, err := strconv.Atoi(env("CDT_LISTEN_PORT", "1999"))
	if err != nil || port <= 0 || port > 65535 {
		port = 1999
	}
	return &Config{
		DataDir:       dataDir,
		DBPath:        filepath.Join(dataDir, "cdt.db"),
		MasterKeyPath: filepath.Join(dataDir, "master.key"),
		ListenHost:    env("CDT_LISTEN_HOST", "0.0.0.0"),
		ListenPort:    port,
		TZ:            env("TZ", "Asia/Shanghai"),
		ProxyOnly:     os.Getenv("CDT_PROXY_ONLY") == "1",
		NoScheduler:   os.Getenv("CDT_NO_SCHEDULER") == "1",
		Version:       env("CDT_VERSION", "dev"),
		CommitSHA:     env("CDT_COMMIT_SHA", "dev"),
	}
}

// DefaultSettings mirrors Python DEFAULT_SETTINGS. All values are strings.
func DefaultSettings(tz string) map[string]string {
	return map[string]string{
		"quota_gb": "200", "protection_threshold_pct": "95",
		"switch_mode": "both", "switch_diff_pct": "10", "switch_diff_mode": "percent",
		"switch_diff_gb": "10", "dynamic_interval_minutes": "30",
		"exclusion_action": "none", "idle_action": "none",
		"threshold_recovery_action": "start",
		"api_refresh_minutes":       "5", "check_interval_minutes": "5",
		"traffic_source": "cdt", "fixed_switch_time": "", "time_switch_mode": "",
		"interval_hours": "6", "custom_interval_minutes": "0",
		"fallback_address": "fallback.example.xyz",
		"timezone":         tz,
		"cloudflare_token": "", "site_name": "CDT 面板", "site_intro": "",
		"site_logo": "", "cloudflare_zone": "", "cloudflare_email": "",
		"notify_proxy": "", "telegram_enabled": "0", "telegram_token": "",
		"telegram_chat_id": "", "email_enabled": "0", "email_smtp_host": "",
		"email_smtp_port": "465", "email_user": "", "email_password": "",
		"email_to": "", "google_oauth_client_id": "", "google_oauth_client_secret": "",
		"github_oauth_client_id": "", "github_oauth_client_secret": "",
		"notify_instance_status": "1", "notify_threshold_alarm": "1",
		"notify_group_change": "1", "notify_update_available": "1",
		"daily_report_enabled": "1", "daily_report_time": "00:00",
		"bot_enabled": "0", "cleanup_time": "03:00", "notify_daily_report": "1",
		"scheduler_paused": "0", "billing_enabled": "1",
		"settlement_currency": "USD", "exchange_rate_usd_cny": "6.6719",
		"webdav_enabled": "0", "webdav_url": "", "webdav_backup_dir": "",
		"webdav_username": "", "webdav_password": "",
		// 自动备份（新增功能，Python 原版没有）：每天 auto_backup_time
		// 在面板配置的时区自动上传一次完整备份到 WebDAV；默认 02:00，
		// 与每日清理（03:00）错开。
		"auto_backup_enabled": "0", "auto_backup_time": "02:00",
	}
}

// LogOnlyEvents mirrors Python LOG_ONLY_EVENTS: logged but never pushed.
var LogOnlyEvents = map[string]bool{
	"traffic_protection": true, "dns_change": true, "fallback": true,
	"exclusion": true, "error": true, "recovery": true,
}

// EventToggleKeys maps event kinds to their notify toggle setting.
var EventToggleKeys = map[string]string{
	"instance_start":   "notify_instance_status",
	"instance_stop":    "notify_instance_status",
	"instance_delete":  "notify_instance_status",
	"eip_replace":      "notify_instance_status",
	"provider_stop":    "notify_instance_status",
	"threshold_alarm":  "notify_threshold_alarm",
	"group_change":     "notify_group_change",
	"update_available": "notify_update_available",
	"daily_report":     "notify_daily_report",
}

package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/aliyun"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// ---- schedule ----

func (s *Server) runSchedule(w http.ResponseWriter, r *http.Request, dryRun bool) {
	if s.Scheduler == nil {
		notImplemented(w)
		return
	}
	jobID, err := db.CreateJob("schedule_run", time.Now().Unix())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "创建任务失败")
		return
	}
	res, err := s.Scheduler.RunOnce(r.Context(), dryRun)
	if err != nil {
		_ = db.FinishJob(jobID, "failed", map[string]interface{}{"error": err.Error()}, time.Now().Unix())
		writeErr(w, http.StatusBadGateway, "执行调度失败："+err.Error())
		return
	}
	_ = db.FinishJob(jobID, "done", res, time.Now().Unix())
	out := map[string]interface{}{"ok": true, "job_id": jobID, "dry_run": dryRun}
	for k, v := range res {
		out[k] = v
	}
	writeOK(w, out)
}

func (s *Server) handleScheduleRun(w http.ResponseWriter, r *http.Request) {
	s.runSchedule(w, r, false)
}

func (s *Server) handleScheduleDryRun(w http.ResponseWriter, r *http.Request) {
	s.runSchedule(w, r, true)
}

func (s *Server) handleSchedulePause(w http.ResponseWriter, r *http.Request) {
	data, err := decodeMap(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
		return
	}
	paused := false
	switch v := data["paused"].(type) {
	case bool:
		paused = v
	case float64:
		paused = v != 0
	case string:
		paused = v == "1" || v == "true"
	}
	if _, ok := data["paused"]; !ok {
		if v, ok := data["pause"].(bool); ok {
			paused = v
		}
	}
	if s.Scheduler != nil {
		if err := s.Scheduler.Pause(r.Context(), paused); err != nil {
			writeErr(w, http.StatusBadGateway, "暂停调度失败："+err.Error())
			return
		}
		if !paused {
			_ = s.Scheduler.Wake(r.Context())
		}
	}
	val := "0"
	if paused {
		val = "1"
	}
	if _, err := db.SetSettings(map[string]string{"scheduler_paused": val}); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存设置失败")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true, "paused": paused})
}

// ---- maintenance / update / logs / cloud / aliyun / jobs ----

func (s *Server) handleCleanup(w http.ResponseWriter, r *http.Request) {
	// Python manual_cleanup: ran_at in the configured timezone, and
	// cleanup_done=<today> so the scheduled cleanup won't re-run
	// within the hour.
	now := time.Now()
	st, _ := s.settingsMap()
	ranAt := now.Format("2006-01-02 15:04")
	today := now.Format("2006-01-02")
	if tz := strings.TrimSpace(st["timezone"]); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			nt := now.In(loc)
			ranAt = nt.Format("2006-01-02 15:04")
			today = nt.Format("2006-01-02")
		}
	}
	res, err := db.RunCleanupAt(now.Unix(), ranAt)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "清理失败")
		return
	}
	_ = db.SetFlag("cleanup_done", today)
	out := map[string]interface{}{"ok": true}
	for k, v := range res {
		out[k] = v
	}
	writeOK(w, out)
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if s.Updater != nil {
		res, err := s.Updater.Status(r.Context())
		if err != nil {
			writeErr(w, http.StatusBadGateway, "读取更新状态失败："+err.Error())
			return
		}
		writeOK(w, res)
		return
	}
	writeOK(w, map[string]interface{}{
		"version":          config.Version,
		"commit":           s.Config.CommitSHA,
		"update_available": false,
	})
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if s.Updater == nil {
		notImplemented(w)
		return
	}
	res, err := s.Updater.Check(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "检查更新失败："+err.Error())
		return
	}
	writeOK(w, res)
}

func (s *Server) handleUpdateRun(w http.ResponseWriter, r *http.Request) {
	if s.Updater == nil {
		notImplemented(w)
		return
	}
	res, err := s.Updater.Run(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "执行更新失败："+err.Error())
		return
	}
	writeOK(w, res)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil {
			limit = n
		}
	}
	// Clamp: negative -> 1, above 500 -> 500 (db.ListEvents also clamps).
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	events, err := db.ListEvents(limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取日志失败")
		return
	}
	if events == nil {
		events = []db.Event{}
	}
	// H-A3: Python returns a bare array; the frontend calls
	// logs.map on it, so {"logs": [...]} would crash the logs page.
	writeOK(w, events)
}

func (s *Server) handleCloudStatus(w http.ResponseWriter, r *http.Request) {
	if s.Scheduler == nil {
		notImplemented(w)
		return
	}
	accounts, err := s.Scheduler.RefreshCloudStatus(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "刷新云状态失败："+err.Error())
		return
	}
	// H-A10: Python returns the refreshed accounts as full public
	// rows (same shape as /api/status accounts), not {"accounts": N}.
	st, _ := s.settingsMap()
	ctx := s.buildStatusContext(st, accounts)
	out := make([]map[string]interface{}, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, s.publicAccountCtx(a, ctx))
	}
	writeOK(w, out)
}

func (s *Server) handleAliyunRegions(w http.ResponseWriter, r *http.Request) {
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	data, _ := decodeMap(r)
	site, _ := data["site"].(string)
	if site == "" {
		site = "global"
	}
	regions, err := s.Aliyun.ListRegions(r.Context(), site)
	if err != nil {
		writeRegionsError(w, err)
		return
	}
	if regions == nil {
		regions = []aliyun.Region{}
	}
	// Python aliyun_regions 返回 {"site", "regions": [{region_id,
	// local_name, endpoint}], "source"}；regions 是对象数组而非
	// 字符串数组（前端下拉读 r.region_id / r.local_name）。
	// 当前实现无凭据可调 live 接口，返回内置列表，source 如实写 builtin。
	writeOK(w, map[string]interface{}{"site": site, "regions": regions, "source": "builtin"})
}

// writeRegionsError mirrors Python _regions_error: 502 + detail +
// fallback_regions（内置对象数组），前端回退到内置列表。
func writeRegionsError(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusBadGateway, map[string]interface{}{
		"detail":           "阿里云区域查询失败：" + err.Error(),
		"fallback_regions": aliyun.BuiltinRegions,
	})
}

func (s *Server) handleAliyunDiscoverRegions(w http.ResponseWriter, r *http.Request) {
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	data, err := decodeMap(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
		return
	}
	res, err := s.Aliyun.DiscoverRegions(r.Context(),
		strVal(data["access_key_id"]), strVal(data["access_key_secret"]), strVal(data["site"]))
	if err != nil {
		writeRegionsError(w, err)
		return
	}
	writeOK(w, res)
}

func (s *Server) handleAliyunFindInstanceRegion(w http.ResponseWriter, r *http.Request) {
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	data, err := decodeMap(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
		return
	}
	res, err := s.Aliyun.FindInstanceRegion(r.Context(),
		strVal(data["instance_id"]), strVal(data["access_key_id"]),
		strVal(data["access_key_secret"]), strVal(data["site"]))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "查找实例地域失败："+err.Error())
		return
	}
	writeOK(w, res)
}

func strVal(v interface{}) string {
	s, _ := v.(string)
	return s
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jobID, err := chiInt(r, "job_id")
	if err != nil {
		writeValidationErr(w, "任务 id 非法")
		return
	}
	job, err := db.GetJob(jobID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取任务失败")
		return
	}
	if job == nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	writeOK(w, toMap(*job))
}

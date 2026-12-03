package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// encryptSecretField moves a plaintext "access_key_secret" from the
// request body into the encrypted "access_key_secret_enc" column.
// An empty plaintext leaves the stored secret untouched on update.
func (s *Server) encryptSecretField(data map[string]interface{}) error {
	v, ok := data["access_key_secret"]
	if !ok {
		return nil
	}
	delete(data, "access_key_secret")
	plain, _ := v.(string)
	if plain == "" {
		return nil
	}
	if s.MasterKey == nil {
		return errNoMasterKey
	}
	enc, err := s.MasterKey.EncryptSecret(plain)
	if err != nil {
		return err
	}
	data["access_key_secret_enc"] = enc
	return nil
}

var errNoMasterKey = &apiError{"主密钥不可用"}

type apiError struct{ s string }

func (e *apiError) Error() string { return e.s }

// applyGroupIDs stores multi-group membership from "group_ids" in the
// body (and keeps the legacy single "group_id" in sync).
func applyGroupIDs(aid int64, data map[string]interface{}) error {
	raw, ok := data["group_ids"]
	if !ok {
		return nil
	}
	arr, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	var gids []int64
	for _, v := range arr {
		if f, ok := v.(float64); ok {
			gids = append(gids, int64(f))
		}
	}
	if len(gids) == 0 {
		return db.SetAccountGroups(aid, []int64{})
	}
	if err := db.SetAccountGroups(aid, gids); err != nil {
		return err
	}
	data["group_id"] = gids[0]
	return nil
}

// sameIntSet reports whether two id slices hold the same set.
func sameIntSet(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[int64]bool, len(a))
	for _, v := range a {
		seen[v] = true
	}
	for _, v := range b {
		if !seen[v] {
			return false
		}
	}
	return true
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := db.ListAccounts()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取账户失败")
		return
	}
	st, _ := s.settingsMap()
	ctx := s.buildStatusContext(st, accounts)
	out := make([]map[string]interface{}, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, s.publicAccountCtx(a, ctx))
	}
	writeOK(w, map[string]interface{}{"accounts": out})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	data, err := decodeMap(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
		return
	}
	if name, _ := data["name"].(string); name == "" {
		writeErr(w, http.StatusBadRequest, "账户名称不能为空")
		return
	}
	if err := s.encryptSecretField(data); err != nil {
		writeErr(w, http.StatusInternalServerError, "加密 AK 失败")
		return
	}
	a, err := db.CreateAccount(data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// group_ids 替换整个成员关系时 accounts.group_id 由
	// db.SetAccountGroups 同步（首个分组或 NULL），不要再按请求体
	// 的 group_id 覆盖——否则刚踢出的成员会被复活回原分组。
	if err := applyGroupIDs(a.ID, data); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a, _ = db.GetAccount(a.ID)
	writeJSON(w, http.StatusCreated, s.publicAccount(*a))
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	aid, err := chiInt(r, "aid")
	if err != nil {
		writeValidationErr(w, "账户 id 非法")
		return
	}
	existing, err := db.GetAccount(aid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取账户失败")
		return
	}
	if existing == nil {
		writeErr(w, http.StatusNotFound, "账户不存在")
		return
	}
	data, err := decodeMap(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
		return
	}
	if err := s.encryptSecretField(data); err != nil {
		writeErr(w, http.StatusInternalServerError, "加密 AK 失败")
		return
	}
	// 成员变更前后的分组集合（Python: old_gids vs 新的 group_ids，
	// 只在真的变了时触发调度器立即重算）。必须在 UpdateAccount
	// 之前取：单改 group_id 时它已会把新分组插进成员关系。
	oldGids, _ := db.GetAccountGroupIDs(aid)
	a, err := db.UpdateAccount(aid, data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := applyGroupIDs(aid, data); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 与上面同理：group_id 已由 db 层同步，不再按请求体覆盖。
	if _, ok := data["group_ids"]; ok || data["group_id"] != nil {
		if newGids, _ := db.GetAccountGroupIDs(aid); !sameIntSet(oldGids, newGids) {
			if s.Scheduler != nil {
				s.Scheduler.RequestImmediateCompare()
			}
		}
	}
	a, _ = db.GetAccount(aid)
	writeOK(w, s.publicAccount(*a))
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	aid, err := chiInt(r, "aid")
	if err != nil {
		writeValidationErr(w, "账户 id 非法")
		return
	}
	existing, err := db.GetAccount(aid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取账户失败")
		return
	}
	if existing == nil {
		writeErr(w, http.StatusNotFound, "账户不存在")
		return
	}
	if err := db.DeleteAccount(aid); err != nil {
		writeErr(w, http.StatusInternalServerError, "删除账户失败")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleReorderAccounts(w http.ResponseWriter, r *http.Request) {
	ids, err := parseReorder(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
		return
	}
	for i, id := range ids {
		if _, err := db.UpdateAccount(id, map[string]interface{}{"priority": int64(i)}); err != nil {
			writeErr(w, http.StatusInternalServerError, "排序失败")
			return
		}
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) loadAccount(w http.ResponseWriter, r *http.Request) *db.Account {
	aid, err := chiInt(r, "aid")
	if err != nil {
		writeValidationErr(w, "账户 id 非法")
		return nil
	}
	a, err := db.GetAccount(aid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取账户失败")
		return nil
	}
	if a == nil {
		writeErr(w, http.StatusNotFound, "账户不存在")
		return nil
	}
	return a
}

func (s *Server) handleRefreshAccount(w http.ResponseWriter, r *http.Request) {
	a := s.loadAccount(w, r)
	if a == nil {
		return
	}
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	if _, err := s.Aliyun.RefreshAccount(r.Context(), a); err != nil {
		writeErr(w, http.StatusBadGateway, "刷新账户失败："+err.Error())
		return
	}
	fresh, _ := db.GetAccount(a.ID)
	writeOK(w, s.publicAccount(*fresh))
}

func (s *Server) handleStartAccount(w http.ResponseWriter, r *http.Request) {
	a := s.loadAccount(w, r)
	if a == nil {
		return
	}
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	if err := s.Aliyun.StartInstance(r.Context(), a); err != nil {
		writeErr(w, http.StatusBadGateway, "启动实例失败："+err.Error())
		return
	}
	_ = db.ClearStopReason(a.ID)
	fresh, _ := db.GetAccount(a.ID)
	writeOK(w, s.publicAccount(*fresh))
}

func (s *Server) handleRestartAccount(w http.ResponseWriter, r *http.Request) {
	a := s.loadAccount(w, r)
	if a == nil {
		return
	}
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	if err := s.Aliyun.RestartInstance(r.Context(), a); err != nil {
		writeErr(w, http.StatusBadGateway, "重启实例失败："+err.Error())
		return
	}
	_ = db.ClearStopReason(a.ID)
	fresh, _ := db.GetAccount(a.ID)
	writeOK(w, s.publicAccount(*fresh))
}

func (s *Server) handleStopAccount(w http.ResponseWriter, r *http.Request) {
	a := s.loadAccount(w, r)
	if a == nil {
		return
	}
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	// H-A7: Python stop_account defaults stop_charging to True
	// (StopCharging, stops billing); False is a plain KeepCharging stop.
	stopCharging := true
	if data, err := decodeMap(r); err == nil {
		if v, ok := data["stop_charging"]; ok {
			switch t := v.(type) {
			case bool:
				stopCharging = t
			case float64:
				stopCharging = t != 0
			case string:
				stopCharging = t == "1" || strings.EqualFold(strings.TrimSpace(t), "true")
			}
		}
	}
	if err := s.Aliyun.StopInstance(r.Context(), a, stopCharging); err != nil {
		writeErr(w, http.StatusBadGateway, "停止实例失败："+err.Error())
		return
	}
	_ = db.SetStopReason(a.ID, "manual", time.Now().Unix())
	fresh, _ := db.GetAccount(a.ID)
	writeOK(w, s.publicAccount(*fresh))
}

func (s *Server) handleThresholdOverride(w http.ResponseWriter, r *http.Request) {
	a := s.loadAccount(w, r)
	if a == nil {
		return
	}
	data, err := decodeMap(r)
	if err != nil {
		writeValidationErr(w, "请求体非法")
		return
	}
	action, _ := data["action"].(string)
	month, _ := data["month"].(string)
	if month == "" {
		month = time.Now().Format("2006-01")
	}
	if _, err := db.UpdateAccount(a.ID, map[string]interface{}{
		"threshold_override_action": action,
		"threshold_override_month":  month,
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, "设置阈值动作失败")
		return
	}
	fresh, _ := db.GetAccount(a.ID)
	writeOK(w, s.publicAccount(*fresh))
}

func (s *Server) handleReplaceEIP(w http.ResponseWriter, r *http.Request) {
	a := s.loadAccount(w, r)
	if a == nil {
		return
	}
	if s.Aliyun == nil {
		notImplemented(w)
		return
	}
	res, err := s.Aliyun.ReplaceEIP(r.Context(), a)
	if err != nil {
		// Python replace_eip raises 400 with the message as-is
		// (including the rollback note); no extra prefix.
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	fresh, _ := db.GetAccount(a.ID)
	if fresh == nil {
		fresh = a
	}
	// Python returns the account row plus old_ip/new_ip/dns_domains/
	// warning, with no ok/account wrapper.
	out := s.publicAccount(*fresh)
	for k, v := range res {
		out[k] = v
	}
	writeOK(w, out)
}

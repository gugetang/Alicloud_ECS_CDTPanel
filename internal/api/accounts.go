package api

import (
	"net/http"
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

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := db.ListAccounts()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取账户失败")
		return
	}
	out := make([]map[string]interface{}, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, s.publicAccount(a))
	}
	writeOK(w, map[string]interface{}{"accounts": out})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	data, err := decodeMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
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
	_ = applyGroupIDs(a.ID, data)
	// group_id may have been set from group_ids; persist it.
	if gid, ok := data["group_id"]; ok {
		_, _ = db.UpdateAccount(a.ID, map[string]interface{}{"group_id": gid})
	}
	a, _ = db.GetAccount(a.ID)
	writeJSON(w, http.StatusCreated, s.publicAccount(*a))
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	aid, err := chiInt(r, "aid")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "账户 id 非法")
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
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	if err := s.encryptSecretField(data); err != nil {
		writeErr(w, http.StatusInternalServerError, "加密 AK 失败")
		return
	}
	a, err := db.UpdateAccount(aid, data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = applyGroupIDs(aid, data)
	if _, ok := data["group_id"]; ok {
		_, _ = db.UpdateAccount(aid, map[string]interface{}{"group_id": data["group_id"]})
	}
	a, _ = db.GetAccount(aid)
	writeOK(w, s.publicAccount(*a))
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	aid, err := chiInt(r, "aid")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "账户 id 非法")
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
		writeErr(w, http.StatusBadRequest, "请求体非法")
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
		writeErr(w, http.StatusBadRequest, "账户 id 非法")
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
	if err := s.Aliyun.StopInstance(r.Context(), a); err != nil {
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
		writeErr(w, http.StatusBadRequest, "请求体非法")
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
		writeErr(w, http.StatusBadGateway, "更换 EIP 失败："+err.Error())
		return
	}
	fresh, _ := db.GetAccount(a.ID)
	out := map[string]interface{}{"ok": true, "account": s.publicAccount(*fresh)}
	for k, v := range res {
		out[k] = v
	}
	writeOK(w, out)
}

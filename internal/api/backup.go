package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// backupData is the export/restore document shape. Version accepts
// both the local export's string ("0.1.0") and the backup service's
// numeric version (1), so either producer's file restores here.
type backupData struct {
	Version    interface{}              `json:"version"`
	ExportedAt int64                    `json:"exported_at"`
	Settings   map[string]string        `json:"settings"`
	Groups     []map[string]interface{} `json:"groups"`
	Accounts   []map[string]interface{} `json:"accounts"`
	Domains    []map[string]interface{} `json:"domains"`
}

func (s *Server) buildExport() ([]byte, error) {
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
	doc := backupData{
		Version: config.Version, ExportedAt: time.Now().Unix(),
		Settings: st,
	}
	for _, g := range groups {
		doc.Groups = append(doc.Groups, toMap(g))
	}
	for _, a := range accounts {
		doc.Accounts = append(doc.Accounts, toMap(a))
	}
	for _, d := range domains {
		doc.Domains = append(doc.Domains, toMap(d))
	}
	return json.Marshal(doc)
}

func (s *Server) handleBackupExport(w http.ResponseWriter, r *http.Request) {
	var data []byte
	var err error
	if s.Backup != nil {
		data, err = s.Backup.Export(r.Context())
	} else {
		data, err = s.buildExport()
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "导出备份失败")
		return
	}
	name := fmt.Sprintf("cdt-backup-%s.json", time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// restoreLocal applies a backup document with the local CRUD layer.
// Original ids are not preserved (new ids are assigned); account and
// group references inside domains are remapped to the new ids.
func (s *Server) restoreLocal(data []byte) (map[string]interface{}, error) {
	var doc backupData
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Settings) > 0 {
		// Never restore a password hash blindly from an export that
		// was produced before setup; it is part of the document, so
		// restore it as stored (it is already a hash, not plaintext).
		if _, err := db.SetSettings(doc.Settings); err != nil {
			return nil, err
		}
	}
	groupIDMap := map[int64]int64{}
	for _, g := range doc.Groups {
		oldID := int64From(g["id"])
		delete(g, "id")
		delete(g, "created_at")
		ng, err := db.CreateGroup(g)
		if err != nil {
			return nil, err
		}
		groupIDMap[oldID] = ng.ID
	}
	accountIDMap := map[int64]int64{}
	for _, a := range doc.Accounts {
		oldID := int64From(a["id"])
		delete(a, "id")
		delete(a, "created_at")
		if gid, ok := a["group_id"].(float64); ok {
			if ng, ok := groupIDMap[int64(gid)]; ok {
				a["group_id"] = ng
			}
		}
		na, err := db.CreateAccount(a)
		if err != nil {
			return nil, err
		}
		accountIDMap[oldID] = na.ID
	}
	domainCount := 0
	for _, d := range doc.Domains {
		delete(d, "id")
		delete(d, "created_at")
		if gid, ok := d["group_id"].(float64); ok {
			if ng, ok := groupIDMap[int64(gid)]; ok {
				d["group_id"] = ng
			} else {
				delete(d, "group_id")
			}
		}
		if aid, ok := d["current_account_id"].(float64); ok {
			if na, ok := accountIDMap[int64(aid)]; ok {
				d["current_account_id"] = na
			} else {
				delete(d, "current_account_id")
			}
		}
		if _, err := db.CreateDomain(d); err != nil {
			return nil, err
		}
		domainCount++
	}
	return map[string]interface{}{
		"ok": true,
		"counts": map[string]int{
			"groups": len(doc.Groups), "accounts": len(doc.Accounts), "domains": domainCount,
		},
	}, nil
}

func int64From(v interface{}) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case int64:
		return t
	case json.Number:
		n, _ := t.Int64()
		return n
	}
	return 0
}

func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	var data []byte
	ct := r.Header.Get("Content-Type")
	if len(ct) >= 19 && ct[:19] == "multipart/form-data" {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, "上传解析失败")
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "缺少备份文件")
			return
		}
		defer f.Close()
		data, err = io.ReadAll(f)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "读取备份文件失败")
			return
		}
	} else {
		var err error
		data, err = io.ReadAll(r.Body)
		if err != nil || len(bytes.TrimSpace(data)) == 0 {
			writeErr(w, http.StatusBadRequest, "缺少备份数据")
			return
		}
	}
	if s.Backup != nil {
		res, err := s.Backup.Restore(r.Context(), data)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "恢复备份失败："+err.Error())
			return
		}
		writeOK(w, res)
		return
	}
	res, err := s.restoreLocal(data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "恢复备份失败："+err.Error())
		return
	}
	writeOK(w, res)
}

// ---- WebDAV ----

func (s *Server) handleWebDAVStatus(w http.ResponseWriter, r *http.Request) {
	// Status can be answered from settings alone; the client is only
	// needed for a live check.
	if s.WebDAV != nil {
		res, err := s.WebDAV.Status(r.Context())
		if err != nil {
			writeErr(w, http.StatusBadGateway, "WebDAV 状态检查失败："+err.Error())
			return
		}
		writeOK(w, res)
		return
	}
	st, err := s.settingsMap()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	writeOK(w, map[string]interface{}{
		"enabled":    st["webdav_enabled"] == "1",
		"configured": st["webdav_url"] != "",
		"url":        st["webdav_url"],
		"backup_dir": st["webdav_backup_dir"],
		"username":   st["webdav_username"],
	})
}

func (s *Server) handleWebDAVTest(w http.ResponseWriter, r *http.Request) {
	if s.WebDAV == nil {
		notImplemented(w)
		return
	}
	res, err := s.WebDAV.Test(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "WebDAV 测试失败："+err.Error())
		return
	}
	writeOK(w, res)
}

func (s *Server) handleWebDAVUpload(w http.ResponseWriter, r *http.Request) {
	if s.WebDAV == nil {
		notImplemented(w)
		return
	}
	// Prefer the full backup service; fall back to the local export.
	var data []byte
	var err error
	if s.Backup != nil {
		data, err = s.Backup.Export(r.Context())
	}
	if data == nil {
		data, err = s.buildExport()
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "导出备份失败")
		return
	}
	name := fmt.Sprintf("cdt-backup-%s.json", time.Now().Format("20060102-150405"))
	if err := s.WebDAV.Upload(r.Context(), name, data); err != nil {
		writeErr(w, http.StatusBadGateway, "WebDAV 上传失败："+err.Error())
		return
	}
	writeOK(w, map[string]interface{}{"ok": true, "filename": name})
}

func (s *Server) handleWebDAVDownload(w http.ResponseWriter, r *http.Request) {
	if s.WebDAV == nil {
		notImplemented(w)
		return
	}
	name := r.URL.Query().Get("filename")
	if name == "" {
		name = "cdt-backup.json"
	}
	data, err := s.WebDAV.Download(r.Context(), name)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "WebDAV 下载失败："+err.Error())
		return
	}
	// H-A11: Python downloads the backup and restores it wholesale
	// (returning {"ok":true,"counts":...} + a "云端恢复" event) — it
	// does NOT just hand the file bytes back as an attachment.
	var res map[string]interface{}
	if s.Backup != nil {
		res, err = s.Backup.Restore(r.Context(), data)
	} else {
		res, err = s.restoreLocal(data)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "恢复备份失败："+err.Error())
		return
	}
	counts, _ := res["counts"]
	_, _ = db.AddEvent("info", "云端恢复", "已从 WebDAV 恢复备份："+formatCounts(counts), nil, nil, time.Now().Unix())
	writeOK(w, map[string]interface{}{"ok": true, "counts": counts})
}

// formatCounts renders a counts map as "accounts 1 条、domains 2 条"
// (Python webdav_download event detail), keys sorted for stability.
func formatCounts(counts interface{}) string {
	m, _ := counts.(map[string]interface{})
	if m == nil {
		if mi, ok := counts.(map[string]int); ok {
			m = make(map[string]interface{}, len(mi))
			for k, v := range mi {
				m[k] = v
			}
		}
	}
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %v 条", k, m[k]))
	}
	return strings.Join(parts, "、")
}

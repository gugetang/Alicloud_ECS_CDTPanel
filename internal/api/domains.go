package api

import (
	"net/http"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

func (s *Server) handleListDomains(w http.ResponseWriter, r *http.Request) {
	domains, err := db.ListDomains()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取域名失败")
		return
	}
	if domains == nil {
		domains = []db.Domain{}
	}
	writeOK(w, map[string]interface{}{"domains": domains})
}

func (s *Server) handleCreateDomain(w http.ResponseWriter, r *http.Request) {
	data, err := decodeMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	if name, _ := data["name"].(string); name == "" {
		writeErr(w, http.StatusBadRequest, "域名不能为空")
		return
	}
	d, err := db.CreateDomain(data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, toMap(*d))
}

func (s *Server) handleUpdateDomain(w http.ResponseWriter, r *http.Request) {
	did, err := chiInt(r, "did")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "域名 id 非法")
		return
	}
	existing, err := db.GetDomain(did)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取域名失败")
		return
	}
	if existing == nil {
		writeErr(w, http.StatusNotFound, "域名不存在")
		return
	}
	data, err := decodeMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	d, err := db.UpdateDomain(did, data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, toMap(*d))
}

func (s *Server) handleDeleteDomain(w http.ResponseWriter, r *http.Request) {
	did, err := chiInt(r, "did")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "域名 id 非法")
		return
	}
	existing, err := db.GetDomain(did)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取域名失败")
		return
	}
	if existing == nil {
		writeErr(w, http.StatusNotFound, "域名不存在")
		return
	}
	if err := db.DeleteDomain(did); err != nil {
		writeErr(w, http.StatusInternalServerError, "删除域名失败")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleReorderDomains(w http.ResponseWriter, r *http.Request) {
	ids, err := parseReorder(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	for i, id := range ids {
		if _, err := db.UpdateDomain(id, map[string]interface{}{"priority": int64(i)}); err != nil {
			writeErr(w, http.StatusInternalServerError, "排序失败")
			return
		}
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

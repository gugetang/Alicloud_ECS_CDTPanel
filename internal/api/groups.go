package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	groups, err := db.ListGroups()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取分组失败")
		return
	}
	out := make([]map[string]interface{}, 0, len(groups))
	for _, g := range groups {
		out = append(out, s.publicGroup(g))
	}
	writeOK(w, map[string]interface{}{"groups": out})
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	data, err := decodeMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	if name, _ := data["name"].(string); name == "" {
		writeErr(w, http.StatusBadRequest, "分组名称不能为空")
		return
	}
	g, err := db.CreateGroup(data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, s.publicGroup(*g))
}

func (s *Server) handleUpdateGroup(w http.ResponseWriter, r *http.Request) {
	gid, err := chiInt(r, "gid")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "分组 id 非法")
		return
	}
	data, err := decodeMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	existing, err := db.GetGroup(gid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取分组失败")
		return
	}
	if existing == nil {
		writeErr(w, http.StatusNotFound, "分组不存在")
		return
	}
	g, err := db.UpdateGroup(gid, data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, s.publicGroup(*g))
}

func (s *Server) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	gid, err := chiInt(r, "gid")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "分组 id 非法")
		return
	}
	existing, err := db.GetGroup(gid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取分组失败")
		return
	}
	if existing == nil {
		writeErr(w, http.StatusNotFound, "分组不存在")
		return
	}
	if err := db.DeleteGroup(gid); err != nil {
		if errors.Is(err, db.ErrGroupHasDomains) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, "删除分组失败")
		return
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleReorderGroups(w http.ResponseWriter, r *http.Request) {
	ids, err := parseReorder(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	for i, id := range ids {
		if _, err := db.UpdateGroup(id, map[string]interface{}{"priority": int64(i)}); err != nil {
			writeErr(w, http.StatusInternalServerError, "排序失败")
			return
		}
	}
	writeOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleBindDomain(w http.ResponseWriter, r *http.Request) {
	gid, err := chiInt(r, "gid")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "分组 id 非法")
		return
	}
	g, err := db.GetGroup(gid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取分组失败")
		return
	}
	if g == nil {
		writeErr(w, http.StatusNotFound, "分组不存在")
		return
	}
	data, err := decodeMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请求体非法")
		return
	}
	var did int64
	switch v := data["domain_id"].(type) {
	case float64:
		did = int64(v)
	case string:
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			did = n
		}
	}
	if did == 0 {
		// Fall back to lookup by domain name.
		if name, _ := data["domain"].(string); name != "" {
			domains, _ := db.ListDomains()
			for _, d := range domains {
				if d.Name == name {
					did = d.ID
					break
				}
			}
		}
	}
	if did == 0 {
		writeErr(w, http.StatusBadRequest, "缺少 domain_id")
		return
	}
	d, err := db.GetDomain(did)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取域名失败")
		return
	}
	if d == nil {
		writeErr(w, http.StatusNotFound, "域名不存在")
		return
	}
	bound, err := db.BindDomainToGroup(did, gid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "绑定域名失败")
		return
	}
	writeOK(w, toMap(*bound))
}

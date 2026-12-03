package api

import (
	"fmt"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// TestKickOutMember reproduces the reported bug: kicking a member out of
// a group via PUT /api/accounts/{id} {group_ids: [...]} must clear the
// membership everywhere — account_groups rows, accounts.group_id, and
// the derived status (gray dot / 离队). Python parity: app/db.py
// set_account_groups() sets accounts.group_id to the first remaining
// group, or NULL when none remain.
func TestKickOutMember(t *testing.T) {
	_, h := testServer(t)
	rec := doReq(t, h, "POST", "/api/auth/setup", map[string]string{"password": "secret123"}, "")
	token := decode(t, rec)["token"].(string)

	// Group 1 is the seeded default group; create group 2.
	rec = doReq(t, h, "POST", "/api/groups", map[string]interface{}{"name": "G2"}, token)
	if rec.Code != 201 {
		t.Fatalf("create group 2 = %d, %s", rec.Code, rec.Body.String())
	}
	g2 := int64(decode(t, rec)["id"].(float64))

	// Account A in group 1 only, Running with traffic: queued (yellow).
	rec = doReq(t, h, "POST", "/api/accounts", map[string]interface{}{
		"name": "HK-A", "group_id": float64(1),
		"instance_status": "Running", "traffic_used_gb": float64(100),
	}, token)
	if rec.Code != 201 {
		t.Fatalf("create account = %d, %s", rec.Code, rec.Body.String())
	}
	aid := int64(decode(t, rec)["id"].(float64))
	acc := decode(t, rec)
	if acc["status_dot"] != "yellow" {
		t.Fatalf("入组前 status_dot = %v, 期望 yellow（排队中）", acc["status_dot"])
	}

	// Kick A out of group 1 (its only group) — the exact frontend
	// payload: group_ids becomes [].
	rec = doReq(t, h, "PUT", fmt.Sprintf("/api/accounts/%d", aid),
		map[string]interface{}{"group_ids": []interface{}{}}, token)
	if rec.Code != 200 {
		t.Fatalf("kick out = %d, %s", rec.Code, rec.Body.String())
	}
	acc = decode(t, rec)
	if gids, _ := acc["group_ids"].([]interface{}); len(gids) != 0 {
		t.Fatalf("踢出后 group_ids = %v, 期望空", acc["group_ids"])
	}
	if acc["group_id"] != nil {
		t.Fatalf("踢出后 group_id = %v, 期望 null", acc["group_id"])
	}
	if acc["status_dot"] != "gray" || acc["status_label"] != "离队" {
		t.Fatalf("踢出后 status_dot/status_label = %v/%v, 期望 gray/离队",
			acc["status_dot"], acc["status_label"])
	}
	// DB must agree: relation rows gone AND primary group_id cleared.
	row, _ := db.GetAccount(aid)
	if row.GroupID != nil {
		t.Fatalf("DB accounts.group_id = %v, 期望 NULL", *row.GroupID)
	}
	if gids, _ := db.GetAccountGroupIDs(aid); len(gids) != 0 {
		t.Fatalf("DB account_groups = %v, 期望空", gids)
	}

	// Kick A out of group 2 into group 1, then out of group 1 into
	// group 2: primary group must follow the first remaining group.
	rec = doReq(t, h, "PUT", fmt.Sprintf("/api/accounts/%d", aid),
		map[string]interface{}{"group_ids": []interface{}{float64(g2)}}, token)
	if rec.Code != 200 {
		t.Fatalf("加入 G2 = %d, %s", rec.Code, rec.Body.String())
	}
	acc = decode(t, rec)
	if acc["group_id"] != float64(g2) {
		t.Fatalf("加入 G2 后 group_id = %v, 期望 %d", acc["group_id"], g2)
	}
	if acc["status_dot"] != "yellow" {
		t.Fatalf("加入 G2 后 status_dot = %v, 期望 yellow", acc["status_dot"])
	}
	rec = doReq(t, h, "PUT", fmt.Sprintf("/api/accounts/%d", aid),
		map[string]interface{}{"group_ids": []interface{}{float64(1)}}, token)
	if rec.Code != 200 {
		t.Fatalf("回 G1 = %d, %s", rec.Code, rec.Body.String())
	}
	if decode(t, rec)["group_id"] != float64(1) {
		t.Fatalf("回 G1 后 group_id = %v, 期望 1", decode(t, rec)["group_id"])
	}

	// Unknown group must be rejected (Python: _check_group_exists -> 400),
	// not silently accepted with a 200.
	rec = doReq(t, h, "PUT", fmt.Sprintf("/api/accounts/%d", aid),
		map[string]interface{}{"group_ids": []interface{}{float64(99)}}, token)
	if rec.Code != 400 {
		t.Fatalf("不存在的分组 group_ids = %d, 期望 400", rec.Code)
	}
	if gids, _ := db.GetAccountGroupIDs(aid); len(gids) != 1 || gids[0] != 1 {
		t.Fatalf("非法踢出后 DB account_groups = %v, 期望 [1]", gids)
	}

	// Public status must also show the kicked-out account as left-group.
	rec = doReq(t, h, "PUT", fmt.Sprintf("/api/accounts/%d", aid),
		map[string]interface{}{"group_ids": []interface{}{}}, token)
	if rec.Code != 200 {
		t.Fatalf("再次踢出 = %d, %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/public/status", nil, "")
	pub := decode(t, rec)
	accts, _ := pub["accounts"].([]interface{})
	if len(accts) != 1 {
		t.Fatalf("public accounts = %d, 期望 1", len(accts))
	}
	pa, _ := accts[0].(map[string]interface{})
	if pa["status_dot"] != "gray" || pa["status_label"] != "离队" {
		t.Fatalf("公开状态 status_dot/status_label = %v/%v, 期望 gray/离队",
			pa["status_dot"], pa["status_label"])
	}
	// 前端汇总计数从各账户 status_dot 现算（与 public_status_test 一致）。
	left := 0
	for _, x := range accts {
		m, _ := x.(map[string]interface{})
		if m["status_label"] == "离队" {
			left++
		}
	}
	if left != 1 {
		t.Fatalf("公开状态汇总离队数 = %d, 期望 1", left)
	}
}

package api

import (
	"strings"
	"testing"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// TestPublicStatusTrafficCostDots covers the full per-account status
// matrix from Python _public_account / _build_status_payload, the
// monthly traffic + cost totals, and the scheduler block the overview
// page reads for its API-frequency label.
//
// Seed (mirrors the live 2026-12-03 deployment, plus one account per
// extra status branch):
//
//	A    Running, group 2, traffic 1.5/200, billing 0.057629 USD -> queued (yellow), rank 1
//	C    Running, group 2, traffic 1.4/200, billing 0.0535 USD, serving premium.kadi.eu.org -> online (green)
//	B    Stopped, traffic nil, billing 0.075027 USD, no group -> stopped (red)
//	SWAS Running, no group, traffic 0.0/500, billing 0 USD -> left-group (gray)
//	E    Running, group 2, traffic 196/200 (98% >= 95% threshold) -> evicted (gray)
//	U    Running, group 2, traffic nil -> unknown (gray)
//	N    Running, group 2, traffic 1.0, ddns_enabled=0 -> not-participating (gray)
//	S    Starting, group 2, traffic nil -> starting (green_pulse)
//	T    Stopping, group 2, traffic nil -> stopping (red_pulse)
//	O    instance_status "Error", group 2, traffic nil -> offline (red)
//
// Totals: traffic known for A/C/SWAS/E/N = 1.5+1.4+0+196+1.0 = 199.9,
// known = 5, total = 10; cost USD = 0.057629+0.0535+0.075027+0+0.01+0.02
// = 0.216156.
func TestPublicStatusTrafficCostDots(t *testing.T) {
	_, h := testServer(t)
	if _, err := db.SetSettings(map[string]string{"api_refresh_minutes": "1"}); err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	grp, err := db.CreateGroup(map[string]interface{}{"name": "Premium", "switch_mode": "dynamic"})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	mkAcc := func(name, region, iid, ip string, quota float64, traffic *float64, billing *float64, status string, groupID interface{}, ddns int64) int64 {
		data := map[string]interface{}{
			"name": name, "region": region, "instance_id": iid, "public_ip": ip,
			"quota_gb": quota, "instance_status": status,
			"access_key_id": "LTAItest", "access_key_secret_enc": "",
			"group_id": groupID, "ddns_enabled": ddns,
		}
		if traffic != nil {
			data["traffic_used_gb"] = *traffic
		}
		if billing != nil {
			data["billing_month_cost"] = *billing
			data["billing_currency"] = "USD"
		}
		a, err := db.CreateAccount(data)
		if err != nil {
			t.Fatalf("CreateAccount %s: %v", name, err)
		}
		return a.ID
	}
	f := func(v float64) *float64 { return &v }
	idA := mkAcc("Alicloud-HK-CDT-A", "cn-hongkong", "i-j6ccopaaa111", "47.238.1.1", 200, f(1.5), f(0.057629), "Running", grp.ID, 1)
	idC := mkAcc("Alicloud-HK-CDT-C", "cn-hongkong", "i-j6cfwa796x111", "8.218.1.1", 200, f(1.4), f(0.0535), "Running", grp.ID, 1)
	idB := mkAcc("Alicloud-HK-CDT-B", "cn-hongkong", "i-j6cgmety1z111", "", 200, nil, f(0.075027), "Stopped", nil, 1)
	idK := mkAcc("Alicloud-SWAS-KR", "ap-northeast-2", "3eeeb2abc111", "8.220.1.1", 500, f(0.0), f(0.0), "Running", nil, 1)
	idE := mkAcc("Alicloud-HK-CDT-E", "cn-hongkong", "i-j6evict11111", "47.238.1.2", 200, f(196.0), f(0.01), "Running", grp.ID, 1)
	idU := mkAcc("Alicloud-HK-CDT-U", "cn-hongkong", "i-j6unkn111111", "47.238.1.3", 200, nil, nil, "Running", grp.ID, 1)
	idN := mkAcc("Alicloud-HK-CDT-N", "cn-hongkong", "i-j6nopart1111", "47.238.1.4", 200, f(1.0), f(0.02), "Running", grp.ID, 0)
	idS := mkAcc("Alicloud-HK-CDT-S", "cn-hongkong", "i-j6start11111", "47.238.1.5", 200, nil, nil, "Starting", grp.ID, 1)
	idT := mkAcc("Alicloud-HK-CDT-T", "cn-hongkong", "i-j6stop111111", "47.238.1.6", 200, nil, nil, "Stopping", grp.ID, 1)
	idO := mkAcc("Alicloud-HK-CDT-O", "cn-hongkong", "i-j6error11111", "47.238.1.7", 200, nil, nil, "Error", grp.ID, 1)
	// B and SWAS-KR belong to no group (Python: group_ids == [] -> left-group
	// for a Running instance; B is Stopped so the stopped branch wins).
	for _, id := range []int64{idB, idK} {
		if err := db.SetAccountGroups(id, []int64{}); err != nil {
			t.Fatalf("SetAccountGroups: %v", err)
		}
		if _, err := db.UpdateAccount(id, map[string]interface{}{"group_id": nil}); err != nil {
			t.Fatalf("UpdateAccount group_id: %v", err)
		}
	}
	dom, err := db.CreateDomain(map[string]interface{}{
		"name": "premium.kadi.eu.org", "zone": "kadi.eu.org",
		"record_type": "A", "current_account_id": idC, "current_ip": "8.218.1.1",
		"group_id": grp.ID, "enabled": 1,
	})
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	_ = dom

	rec := doReq(t, h, "GET", "/api/public/status", nil, "")
	if rec.Code != 200 {
		t.Fatalf("public status = %d, %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "LTAItest") || strings.Contains(body, "47.238.1.1") || strings.Contains(body, "i-j6ccopaaa111") {
		t.Fatalf("public status leaks secrets / full IP / full instance id")
	}
	pub := decode(t, rec)

	// Totals: traffic, cost, counts, scheduler block (API frequency).
	if pub["total_used_gb"] != 199.9 {
		t.Errorf("total_used_gb = %v, want 199.9", pub["total_used_gb"])
	}
	if pub["accounts_known"] != float64(5) {
		t.Errorf("accounts_known = %v, want 5", pub["accounts_known"])
	}
	if pub["accounts_total"] != float64(10) {
		t.Errorf("accounts_total = %v, want 10", pub["accounts_total"])
	}
	tc, _ := pub["total_cost"].(map[string]interface{})
	if tc == nil || tc["USD"] != 0.216156 {
		t.Errorf("total_cost = %v, want {USD: 0.216156}", pub["total_cost"])
	}
	sch, _ := pub["scheduler"].(map[string]interface{})
	if sch == nil {
		t.Fatalf("scheduler block missing from public status")
	}
	if sch["api_refresh_minutes"] != float64(1) {
		t.Errorf("scheduler.api_refresh_minutes = %v, want 1 (backend setting, not the frontend fallback 5)", sch["api_refresh_minutes"])
	}
	if sch["paused"] != false {
		t.Errorf("scheduler.paused = %v, want false", sch["paused"])
	}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	if pub["month"] != time.Now().In(loc).Format("2006-01") {
		t.Errorf("month = %v, want current month", pub["month"])
	}
	if _, ok := pub["settings"]; !ok {
		t.Errorf("settings block missing from public status")
	}

	accs, _ := pub["accounts"].([]interface{})
	if len(accs) != 10 {
		t.Fatalf("accounts = %d, want 10", len(accs))
	}
	byName := map[string]map[string]interface{}{}
	for _, x := range accs {
		m, _ := x.(map[string]interface{})
		byName[m["name"].(string)] = m
	}
	want := map[string]struct {
		dot, label string
		rank       interface{}
		serving    bool
		traffic    interface{}
		quota      float64
		rate       interface{}
		billing    interface{}
	}{
		"Alicloud-HK-CDT-A": {"yellow", "排队中", float64(1), false, 1.5, 200, 0.75, 0.057629},
		"Alicloud-HK-CDT-C": {"green", "在线", nil, true, 1.4, 200, 0.7, 0.0535},
		"Alicloud-HK-CDT-B": {"red", "已停机", nil, false, nil, 200, nil, 0.075027},
		"Alicloud-SWAS-KR":  {"gray", "离队", nil, false, 0.0, 500, 0.0, 0.0},
		"Alicloud-HK-CDT-E": {"gray", "已跳出", nil, false, 196.0, 200, 98.0, 0.01},
		"Alicloud-HK-CDT-U": {"gray", "未知", nil, false, nil, 200, nil, nil},
		"Alicloud-HK-CDT-N": {"gray", "未参与", nil, false, 1.0, 200, 0.5, 0.02},
		"Alicloud-HK-CDT-S": {"green_pulse", "启动中", nil, false, nil, 200, nil, nil},
		"Alicloud-HK-CDT-T": {"red_pulse", "停止中", nil, false, nil, 200, nil, nil},
		"Alicloud-HK-CDT-O": {"red", "离线", nil, false, nil, 200, nil, nil},
	}
	for name, w := range want {
		a, ok := byName[name]
		if !ok {
			t.Errorf("account %s missing from public status", name)
			continue
		}
		if a["status_dot"] != w.dot {
			t.Errorf("%s status_dot = %v, want %s", name, a["status_dot"], w.dot)
		}
		if a["status_label"] != w.label {
			t.Errorf("%s status_label = %v, want %s", name, a["status_label"], w.label)
		}
		if a["queue_rank"] != w.rank {
			t.Errorf("%s queue_rank = %v, want %v", name, a["queue_rank"], w.rank)
		}
		if a["serving"] != w.serving {
			t.Errorf("%s serving = %v, want %v", name, a["serving"], w.serving)
		}
		if a["traffic_used_gb"] != w.traffic {
			t.Errorf("%s traffic_used_gb = %v, want %v", name, a["traffic_used_gb"], w.traffic)
		}
		if a["quota_gb"] != w.quota {
			t.Errorf("%s quota_gb = %v, want %v", name, a["quota_gb"], w.quota)
		}
		if a["usage_rate"] != w.rate {
			t.Errorf("%s usage_rate = %v, want %v", name, a["usage_rate"], w.rate)
		}
		if a["billing_month_cost"] != w.billing {
			t.Errorf("%s billing_month_cost = %v, want %v", name, a["billing_month_cost"], w.billing)
		}
		if a["status_detail"] == "" || a["status_detail"] == nil {
			t.Errorf("%s status_detail is empty", name)
		}
	}
	// Serving domain + masking.
	if c := byName["Alicloud-HK-CDT-C"]; c["serving_domain"] != "premium.kadi.eu.org" {
		t.Errorf("C serving_domain = %v, want premium.kadi.eu.org", c["serving_domain"])
	}
	if a := byName["Alicloud-HK-CDT-A"]; a["public_ip"] != "47.238.*.*" {
		t.Errorf("A public_ip = %v, want masked 47.238.*.*", a["public_ip"])
	}
	// Frontend summary counts, computed exactly like App.tsx does.
	green, yellow, left, stop := 0, 0, 0, 0
	for _, x := range accs {
		m, _ := x.(map[string]interface{})
		switch m["status_dot"] {
		case "green":
			green++
		case "yellow":
			yellow++
		case "red", "red_pulse":
			stop++
		}
		if m["evicted"] == true || m["status_label"] == "离队" {
			left++
		}
	}
	if green != 1 || yellow != 1 || left != 2 || stop != 3 {
		t.Errorf("summary counts online/queued/left/stopped = %d/%d/%d/%d, want 1/1/2/3", green, yellow, left, stop)
	}
	_ = idA
	_ = idB
	_ = idK
	_ = idE
	_ = idU
	_ = idN
	_ = idS
	_ = idT
	_ = idO
}

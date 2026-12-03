package api

import (
	"fmt"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
)

// H-C4: replace-eip failures are 400 (Python) with the message as-is,
// and success returns the flat account row + old_ip/new_ip/
// dns_domains/warning (no ok/account wrapper).
func TestHighC4ReplaceEIPHandlerShape(t *testing.T) {
	s, h := testServer(t)
	token := setupToken(t, h, "10.0.0.1")
	a, err := db.CreateAccount(map[string]interface{}{"name": "A1"})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAliyun{replaceErr: fmt.Errorf("更换 EIP 失败：解绑旧 EIP 失败；新 EIP 已释放；旧 EIP 1.1.1.1 未动，实例仍使用旧 IP")}
	s.Aliyun = fake
	rec := doReqIP(t, h, "POST", fmt.Sprintf("/api/accounts/%d/replace-eip", a.ID), map[string]interface{}{}, token, "10.0.0.1")
	if rec.Code != 400 {
		t.Fatalf("replace-eip failure = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["detail"] != "更换 EIP 失败：解绑旧 EIP 失败；新 EIP 已释放；旧 EIP 1.1.1.1 未动，实例仍使用旧 IP" {
		t.Fatalf("detail = %v, want the error as-is (no extra prefix)", body["detail"])
	}
	fake.replaceErr = nil
	fake.replaceRes = map[string]interface{}{
		"old_ip": "1.1.1.1", "new_ip": "2.2.2.2",
		"dns_domains": []string{"a.example.com"}, "warning": "",
	}
	rec = doReqIP(t, h, "POST", fmt.Sprintf("/api/accounts/%d/replace-eip", a.ID), map[string]interface{}{}, token, "10.0.0.1")
	if rec.Code != 200 {
		t.Fatalf("replace-eip success = %d: %s", rec.Code, rec.Body.String())
	}
	out := decode(t, rec)
	if _, ok := out["ok"]; ok {
		t.Fatalf("success response must not have an ok wrapper: %v", out)
	}
	if _, ok := out["account"]; ok {
		t.Fatalf("success response must not have an account wrapper: %v", out)
	}
	if out["old_ip"] != "1.1.1.1" || out["new_ip"] != "2.2.2.2" || out["name"] != "A1" {
		t.Fatalf("flat row wrong: %v", out)
	}
}

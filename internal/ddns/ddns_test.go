package ddns

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// cfFake simulates the Cloudflare v4 API surface Sync uses.
type cfFake struct {
	mu sync.Mutex

	zoneID    string // "zone-1"
	zoneFound bool
	content   string // current record content
	multi     bool   // find_record returns two records
	stale     bool   // PUT succeeds but reads still return the old content

	puts        int
	zoneQueries []string // zone names asked in /zones?name=
	zoneCalls   int
	recordGets  int
}

func (f *cfFake) record() DNSRecord {
	return DNSRecord{ID: "rec-1", Name: "www.example.com", Type: "A", Content: f.content, TTL: 1}
}

func (f *cfFake) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *cfFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/client/v4/zones":
		f.zoneCalls++
		name := r.URL.Query().Get("name")
		f.zoneQueries = append(f.zoneQueries, name)
		var zones []cfZone
		if f.zoneFound {
			zones = []cfZone{{ID: f.zoneID, Name: name}}
		}
		f.writeJSON(w, map[string]any{"success": true, "result": zones})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/dns_records"):
		var recs []DNSRecord
		if f.content != "" {
			if f.multi {
				recs = []DNSRecord{f.record(), {ID: "rec-2", Name: "www.example.com", Type: "A", Content: "3.3.3.3", TTL: 1}}
			} else {
				recs = []DNSRecord{f.record()}
			}
		}
		f.writeJSON(w, map[string]any{"success": true, "result": recs})
	case r.Method == http.MethodGet && strings.Contains(path, "/dns_records/"):
		f.recordGets++
		f.writeJSON(w, map[string]any{"success": true, "result": f.record()})
	case r.Method == http.MethodPut && strings.Contains(path, "/dns_records/"):
		f.puts++
		var payload struct {
			Content string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if !f.stale {
			f.content = payload.Content
		}
		f.writeJSON(w, map[string]any{"success": true, "result": f.record()})
	default:
		w.WriteHeader(http.StatusNotFound)
		f.writeJSON(w, map[string]any{"success": false, "errors": []any{map[string]any{"message": "not found"}}})
	}
}

func newTestClient(f *cfFake) (*CloudflareClient, *httptest.Server) {
	srv := httptest.NewServer(f)
	c := NewClient("test-token")
	c.BaseURL = srv.URL + "/client/v4"
	return c, srv
}

func newFake(content string) *cfFake {
	return &cfFake{zoneID: "zone-1", zoneFound: true, content: content}
}

func TestSyncUnchanged(t *testing.T) {
	f := newFake("1.2.3.4")
	c, srv := newTestClient(f)
	defer srv.Close()
	res := c.Sync("www.example.com", "", "1.2.3.4", "A", 1, false, nil)
	if res.Status != StatusUnchanged {
		t.Fatalf("status = %q, want unchanged (%+v)", res.Status, res)
	}
	if res.Changed || f.puts != 0 {
		t.Fatalf("unchanged 时不应发 PUT：changed=%v puts=%d", res.Changed, f.puts)
	}
	if res.Previous != "1.2.3.4" || res.IP != "1.2.3.4" || res.ZoneID != "zone-1" || res.RecordID != "rec-1" {
		t.Fatalf("结果字段不对：%+v", res)
	}
}

func TestSyncInvalidIP(t *testing.T) {
	f := newFake("1.2.3.4")
	c, srv := newTestClient(f)
	defer srv.Close()
	res := c.Sync("www.example.com", "", "not-an-ip", "A", 1, false, nil)
	if res.Status != StatusInvalidIP {
		t.Fatalf("status = %q, want invalid_ip", res.Status)
	}
	if f.zoneCalls != 0 || f.puts != 0 {
		t.Fatalf("invalid_ip 时不应调 API：zoneCalls=%d puts=%d", f.zoneCalls, f.puts)
	}
	for _, bad := range []string{"", "999.1.1.1", "1.2.3", "1.2.3.4.5"} {
		if got := c.Sync("www.example.com", "", bad, "A", 1, false, nil); got.Status != StatusInvalidIP {
			t.Errorf("Sync(%q) status = %q, want invalid_ip", bad, got.Status)
		}
	}
}

func TestSyncNoRecord(t *testing.T) {
	f := newFake("") // no record exists
	c, srv := newTestClient(f)
	defer srv.Close()
	res := c.Sync("www.example.com", "", "1.2.3.4", "A", 1, false, nil)
	if res.Status != StatusNoRecord {
		t.Fatalf("status = %q, want no_record", res.Status)
	}
	if f.puts != 0 {
		t.Fatalf("no_record 时不应发 PUT：puts=%d", f.puts)
	}
}

func TestLookupIPFound(t *testing.T) {
	c, srv := newTestClient(newFake("8.218.186.15"))
	defer srv.Close()
	ip, found, err := c.LookupIP("www.example.com", "", "A", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !found || ip != "8.218.186.15" {
		t.Errorf("LookupIP = %q, %v, want 8.218.186.15, true", ip, found)
	}
}

func TestLookupIPMissing(t *testing.T) {
	c, srv := newTestClient(newFake(""))
	defer srv.Close()
	ip, found, err := c.LookupIP("www.example.com", "", "A", nil)
	if err != nil {
		t.Fatal(err)
	}
	if found || ip != "" {
		t.Errorf("LookupIP = %q, %v, want \"\", false", ip, found)
	}
}

func TestSyncSynced(t *testing.T) {
	f := newFake("1.1.1.1")
	c, srv := newTestClient(f)
	defer srv.Close()
	res := c.Sync("www.example.com", "", "2.2.2.2", "A", 1, false, nil)
	if res.Status != StatusSynced {
		t.Fatalf("status = %q, want synced (%+v)", res.Status, res)
	}
	if !res.Changed || res.Previous != "1.1.1.1" || res.IP != "2.2.2.2" {
		t.Fatalf("结果字段不对：%+v", res)
	}
	if f.puts != 1 || f.content != "2.2.2.2" {
		t.Fatalf("PUT 应发一次并更新内容：puts=%d content=%q", f.puts, f.content)
	}
}

func TestSyncFailedVerify(t *testing.T) {
	f := newFake("1.1.1.1")
	f.stale = true // PUT 成功，但回读仍是旧值
	c, srv := newTestClient(f)
	defer srv.Close()
	res := c.Sync("www.example.com", "", "2.2.2.2", "A", 1, false, nil)
	if res.Status != StatusFailed {
		t.Fatalf("status = %q, want failed (%+v)", res.Status, res)
	}
	if !strings.Contains(res.Detail, "回读不一致") {
		t.Fatalf("detail 应说明回读不一致：%q", res.Detail)
	}
	if f.puts != 1 {
		t.Fatalf("PUT 应已发出：puts=%d", f.puts)
	}
}

func TestSyncConflict(t *testing.T) {
	f := newFake("1.1.1.1")
	f.multi = true
	c, srv := newTestClient(f)
	defer srv.Close()
	res := c.Sync("www.example.com", "", "2.2.2.2", "A", 1, false, nil)
	if res.Status != StatusConflict {
		t.Fatalf("status = %q, want conflict (%+v)", res.Status, res)
	}
	if f.puts != 0 {
		t.Fatalf("conflict 时不应发 PUT：puts=%d", f.puts)
	}
}

func TestSyncFailedZoneNotFound(t *testing.T) {
	f := newFake("1.1.1.1")
	f.zoneFound = false
	c, srv := newTestClient(f)
	defer srv.Close()
	res := c.Sync("www.example.com", "", "2.2.2.2", "A", 1, false, nil)
	if res.Status != StatusFailed {
		t.Fatalf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Detail, "Zone 未找到") {
		t.Fatalf("detail 应说明 Zone 未找到：%q", res.Detail)
	}
}

// TestDeriveZoneBareDomain: 裸域名 example.com 查 Zone 时用域名本身，
// 而不是去首段后剩下的 "com"（M-后端-15）。
func TestDeriveZoneBareDomain(t *testing.T) {
	if got := DeriveZone("example.com"); got != "example.com" {
		t.Fatalf("DeriveZone(example.com) = %q, want example.com", got)
	}
	if got := DeriveZone("www.example.com"); got != "example.com" {
		t.Fatalf("DeriveZone(www.example.com) = %q, want example.com", got)
	}
	if got := DeriveZone("a.b.example.com"); got != "b.example.com" {
		t.Fatalf("DeriveZone(a.b.example.com) = %q, want b.example.com", got)
	}
	f := newFake("1.1.1.1")
	c, srv := newTestClient(f)
	defer srv.Close()
	// 注意：fake 的 record name 是 www.example.com，这里只校验 zone 查询名。
	res := c.Sync("example.com", "", "2.2.2.2", "A", 1, false, nil)
	if len(f.zoneQueries) != 1 || f.zoneQueries[0] != "example.com" {
		t.Fatalf("裸域名应以 example.com 查 Zone，实际查询：%v（res=%+v）", f.zoneQueries, res)
	}
}

// TestSyncCachedFastPath: cached zone_id/record_id 命中时不调 /zones 发现。
func TestSyncCachedFastPath(t *testing.T) {
	f := newFake("1.1.1.1")
	c, srv := newTestClient(f)
	defer srv.Close()
	cached := map[string]string{"zone_id": "zone-1", "record_id": "rec-1"}
	res := c.Sync("www.example.com", "", "2.2.2.2", "A", 1, false, cached)
	if res.Status != StatusSynced {
		t.Fatalf("status = %q, want synced (%+v)", res.Status, res)
	}
	if f.zoneCalls != 0 {
		t.Fatalf("缓存命中时不应调 /zones：zoneCalls=%d", f.zoneCalls)
	}
	if f.recordGets == 0 {
		t.Fatal("缓存命中时应按 ID 取记录")
	}
}

// TestGetRecordErrorReturnsNil: 记录接口异常时返回 nil，不抛错。
func TestGetRecordErrorReturnsNil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"success":false,"errors":[{"message":"boom"}]}`)
	}))
	defer srv.Close()
	c := NewClient("test-token")
	c.BaseURL = srv.URL + "/client/v4"
	if got := c.GetRecord("zone-1", "rec-1"); got != nil {
		t.Fatalf("GetRecord 出错时应返回 nil，got %+v", got)
	}
}

// TestFindRecordMultipleReturnsError: 同名多条直接抛错（Sync 侧映射为 conflict）。
func TestFindRecordMultipleReturnsError(t *testing.T) {
	f := newFake("1.1.1.1")
	f.multi = true
	c, srv := newTestClient(f)
	defer srv.Close()
	if _, err := c.FindRecord("zone-1", "www.example.com", "A"); err == nil {
		t.Fatal("同名多条时期望 FindRecord 报错")
	}
}

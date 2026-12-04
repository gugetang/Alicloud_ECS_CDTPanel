package aliyun

import (
	"bytes"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestClient(rt http.RoundTripper) *AliyunClient {
	c := NewClient("testid", "testsecret", "cn-hongkong", "i-test123")
	c.HTTPClient = &http.Client{Transport: rt}
	c.nowFn = func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) }
	c.nonceFn = func() string { return "test-nonce" }
	return c
}

var fixedTime = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func signTestParams() map[string]string {
	return map[string]string{
		"RegionId":    "cn-hongkong",
		"InstanceIds": `["i-abc"]`,
	}
}

// TestSignParamsReproducibleAndKnownVector: fixed parameters produce a
// reproducible signature, and it matches an independently computed
// HMAC-SHA1 vector (Signature=8xi5TX2necLoD2Ebrpm492ICGDs=).
func TestSignParamsReproducibleAndKnownVector(t *testing.T) {
	first := signParams("testid", "testsecret", "DescribeInstances", "2014-05-26",
		signTestParams(), fixedTime, "fixed-nonce-123")
	if first["Signature"] == "" {
		t.Fatal("Signature 为空")
	}
	if got := first["Signature"]; got != "8xi5TX2necLoD2Ebrpm492ICGDs=" {
		t.Fatalf("签名与已知向量不符：got %s", got)
	}
	if first["Format"] != "JSON" || first["SignatureMethod"] != "HMAC-SHA1" ||
		first["SignatureVersion"] != "1.0" || first["Timestamp"] != "2026-12-03T10:00:00Z" ||
		first["SignatureNonce"] != "fixed-nonce-123" || first["Action"] != "DescribeInstances" {
		t.Fatalf("公共参数不对：%v", first)
	}
	second := signParams("testid", "testsecret", "DescribeInstances", "2014-05-26",
		signTestParams(), fixedTime, "fixed-nonce-123")
	if second["Signature"] != first["Signature"] {
		t.Fatalf("固定参数下签名不可复现：%s vs %s", first["Signature"], second["Signature"])
	}
}

// TestSignParamsOrderIndependent: signing sorts parameters, so the same
// logical parameters always yield the same signature regardless of Go
// map iteration order.
func TestSignParamsOrderIndependent(t *testing.T) {
	var want string
	for i := 0; i < 20; i++ {
		got := signParams("testid", "testsecret", "DescribeInstances", "2014-05-26",
			signTestParams(), fixedTime, "fixed-nonce-123")["Signature"]
		if i == 0 {
			want = got
		} else if got != want {
			t.Fatalf("第 %d 次签名不同：%s vs %s", i, got, want)
		}
	}
}

func TestPercentEncode(t *testing.T) {
	cases := map[string]string{
		"a b":                  "a%20b",
		"~":                    "~",
		"*":                    "%2A",
		"/":                    "%2F",
		"a+b":                  "a%2Bb",
		`["i-abc"]`:            "%5B%22i-abc%22%5D",
		"2026-12-03T10:00:00Z": "2026-12-03T10%3A00%3A00Z",
		"中文":                   "%E4%B8%AD%E6%96%87",
		"a&b=c":                "a%26b%3Dc",
	}
	for in, want := range cases {
		if got := percentEncode(in); got != want {
			t.Errorf("percentEncode(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAllocateEIPBandwidthFallback: 5000/2000 报 SaleValidate 时降档，
// 1000 成功；同时校验请求里 Bandwidth 参数的顺序。
func TestAllocateEIPBandwidthFallback(t *testing.T) {
	var tried []string
	var actions []string
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		actions = append(actions, q.Get("Action"))
		tried = append(tried, q.Get("Bandwidth"))
		switch q.Get("Bandwidth") {
		case "5000", "2000":
			return jsonResp(400, `{"Code":"SaleValidate.BandwidthExceeded","Message":"bandwidth not available"}`), nil
		default:
			return jsonResp(200, `{"AllocationId":"eip-abc","EipAddress":"1.2.3.4","RequestId":"r1"}`), nil
		}
	}))
	alloc, err := c.AllocateEIP(0)
	if err != nil {
		t.Fatalf("AllocateEIP 失败：%v", err)
	}
	if alloc.AllocationID != "eip-abc" || alloc.IP != "1.2.3.4" {
		t.Fatalf("返回不对：%+v", alloc)
	}
	if len(tried) != 3 || tried[0] != "5000" || tried[1] != "2000" || tried[2] != "1000" {
		t.Fatalf("降档顺序不对：%v", tried)
	}
	if actions[0] != "AllocateEipAddress" {
		t.Fatalf("Action 不对：%v", actions)
	}
}

// TestAllocateEIPNonSaleValidateAborts: 非 SaleValidate 错误不降档，
// 直接失败且只调一次。
func TestAllocateEIPNonSaleValidateAborts(t *testing.T) {
	calls := 0
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return jsonResp(400, `{"Code":"InvalidParameter","Message":"bad bandwidth"}`), nil
	}))
	if _, err := c.AllocateEIP(0); err == nil {
		t.Fatal("期望失败，却成功了")
	} else if !strings.Contains(err.Error(), "申请 EIP失败") { // 与 Python 原文一致：label + "失败"
		t.Fatalf("错误信息不对：%v", err)
	}
	if calls != 1 {
		t.Fatalf("期望只调 1 次，实际 %d 次", calls)
	}
}

// TestGetTrafficGB: TrafficDetails[].Traffic 求和并换算 GiB。
func TestGetTrafficGB(t *testing.T) {
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("Action") != "ListCdtInternetTraffic" {
			t.Errorf("Action 不对：%s", r.URL.Query().Get("Action"))
		}
		return jsonResp(200, `{"TrafficDetails":[{"Traffic":1073741824},{"Traffic":536870912},{"Traffic":0}],"RequestId":"r1"}`), nil
	}))
	gb, err := c.GetTrafficGB()
	if err != nil {
		t.Fatalf("GetTrafficGB 失败：%v", err)
	}
	if gb != 1.5 {
		t.Fatalf("流量不对：got %v, want 1.5", gb)
	}
}

// TestGetTrafficGBEmpty: 没有明细时为 0，不报错。
func TestGetTrafficGBEmpty(t *testing.T) {
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"TrafficDetails":[],"RequestId":"r1"}`), nil
	}))
	gb, err := c.GetTrafficGB()
	if err != nil || gb != 0 {
		t.Fatalf("got %v, %v; want 0, nil", gb, err)
	}
}

// TestDoRPCStripsRequestURL: 传输层失败时错误里不再带完整签名 URL，
// 否则 BriefError 的 300 字上限全被 URL 占掉，日志里只剩一个字母
// （2026-12-04/05 线上故障：`...": r`）。重试后仍失败时调 2 次。
func TestDoRPCStripsRequestURL(t *testing.T) {
	calls := 0
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return nil, &url.Error{
			Op:  "Get",
			URL: "https://cdt.aliyuncs.com?AccessKeyId=testid&Action=ListCdtInternetTraffic&Signature=xxxx",
			Err: errors.New("read: connection reset by peer"),
		}
	}))
	_, err := c.GetTrafficGB()
	if err == nil {
		t.Fatal("期望失败，却成功了")
	}
	if strings.Contains(err.Error(), "cdt.aliyuncs.com") || strings.Contains(err.Error(), "AccessKeyId") {
		t.Fatalf("错误里仍带请求 URL：%v", err)
	}
	if !strings.Contains(err.Error(), "read: connection reset by peer") {
		t.Fatalf("真实原因丢了：%v", err)
	}
	if calls != 2 {
		t.Fatalf("期望重试后共调 2 次，实际 %d 次", calls)
	}
}

// TestGetTrafficGBRetriesOnce: 第一次传输失败、第二次成功时返回流量，
// 只调 2 次。
func TestGetTrafficGBRetriesOnce(t *testing.T) {
	calls := 0
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, &url.Error{Op: "Get", URL: "https://cdt.aliyuncs.com", Err: errors.New("read: connection reset by peer")}
		}
		return jsonResp(200, `{"TrafficDetails":[{"Traffic":1073741824}],"RequestId":"r1"}`), nil
	}))
	gb, err := c.GetTrafficGB()
	if err != nil {
		t.Fatalf("重试后仍失败：%v", err)
	}
	if gb != 1 {
		t.Fatalf("流量不对：got %v, want 1", gb)
	}
	if calls != 2 {
		t.Fatalf("期望调 2 次，实际 %d 次", calls)
	}
}

// TestDescribeInstanceEIPPriority: EipAddress 优先于 PublicIpAddress。
func TestDescribeInstanceEIPPriority(t *testing.T) {
	body := `{"Instances":{"Instance":[{"Status":"Running","EipAddress":{"IpAddress":"5.6.7.8"},"PublicIpAddress":{"IpAddress":["1.1.1.1"]},"InstanceType":"ecs.t6-c1m1.large","ZoneId":"cn-hongkong-a","RegionId":"cn-hongkong"}]},"RequestId":"r1"}`
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, body), nil
	}))
	info, err := c.DescribeInstance()
	if err != nil {
		t.Fatalf("DescribeInstance 失败：%v", err)
	}
	if info.PublicIP != "5.6.7.8" {
		t.Fatalf("应优先取 EipAddress，got %q", info.PublicIP)
	}
	if info.Status != "Running" || info.InstanceType != "ecs.t6-c1m1.large" || info.ZoneID != "cn-hongkong-a" {
		t.Fatalf("字段不对：%+v", info)
	}
}

// TestDescribeInstancePublicIPFallback: 没有 EIP 时用 PublicIpAddress[0]。
func TestDescribeInstancePublicIPFallback(t *testing.T) {
	body := `{"Instances":{"Instance":[{"Status":"Stopped","EipAddress":{},"PublicIpAddress":{"IpAddress":["9.9.9.9"]},"InstanceType":"","ZoneId":""}]},"RequestId":"r1"}`
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, body), nil
	}))
	info, err := c.DescribeInstance()
	if err != nil {
		t.Fatalf("DescribeInstance 失败：%v", err)
	}
	if info.PublicIP != "9.9.9.9" {
		t.Fatalf("应回退到 PublicIpAddress[0]，got %q", info.PublicIP)
	}
}

// TestGetNICRatesFailureReturnsNil: CMS 两端点都失败时返回 nil，不抛错。
func TestGetNICRatesFailureReturnsNil(t *testing.T) {
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResp(500, `{"Code":"Forbidden","Message":"no permission"}`), nil
	}))
	out, in := c.GetNICRates()
	if out != nil || in != nil {
		t.Fatalf("失败时应返回 (nil, nil)，got (%v, %v)", out, in)
	}
}

func TestIsSWASInstanceID(t *testing.T) {
	cases := map[string]bool{
		"3eeeb2fb1234567890abcdef12345678":     true,
		"3eeeb2fb-1234-5678-90ab-cdef12345678": true,
		"3EEEB2FB1234567890ABCDEF12345678":     true,
		"i-abc123":                             false,
		"":                                     false,
		"123":                                  false,
		"3eeeb2fb1234567890abcdef1234567":      false, // 31 位
	}
	for id, want := range cases {
		if got := IsSWASInstanceID(id); got != want {
			t.Errorf("IsSWASInstanceID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestClassifyError(t *testing.T) {
	cases := map[string]string{
		"SignatureDoesNotMatch: bad":  "auth",
		"InvalidAccessKeyId.NotFound": "auth",
		"Throttling: too many":        "throttle",
		"InsufficientInventory":       "stock",
		"connection refused":          "transient",
		"request timed out":           "transient",
		"weird unknown thing":         "other",
	}
	for msg, want := range cases {
		if got := ClassifyError(errors.New(msg)); got != want {
			t.Errorf("ClassifyError(%q) = %q, want %q", msg, got, want)
		}
	}
	if got := ClassifyError(nil); got != "other" {
		t.Errorf("ClassifyError(nil) = %q, want other", got)
	}
}

func TestBriefError(t *testing.T) {
	err := errors.New("fail Signature=abc123&AccessKeyId=AKID123&x=1")
	got := BriefError(err)
	if strings.Contains(got, "abc123") || strings.Contains(got, "AKID123") {
		t.Fatalf("密钥未脱敏：%q", got)
	}
	if !strings.Contains(got, "Signature=***") || !strings.Contains(got, "AccessKeyId=***") {
		t.Fatalf("脱敏格式不对：%q", got)
	}
	long := errors.New(strings.Repeat("x", 400))
	if got := BriefError(long); len([]rune(got)) > 300 {
		t.Fatalf("截断失败，长度 %d", len([]rune(got)))
	}
	if BriefError(nil) != "" {
		t.Fatal("BriefError(nil) 应为空")
	}
}

func TestParseRegions(t *testing.T) {
	data := map[string]any{
		"Regions": map[string]any{
			"Region": []any{
				map[string]any{"RegionId": "cn-shanghai", "LocalName": "上海", "RegionEndpoint": "ecs.cn-shanghai.aliyuncs.com"},
				map[string]any{"RegionId": "cn-hongkong", "LocalName": "中国香港", "RegionEndpoint": "ecs.cn-hongkong.aliyuncs.com"},
				map[string]any{"RegionId": "", "LocalName": "空"},
			},
		},
	}
	regions := ParseRegions(data)
	if len(regions) != 2 {
		t.Fatalf("期望 2 个区域，got %d", len(regions))
	}
	if regions[0].LocalName != "上海" || regions[1].LocalName != "中国香港" {
		t.Fatalf("应按 local_name 排序：%v", regions)
	}
	if regions[1].RegionID != "cn-hongkong" {
		t.Fatalf("region_id 不对：%v", regions[1])
	}
}

// TestDescribeInstanceSkipsSWASForECSIDs: ECS 查不到、实例 id 是 i-…
// 格式时，不应再去问 SWAS——轻量服务器的 id 永远是 UUID，问了也只会
// 拿到 403（AK 没有 SWAS 权限也不需要），还每轮刷一条警告。
func TestDescribeInstanceSkipsSWASForECSIDs(t *testing.T) {
	var sawSWAS bool
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Host, "swas.") {
			sawSWAS = true
		}
		return jsonResp(200, `{"Instances":{"Instance":[]}}`), nil
	}))
	// newTestClient 的实例 id 是 i-test123（ECS 格式）。
	if _, err := c.DescribeInstance(); err == nil || !strings.Contains(err.Error(), "查不到") {
		t.Fatalf("期望“查不到”错误，got: %v", err)
	}
	if sawSWAS {
		t.Fatal("ECS 格式实例 id 不应再查 SWAS")
	}
	if c.swasDenied {
		t.Fatal("没查 SWAS 就不应记 swasDenied")
	}
}

// TestDescribeInstanceStillFallsBackToSWASForUUID: 实例 id 是 UUID 时
// 仍走 SWAS 兜底，轻量服务器照常读到。
func TestDescribeInstanceStillFallsBackToSWASForUUID(t *testing.T) {
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Host, "swas.") {
			return jsonResp(200, `{"Instances":[{"Status":"Running","PublicIpAddress":"1.2.3.4","PlanName":"swas.s.c2m1s30b1.linux","ZoneId":"ap-northeast-2a"}]}`), nil
		}
		return jsonResp(200, `{"Instances":{"Instance":[]}}`), nil
	}))
	c.InstanceID = "3eeeb2ab-1111-4222-8333-444455556666"
	info, err := c.DescribeInstance()
	if err != nil {
		t.Fatalf("UUID 实例应走 SWAS 兜底读到，got: %v", err)
	}
	if info.Status != "Running" || info.PublicIP != "1.2.3.4" || info.InstanceType != "swas.s.c2m1s30b1.linux" {
		t.Fatalf("SWAS 返回解析不对：%+v", info)
	}
}

// TestDescribeInstanceSWASDeniedForUUID: UUID 实例、SWAS 报 403 时仍
// 提示加 SWAS 权限（与之前一致，只是 ECS 格式 id 不再走这条路）。
func TestDescribeInstanceSWASDeniedForUUID(t *testing.T) {
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Host, "swas.") {
			return jsonResp(403, `{"Code":"NoPermission","Message":"no SWAS permission"}`), nil
		}
		return jsonResp(200, `{"Instances":{"Instance":[]}}`), nil
	}))
	c.InstanceID = "3eeeb2ab-1111-4222-8333-444455556666"
	_, err := c.DescribeInstance()
	if err == nil || !strings.Contains(err.Error(), "SWAS 权限") {
		t.Fatalf("UUID 实例 SWAS 403 应提示加权限，got: %v", err)
	}
}

// TestFindInstanceRegionSkipsSWASForECSIDs: 找区域时，ECS 格式 id 不
// 应逐区域问 SWAS（之前每个区域一次 403 警告）。
func TestFindInstanceRegionSkipsSWASForECSIDs(t *testing.T) {
	var sawSWAS bool
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Host, "swas.") {
			sawSWAS = true
		}
		if r.URL.Query().Get("Action") == "DescribeRegions" {
			return jsonResp(200, `{"Regions":{"Region":[{"RegionId":"cn-hongkong","LocalName":"中国香港"}]}}`), nil
		}
		return jsonResp(200, `{"Instances":{"Instance":[]}}`), nil
	}))
	if _, err := c.FindInstanceRegion("i-test123"); err == nil || !strings.Contains(err.Error(), "查不到") {
		t.Fatalf("期望“查不到”错误，got: %v", err)
	}
	if sawSWAS {
		t.Fatal("ECS 格式实例 id 找区域时不应问 SWAS")
	}
}

// TestCMSFailureLogThrottled: 云监控持续失败时只记一次日志，成功后
// 再次失败重新记；查询本身每轮照常进行。
func TestCMSFailureLogThrottled(t *testing.T) {
	fail := true
	c := newTestClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if fail {
			return jsonResp(403, `{"Code":"NoPermission","Message":"not allowed"}`), nil
		}
		return jsonResp(200, `{"Datapoints":"[{\"timestamp\":1796000000,\"InternetOutRate\":123.0}]"}`), nil
	}))
	c.InstanceID = "i-cms-throttle-1"
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(oldOut)

	if got := c.cmsLatestRate("InternetOutRate"); got != nil {
		t.Fatalf("403 时应返回 nil，got: %v", *got)
	}
	if got := c.cmsLatestRate("InternetOutRate"); got != nil {
		t.Fatalf("403 时应返回 nil，got: %v", *got)
	}
	if n := strings.Count(buf.String(), "查询失败"); n != 1 {
		t.Fatalf("持续失败应只记 1 次日志，got %d：%s", n, buf.String())
	}
	fail = false
	if got := c.cmsLatestRate("InternetOutRate"); got == nil || *got != 123 {
		t.Fatalf("成功时应返回 123，got: %v", got)
	}
	fail = true
	if got := c.cmsLatestRate("InternetOutRate"); got != nil {
		t.Fatalf("再次 403 时应返回 nil，got: %v", *got)
	}
	if n := strings.Count(buf.String(), "查询失败"); n != 2 {
		t.Fatalf("成功后再次失败应重新记日志，got %d", n)
	}
}

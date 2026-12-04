// Package aliyun mirrors Python app/aliyun.py: one account's Aliyun
// ECS / SWAS / CDT / BSS / VPC / CMS client.
//
// The Python version uses the official aliyunsdk; this port re-implements
// the Aliyun RPC signing (HMAC-SHA1, Signature Version 1.0) with the
// standard library only, so there is no SDK dependency.
//
// Conventions carried over from the Python module:
//
//   - ECS DescribeInstances never sees lightweight (SWAS) servers: a
//     lookup that comes back empty falls back to SWAS ListInstances, and
//     start/stop/reboot fall back to SWAS on InvalidInstanceId.NotFound.
//     SWAS must use the regional endpoint swas.<region>.aliyuncs.com.
//   - Public IP is read EipAddress first, PublicIpAddress[0] as fallback.
//   - CDT traffic: ListCdtInternetTraffic with no parameters, sum
//     TrafficDetails[].Traffic (bytes) and convert to GiB.
//   - Billing: DescribeInstanceBill first, QueryBillOverview as fallback,
//     QueryAccountBalance separately; results are cached 6 hours in
//     memory keyed by (AccessKeyId, currency, cycle). Any billing failure
//     is "unknown", never a reason to stop or switch an instance.
//   - New EIP bandwidth is tried 5000 -> 2000 -> 1000 -> 200; only a
//     SaleValidate error steps down a tier, other errors fail at once.
package aliyun

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Endpoints and API versions (mirrors the Python module constants).
const (
	CDTDomain     = "cdt.aliyuncs.com"
	CDTRegion     = "cn-hongkong"
	CDTVersion    = "2021-08-13"
	BSSDomain     = "business.aliyuncs.com"
	BSSDomainIntl = "business.ap-southeast-1.aliyuncs.com"
	BSSVersion    = "2017-12-14"
	ECSDomain     = "ecs.aliyuncs.com"
	ECSVersion    = "2014-05-26"
	SWASVersion   = "2020-06-01"
	VPCVersion    = "2016-04-28"
	CMSVersion    = "2019-01-01"
	CMSDomain     = "metrics.aliyuncs.com"

	// BillingCacheTTL mirrors BILLING_CACHE_TTL_SECONDS (6 hours).
	BillingCacheTTL = 6 * time.Hour

	// DefaultWaitEIPUnassociatedTimeout mirrors wait_eip_unassociated's
	// default timeout of 60 seconds.
	DefaultWaitEIPUnassociatedTimeout = 60 * time.Second
	// waitEIPUnassociatedInterval mirrors the 2s poll interval.
	waitEIPUnassociatedInterval = 2 * time.Second

	// DefaultWaitStatusTimeout / DefaultWaitStatusInterval mirror
	// wait_status's defaults (180s / 10s).
	DefaultWaitStatusTimeout  = 180 * time.Second
	DefaultWaitStatusInterval = 10 * time.Second

	defaultHTTPTimeout = 30 * time.Second
)

// EIPBandwidthTries mirrors EIP_BANDWIDTH_TRIES: a new EIP is tried at
// 5000, then 2000, 1000, and finally 200 Mbit/s.
var EIPBandwidthTries = []int{5000, 2000, 1000, 200}

// BuiltinRegions mirrors BUILTIN_REGIONS: the fallback list used when
// DescribeRegions fails.
var BuiltinRegions = []Region{
	{RegionID: "cn-hongkong", LocalName: "中国香港", Endpoint: "ecs.cn-hongkong.aliyuncs.com"},
	{RegionID: "ap-southeast-1", LocalName: "新加坡", Endpoint: "ecs.ap-southeast-1.aliyuncs.com"},
	{RegionID: "ap-northeast-1", LocalName: "东京", Endpoint: "ecs.ap-northeast-1.aliyuncs.com"},
	{RegionID: "us-west-1", LocalName: "硅谷", Endpoint: "ecs.us-west-1.aliyuncs.com"},
	{RegionID: "eu-central-1", LocalName: "法兰克福", Endpoint: "ecs.eu-central-1.aliyuncs.com"},
	{RegionID: "cn-beijing", LocalName: "北京", Endpoint: "ecs.cn-beijing.aliyuncs.com"},
	{RegionID: "cn-shanghai", LocalName: "上海", Endpoint: "ecs.cn-shanghai.aliyuncs.com"},
	{RegionID: "cn-shenzhen", LocalName: "深圳", Endpoint: "ecs.cn-shenzhen.aliyuncs.com"},
	{RegionID: "cn-hangzhou", LocalName: "杭州", Endpoint: "ecs.cn-hangzhou.aliyuncs.com"},
}

func vpcDomain(region string) string  { return "vpc." + region + ".aliyuncs.com" }
func cmsDomain(region string) string  { return "metrics." + region + ".aliyuncs.com" }
func swasDomain(region string) string { return "swas." + region + ".aliyuncs.com" }
func ecsDomain(region string) string  { return "ecs." + region + ".aliyuncs.com" }

// Region is one entry of a DescribeRegions result.
type Region struct {
	RegionID  string `json:"region_id"`
	LocalName string `json:"local_name"`
	Endpoint  string `json:"endpoint"`
}

// InstanceInfo mirrors describe_instance's return dict.
type InstanceInfo struct {
	Status       string `json:"status"`
	PublicIP     string `json:"public_ip"`
	InstanceType string `json:"instance_type"`
	ZoneID       string `json:"zone_id"`
}

// EIPInfo mirrors describe_eip_for_instance's return dict. Bandwidth is
// nil when the API did not return a parseable value.
type EIPInfo struct {
	AllocationID       string  `json:"allocation_id"`
	IP                 string  `json:"ip"`
	Bandwidth          *int    `json:"bandwidth"`
	BandwidthPackageID *string `json:"bandwidth_package_id"`
	InstanceID         string  `json:"instance_id"`
	Status             string  `json:"status"`
}

// EIPAllocation mirrors allocate_eip's return dict.
type EIPAllocation struct {
	AllocationID string `json:"allocation_id"`
	IP           string `json:"ip"`
}

// Billing mirrors get_billing's return dict. Balance is nil when the
// balance lookup failed (the report shows "—", never a made-up number).
type Billing struct {
	Cost            float64  `json:"cost"`
	Currency        string   `json:"currency"`
	Cycle           string   `json:"cycle"`
	Balance         *float64 `json:"balance"`
	BalanceCurrency string   `json:"balance_currency"`
}

// AliyunError is the port of Python's AliyunError. Kind is one of
// "auth", "throttle", "stock", "transient", "other" (see ClassifyError).
type AliyunError struct {
	Message string
	Kind    string
}

func (e *AliyunError) Error() string { return e.Message }

// NewAliyunError builds an AliyunError, classifying Kind from the message.
func NewAliyunError(message string) *AliyunError {
	return &AliyunError{Message: message, Kind: classifyString(message)}
}

// AsAliyunError unwraps err to *AliyunError when possible.
func AsAliyunError(err error) (*AliyunError, bool) {
	var ae *AliyunError
	if errors.As(err, &ae) {
		return ae, true
	}
	return nil, false
}

var (
	authHints     = []string{"signaturedoesnotmatch", "invalidaccesskey", "authfailure", "forbidden", "unauthorized", "accessdenied"}
	throttleHints = []string{"throttling", "requestlimitexceeded", "serviceunavailable"}
	stockHints    = []string{"insufficientinventory", "nostock"}
	netHints      = []string{"network is unreachable", "max retries exceeded", "connection refused", "connection reset", "name or service not known", "temporary failure"}
)

func containsAny(low string, hints []string) bool {
	for _, h := range hints {
		if strings.Contains(low, h) {
			return true
		}
	}
	return false
}

func classifyString(s string) string {
	low := strings.ToLower(s)
	switch {
	case containsAny(low, authHints):
		return "auth"
	case containsAny(low, throttleHints):
		return "throttle"
	case containsAny(low, stockHints):
		return "stock"
	case containsAny(low, netHints) || strings.Contains(low, "timed out") || strings.Contains(low, "timeout"):
		return "transient"
	default:
		return "other"
	}
}

// ClassifyError classifies an error the way Python's classify_error does.
// A nil error classifies as "other".
func ClassifyError(err error) string {
	if err == nil {
		return "other"
	}
	return classifyString(err.Error())
}

var secretRe = regexp.MustCompile(`(?i)\b(Signature|AccessKeyId|AccessKeySecret)=([^&\s'"]+)`)

// BriefError mirrors Python's brief_error: redact Signature / AccessKeyId
// / AccessKeySecret values, truncate to 300 characters, trim whitespace.
func BriefError(err error) string {
	if err == nil {
		return ""
	}
	text := secretRe.ReplaceAllString(err.Error(), `${1}=***`)
	r := []rune(text)
	if len(r) > 300 {
		r = r[:300]
	}
	return strings.TrimSpace(string(r))
}

// IsSWASInstanceID reports whether an instance ID looks like a lightweight
// (SWAS) server: a 32-hex UUID, with or without hyphens. ECS IDs are i-….
func IsSWASInstanceID(instanceID string) bool {
	return swasIDRe.MatchString(instanceID)
}

var swasIDRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{12}$`)

func isNotFoundError(err error) bool {
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "notfound") && strings.Contains(low, "instance")
}

// AliyunClient is one account's client. AccessKeyID, Secret and Region
// are the credentials; InstanceID is the ECS/SWAS instance this client
// manages and Site is "cn" for the domestic site (anything else is
// treated as the international site, USD-first for billing).
//
// HTTPClient may be set to inject a custom transport (tests); when nil a
// client with a 30s timeout is used.
type AliyunClient struct {
	AccessKeyID string
	Secret      string
	Region      string
	InstanceID  string
	Site        string

	HTTPClient *http.Client

	// nowFn / nonceFn are seams for deterministic signing in tests.
	nowFn   func() time.Time
	nonceFn func() string

	// swasDenied records whether SWAS reported 403 (no SWAS permission)
	// during this client's calls, for the final error hint.
	swasDenied bool
}

// NewClient builds a client for one account. region defaults to
// cn-hongkong when empty.
func NewClient(accessKeyID, secret, region, instanceID string) *AliyunClient {
	if region == "" {
		region = "cn-hongkong"
	}
	return &AliyunClient{
		AccessKeyID: accessKeyID,
		Secret:      secret,
		Region:      region,
		InstanceID:  instanceID,
	}
}

func (c *AliyunClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func (c *AliyunClient) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *AliyunClient) nonce() string {
	if c.nonceFn != nil {
		return c.nonceFn()
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 16)
}

// ---------- Aliyun RPC signing (HMAC-SHA1, Signature Version 1.0) ----------

// percentEncode percent-encodes per the Aliyun RPC rules (RFC 3986:
// A-Z a-z 0-9 - _ . ~ stay as-is, everything else is %XX uppercase;
// notably space becomes %20, never +, and * becomes %2A).
func percentEncode(s string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.~"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if strings.IndexByte(unreserved, ch) >= 0 {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// signParams returns a copy of params with the RPC common parameters and
// the Signature added. now and nonce are parameters (rather than read
// from the clock) so signing is reproducible in tests.
//
// StringToSign is "GET&<percent-encoded />&<percent-encoded canonical
// query>", signed with HMAC-SHA1 over secret+"&", base64-encoded.
func signParams(accessKeyID, secret, action, version string, params map[string]string, now time.Time, nonce string) map[string]string {
	signed := make(map[string]string, len(params)+9)
	for k, v := range params {
		signed[k] = v
	}
	signed["Format"] = "JSON"
	signed["Version"] = version
	signed["AccessKeyId"] = accessKeyID
	signed["SignatureMethod"] = "HMAC-SHA1"
	signed["SignatureVersion"] = "1.0"
	signed["SignatureNonce"] = nonce
	signed["Timestamp"] = now.UTC().Format("2006-01-02T15:04:05Z")
	signed["Action"] = action

	var canon strings.Builder
	for i, k := range sortedKeys(signed) {
		if i > 0 {
			canon.WriteByte('&')
		}
		canon.WriteString(percentEncode(k))
		canon.WriteByte('=')
		canon.WriteString(percentEncode(signed[k]))
	}
	stringToSign := "GET&" + percentEncode("/") + "&" + percentEncode(canon.String())
	mac := hmac.New(sha1.New, []byte(secret+"&"))
	mac.Write([]byte(stringToSign))
	signed["Signature"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return signed
}

func buildSignedURL(domain string, signed map[string]string) string {
	var b strings.Builder
	b.WriteString("https://")
	b.WriteString(domain)
	b.WriteByte('?')
	for i, k := range sortedKeys(signed) {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(percentEncode(k))
		b.WriteByte('=')
		b.WriteString(percentEncode(signed[k]))
	}
	return b.String()
}

// ---------- low-level RPC call ----------

// doRPC performs one signed RPC GET against domain and returns the raw
// response body. An Aliyun error body (non-200, or Success:false) is
// returned as *AliyunError.
func (c *AliyunClient) doRPC(domain, version, action, region string, params map[string]string) ([]byte, error) {
	// H-C1: like the Python SDK (which injects the client region as
	// RegionId into every request), a caller-supplied region is
	// injected when the params don't already set RegionId. The
	// caller's map is copied, never mutated; an explicit RegionId
	// always wins.
	if region != "" {
		if _, ok := params["RegionId"]; !ok {
			cp := make(map[string]string, len(params)+1)
			for k, v := range params {
				cp[k] = v
			}
			cp["RegionId"] = region
			params = cp
		}
	}
	signed := signParams(c.AccessKeyID, c.Secret, action, version, params, c.now(), c.nonce())
	req, err := http.NewRequest(http.MethodGet, buildSignedURL(domain, signed), nil)
	if err != nil {
		return nil, NewAliyunError(err.Error())
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		// A *url.Error embeds the full signed request URL (~300 chars
		// of masked keys), which eats BriefError's whole budget, so
		// the real cause never reached the log — live failures showed
		// up as `Get "https://cdt.aliyuncs.com?...": r`. Keep only
		// the innermost error; the endpoint is known from the call
		// site. (http.Client wraps once more around the transport's
		// own *url.Error, so strip repeatedly, not just one layer.)
		var ue *url.Error
		for errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, NewAliyunError(err.Error())
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, NewAliyunError(err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		return nil, c.errorFromBody(body, resp.StatusCode)
	}
	// BSS-style envelope: Success:false is an API-level error body.
	var probe struct {
		Success *bool  `json:"Success"`
		Message string `json:"Message"`
		Code    string `json:"Code"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.Success != nil && !*probe.Success {
		msg := probe.Message
		if msg == "" {
			msg = probe.Code
		}
		if msg == "" {
			msg = "BSS 接口返回 Success=false"
		}
		return nil, NewAliyunError(msg)
	}
	return body, nil
}

func (c *AliyunClient) errorFromBody(body []byte, status int) error {
	var parsed struct {
		Code    string `json:"Code"`
		Message string `json:"Message"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		if parsed.Code != "" {
			msg = parsed.Code + ": " + parsed.Message
		} else {
			msg = parsed.Message
		}
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return NewAliyunError(fmt.Sprintf("阿里云接口错误（HTTP %d）：%s", status, msg))
}

// callJSON is doRPC plus JSON decoding into a generic map.
func (c *AliyunClient) callJSON(domain, version, action, region string, params map[string]string) (map[string]any, error) {
	raw, err := c.doRPC(domain, version, action, region, params)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, NewAliyunError("阿里云返回解析失败：" + err.Error())
	}
	return data, nil
}

// ---------- JSON helpers ----------

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case string:
		f, err := strconv.ParseFloat(strings.ReplaceAll(n, ",", ""), 64)
		return f, err == nil
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func parseBandwidth(v any) *int {
	if v == nil {
		return nil
	}
	switch n := v.(type) {
	case float64:
		i := int(n)
		return &i
	case string:
		if n == "" {
			return nil
		}
		f, err := strconv.Atoi(n)
		if err != nil {
			return nil
		}
		return &f
	default:
		return nil
	}
}

// ---------- ECS instance status / power ----------

// swasListInstances mirrors _swas_list_instances: SWAS ListInstances for
// one instance. It returns nil (no error) when the instance is not found
// or the AK has no SWAS permission (403, recorded in swasDenied so the
// caller can hint at AliyunSWASOpenFullAccess); other errors propagate.
func (c *AliyunClient) swasListInstances(region, instanceID string) (map[string]any, error) {
	ids, _ := json.Marshal([]string{instanceID})
	data, err := c.callJSON(swasDomain(region), SWASVersion, "ListInstances", region,
		map[string]string{"RegionId": region, "InstanceIds": string(ids)})
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "nopermission") || strings.Contains(low, "forbidden") {
			log.Printf("aliyun: SWAS 权限不足（%s）：AK 需 AliyunSWASOpenFullAccess，轻量服务器查不到", region)
			c.swasDenied = true
			return nil, nil
		}
		return nil, err
	}
	items := asList(data["Instances"])
	if len(items) == 0 {
		return nil, nil
	}
	return asMap(items[0]), nil
}

func (c *AliyunClient) swasAction(action, region string) error {
	_, err := c.callJSON(swasDomain(region), SWASVersion, action, region,
		map[string]string{"RegionId": region, "InstanceId": c.InstanceID})
	return err
}

// describeSWAS mirrors _describe_swas: read one lightweight server and
// normalize it to InstanceInfo. nil, nil means "not a SWAS instance here".
func (c *AliyunClient) describeSWAS(region string) (*InstanceInfo, error) {
	inst, err := c.swasListInstances(region, c.InstanceID)
	if err != nil || inst == nil {
		return nil, err
	}
	// SWAS PublicIpAddress is a plain string (ECS nests it); the plan
	// name (else PlanId) stands in for instance_type.
	itype := asString(inst["PlanName"])
	if itype == "" {
		itype = asString(inst["PlanId"])
	}
	return &InstanceInfo{
		Status:       asString(inst["Status"]),
		PublicIP:     asString(inst["PublicIpAddress"]),
		InstanceType: itype,
		ZoneID:       asString(inst["ZoneId"]),
	}, nil
}

// DescribeInstance mirrors describe_instance. The public IP is read from
// EipAddress first, PublicIpAddress[0] as fallback (an instance bound to
// an EIP reports an empty PublicIpAddress). An ECS miss falls back to
// SWAS — but only when the instance id is UUID-shaped: a lightweight
// server's id is always a UUID, an ECS-format i-… id can never be one,
// so asking SWAS about it only produces a 403 (the account's AK has no
// SWAS permission — and needs none) plus a warning every round. A
// persistent miss is an error.
func (c *AliyunClient) DescribeInstance() (InstanceInfo, error) {
	ids, _ := json.Marshal([]string{c.InstanceID})
	data, err := c.callJSON(ecsDomain(c.Region), ECSVersion, "DescribeInstances", c.Region,
		map[string]string{"RegionId": c.Region, "InstanceIds": string(ids)})
	if err != nil {
		return InstanceInfo{}, err
	}
	items := asList(asMap(data["Instances"])["Instance"])
	if len(items) > 0 {
		inst := asMap(items[0])
		eip := asString(asMap(inst["EipAddress"])["IpAddress"])
		ips := asList(asMap(inst["PublicIpAddress"])["IpAddress"])
		pub := eip
		if pub == "" && len(ips) > 0 {
			pub = asString(ips[0])
		}
		return InstanceInfo{
			Status:       asString(inst["Status"]),
			PublicIP:     pub,
			InstanceType: asString(inst["InstanceType"]),
			ZoneID:       asString(inst["ZoneId"]),
		}, nil
	}
	// ECS miss: only a UUID-shaped id can be a lightweight server, so
	// only then is SWAS asked (see the comment on DescribeInstance).
	if IsSWASInstanceID(c.InstanceID) {
		swas, err := c.describeSWAS(c.Region)
		if err != nil {
			return InstanceInfo{}, err
		}
		if swas != nil {
			return *swas, nil
		}
		if c.swasDenied {
			return InstanceInfo{}, &AliyunError{
				Message: "实例 " + c.InstanceID + " 查不到：它是轻量服务器，但 AK 无 SWAS 权限（403），请给 AK 加 AliyunSWASOpenFullAccess",
				Kind:    "auth",
			}
		}
	}
	return InstanceInfo{}, NewAliyunError("实例 " + c.InstanceID + " 查不到")
}

// StartInstance mirrors start_instance: ECS first, SWAS on NotFound.
func (c *AliyunClient) StartInstance() error {
	_, err := c.callJSON(ecsDomain(c.Region), ECSVersion, "StartInstance", c.Region,
		map[string]string{"RegionId": c.Region, "InstanceId": c.InstanceID})
	if err != nil {
		if isNotFoundError(err) {
			return c.swasAction("StartInstance", c.Region)
		}
		return err
	}
	return nil
}

// StopInstance mirrors stop_instance. stopCharging selects
// StoppedMode=StopCharging (save money) vs KeepCharging; Force is always
// set. SWAS has no stopped-mode concept, it just stops.
func (c *AliyunClient) StopInstance(stopCharging bool) error {
	mode := "KeepCharging"
	if stopCharging {
		mode = "StopCharging"
	}
	_, err := c.callJSON(ecsDomain(c.Region), ECSVersion, "StopInstance", c.Region,
		map[string]string{"RegionId": c.Region, "InstanceId": c.InstanceID,
			"StoppedMode": mode, "Force": "true"})
	if err != nil {
		if isNotFoundError(err) {
			return c.swasAction("StopInstance", c.Region)
		}
		return err
	}
	return nil
}

// RebootInstance mirrors reboot_instance: ECS first (Force), SWAS on NotFound.
func (c *AliyunClient) RebootInstance() error {
	_, err := c.callJSON(ecsDomain(c.Region), ECSVersion, "RebootInstance", c.Region,
		map[string]string{"RegionId": c.Region, "InstanceId": c.InstanceID, "Force": "true"})
	if err != nil {
		if isNotFoundError(err) {
			return c.swasAction("RebootInstance", c.Region)
		}
		return err
	}
	return nil
}

// ---------- EIP (VPC, ECS only) ----------

// DescribeEIPForInstance mirrors describe_eip_for_instance. It returns
// nil, nil when the instance has no EIP bound. The result is re-checked
// locally against InstanceId in case the filter parameter is ignored.
func (c *AliyunClient) DescribeEIPForInstance() (*EIPInfo, error) {
	data, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "DescribeEipAddresses", c.Region,
		map[string]string{"RegionId": c.Region, "InstanceId": c.InstanceID,
			"InstanceType": "EcsInstance", "PageSize": "100"})
	if err != nil {
		return nil, NewAliyunError("查询 EIP 失败：" + BriefError(err))
	}
	for _, item := range asList(asMap(data["EipAddresses"])["EipAddress"]) {
		m := asMap(item)
		if asString(m["InstanceId"]) != c.InstanceID {
			continue
		}
		var pkg *string
		if s := asString(m["BandwidthPackageId"]); s != "" {
			pkg = &s
		}
		return &EIPInfo{
			AllocationID:       asString(m["AllocationId"]),
			IP:                 asString(m["IpAddress"]),
			Bandwidth:          parseBandwidth(m["Bandwidth"]),
			BandwidthPackageID: pkg,
			InstanceID:         asString(m["InstanceId"]),
			Status:             asString(m["Status"]),
		}, nil
	}
	return nil, nil
}

// callWithBandwidthFallback mirrors _call_with_bandwidth_fallback: try
// call at 5000 -> 2000 -> 1000 -> 200; only a SaleValidate error steps
// down a tier, anything else fails immediately.
func callWithBandwidthFallback[T any](label string, call func(bw int) (T, error)) (T, error) {
	var zero T
	var lastErr error
	for _, bw := range EIPBandwidthTries {
		res, err := call(bw)
		if err == nil {
			return res, nil
		}
		if !strings.Contains(err.Error(), "SaleValidate") {
			return zero, NewAliyunError(label + "失败：" + BriefError(err))
		}
		lastErr = err
	}
	return zero, NewAliyunError(label + "失败：" + BriefError(lastErr))
}

// AllocateEIP mirrors allocate_eip (PostPaid, PayByTraffic). The
// bandwidth argument is kept for compatibility and ignored: the tier
// ladder decides the bandwidth, as in Python.
func (c *AliyunClient) AllocateEIP(bandwidth int) (EIPAllocation, error) {
	return callWithBandwidthFallback("申请 EIP", func(bw int) (EIPAllocation, error) {
		data, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "AllocateEipAddress", c.Region,
			map[string]string{"RegionId": c.Region, "InstanceChargeType": "PostPaid",
				"InternetChargeType": "PayByTraffic", "Bandwidth": strconv.Itoa(bw)})
		if err != nil {
			return EIPAllocation{}, err
		}
		alloc, ip := asString(data["AllocationId"]), asString(data["EipAddress"])
		if alloc == "" || ip == "" {
			// Plain error: the fallback wrapper adds the "申请 EIP 失败：" label once.
			return EIPAllocation{}, errors.New("阿里云未返回 EIP 信息")
		}
		return EIPAllocation{AllocationID: alloc, IP: ip}, nil
	})
}

// UnassociateEIP mirrors unassociate_eip: detach only, do not release.
func (c *AliyunClient) UnassociateEIP(allocationID, instanceID string) error {
	_, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "UnassociateEipAddress", c.Region,
		map[string]string{"RegionId": c.Region, "AllocationId": allocationID,
			"InstanceId": instanceID, "InstanceType": "EcsInstance"})
	if err != nil {
		return NewAliyunError("解绑 EIP 失败：" + BriefError(err))
	}
	return nil
}

// WaitEIPUnassociated mirrors wait_eip_unassociated: Unassociate is
// async, so poll until the instance shows no EIP. A timeout of <= 0
// means the 60s default. Query errors are treated as "still bound".
func (c *AliyunClient) WaitEIPUnassociated(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultWaitEIPUnassociatedTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		eip, err := c.DescribeEIPForInstance()
		if err == nil && eip == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return NewAliyunError("解绑旧 EIP 后 " + strconv.FormatInt(int64(timeout/time.Second), 10) + " 秒实例仍显示已绑定，超时")
		}
		time.Sleep(waitEIPUnassociatedInterval)
	}
}

// AssociateEIP mirrors associate_eip.
func (c *AliyunClient) AssociateEIP(allocationID, instanceID string) error {
	_, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "AssociateEipAddress", c.Region,
		map[string]string{"RegionId": c.Region, "AllocationId": allocationID,
			"InstanceId": instanceID, "InstanceType": "EcsInstance"})
	if err != nil {
		return NewAliyunError("绑定 EIP 失败：" + BriefError(err))
	}
	return nil
}

// SetEIPBandwidth mirrors set_eip_bandwidth: the bandwidth argument is
// kept for compatibility and ignored; the tier ladder decides.
func (c *AliyunClient) SetEIPBandwidth(allocationID string, bandwidth int) error {
	_, err := callWithBandwidthFallback("设置 EIP 带宽", func(bw int) (struct{}, error) {
		_, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "ModifyEipAddressAttribute", c.Region,
			map[string]string{"RegionId": c.Region, "AllocationId": allocationID,
				"Bandwidth": strconv.Itoa(bw)})
		return struct{}{}, err
	})
	return err
}

// AddEIPToBandwidthPackage mirrors add_eip_to_bandwidth_package. Note the
// AllocationId (not the IP string) is passed as IpInstanceId.
func (c *AliyunClient) AddEIPToBandwidthPackage(bandwidthPackageID, allocationID string) error {
	_, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "AddCommonBandwidthPackageIp", c.Region,
		map[string]string{"RegionId": c.Region, "BandwidthPackageId": bandwidthPackageID,
			"IpInstanceId": allocationID, "IpType": "EIP"})
	if err != nil {
		return NewAliyunError("加入共享带宽包失败：" + BriefError(err))
	}
	return nil
}

// RemoveEIPFromBandwidthPackage mirrors remove_eip_from_bandwidth_package.
func (c *AliyunClient) RemoveEIPFromBandwidthPackage(bandwidthPackageID, allocationID string) error {
	_, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "RemoveCommonBandwidthPackageIp", c.Region,
		map[string]string{"RegionId": c.Region, "BandwidthPackageId": bandwidthPackageID,
			"IpInstanceId": allocationID})
	if err != nil {
		return NewAliyunError("移出共享带宽包失败：" + BriefError(err))
	}
	return nil
}

// ReleaseEIP mirrors release_eip (the EIP must be unassociated first).
func (c *AliyunClient) ReleaseEIP(allocationID string) error {
	_, err := c.callJSON(vpcDomain(c.Region), VPCVersion, "ReleaseEipAddress", c.Region,
		map[string]string{"RegionId": c.Region, "AllocationId": allocationID})
	if err != nil {
		return NewAliyunError("释放 EIP 失败：" + BriefError(err))
	}
	return nil
}

// ---------- regions ----------

// DescribeRegions mirrors describe_regions: ECS DescribeRegions on the
// central endpoint. On failure it returns an error and the caller falls
// back to BuiltinRegions.
func (c *AliyunClient) DescribeRegions() ([]Region, error) {
	data, err := c.callJSON(ECSDomain, ECSVersion, "DescribeRegions", "cn-hangzhou", nil)
	if err != nil {
		return nil, NewAliyunError("区域查询失败：" + BriefError(err))
	}
	return ParseRegions(data), nil
}

// ParseRegions mirrors parse_regions: [{region_id, local_name, endpoint}],
// sorted by local_name.
func ParseRegions(data map[string]any) []Region {
	var out []Region
	for _, item := range asList(asMap(data["Regions"])["Region"]) {
		m := asMap(item)
		rid := asString(m["RegionId"])
		if rid == "" {
			continue
		}
		local := asString(m["LocalName"])
		if local == "" {
			local = rid
		}
		out = append(out, Region{RegionID: rid, LocalName: local, Endpoint: asString(m["RegionEndpoint"])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LocalName < out[j].LocalName })
	return out
}

// ParseInstanceRegions mirrors parse_instance_regions: the distinct,
// sorted region IDs of the instances in a DescribeInstances response.
func ParseInstanceRegions(data map[string]any) []string {
	set := map[string]struct{}{}
	for _, item := range asList(asMap(data["Instances"])["Instance"]) {
		if rid := asString(asMap(item)["RegionId"]); rid != "" {
			set[rid] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for rid := range set {
		out = append(out, rid)
	}
	sort.Strings(out)
	return out
}

func (c *AliyunClient) listInstanceRegionsIn(region string) ([]string, error) {
	data, err := c.callJSON(ecsDomain(region), ECSVersion, "DescribeInstances", region,
		map[string]string{"RegionId": region, "PageSize": "50"})
	if err != nil {
		return nil, err
	}
	return ParseInstanceRegions(data), nil
}

// DiscoverInstanceRegions mirrors discover_instance_regions: the sorted
// region IDs that actually own instances. With regions == nil the full
// list is fetched first via DescribeRegions. A single region failing is
// logged and skipped, never fatal.
func (c *AliyunClient) DiscoverInstanceRegions(regions []Region) ([]string, error) {
	if regions == nil {
		var err error
		regions, err = c.DescribeRegions()
		if err != nil {
			return nil, err
		}
	}
	owned := map[string]struct{}{}
	for _, r := range regions {
		if r.RegionID == "" {
			continue
		}
		found, err := c.listInstanceRegionsIn(r.RegionID)
		if err != nil {
			log.Printf("aliyun: 区域 %s 实例发现失败（跳过）: %s", r.RegionID, BriefError(err))
			continue
		}
		if len(found) > 0 {
			owned[r.RegionID] = struct{}{}
		}
	}
	out := make([]string, 0, len(owned))
	for rid := range owned {
		out = append(out, rid)
	}
	sort.Strings(out)
	return out, nil
}

// FindInstanceRegion mirrors find_instance_region: the saved region first,
// then every other region. ECS DescribeInstances returns an empty list
// (not an error) in the wrong region, so regions are tried one by one;
// an error in the first region (bad AK / no permission) is raised at
// once instead of being retried per region. If ECS finds nothing
// anywhere, SWAS is tried region by region the same way.
func (c *AliyunClient) FindInstanceRegion(instanceID string) (string, error) {
	regions, err := c.DescribeRegions()
	if err != nil {
		return "", err
	}
	ordered := []string{c.Region}
	for _, r := range regions {
		if r.RegionID != c.Region {
			ordered = append(ordered, r.RegionID)
		}
	}
	ids, _ := json.Marshal([]string{instanceID})
	for i, rid := range ordered {
		data, err := c.callJSON(ecsDomain(rid), ECSVersion, "DescribeInstances", rid,
			map[string]string{"RegionId": rid, "InstanceIds": string(ids)})
		if err != nil {
			if i == 0 {
				return "", NewAliyunError("实例 " + instanceID + " 查询失败：" + BriefError(err))
			}
			continue
		}
		items := asList(asMap(data["Instances"])["Instance"])
		if len(items) > 0 {
			if r := asString(asMap(items[0])["RegionId"]); r != "" {
				return r, nil
			}
			return rid, nil
		}
	}
	// SWAS phase: only a UUID-shaped id can be a lightweight server
	// (see DescribeInstance); asking SWAS about an ECS-format id in
	// every region would only produce one 403 warning per region.
	if IsSWASInstanceID(instanceID) {
		for i, rid := range ordered {
			inst, err := c.swasListInstances(rid, instanceID)
			if err != nil {
				if i == 0 {
					return "", NewAliyunError("实例 " + instanceID + " 查询失败：" + BriefError(err))
				}
				continue
			}
			if inst != nil {
				return rid, nil
			}
		}
	}
	if c.swasDenied && IsSWASInstanceID(instanceID) {
		return "", &AliyunError{
			Message: "实例 " + instanceID + " 在该账号下查不到：它是轻量服务器，但 AK 无 SWAS 权限（403），请给 AK 加 AliyunSWASOpenFullAccess",
			Kind:    "auth",
		}
	}
	return "", NewAliyunError("实例 " + instanceID + " 在该账号下查不到")
}

// ---------- CDT traffic ----------

// GetTrafficGB mirrors get_traffic_gb: this month's CDT outbound traffic
// in GiB. ListCdtInternetTraffic takes no parameters.
//
// The CDT endpoint drops requests intermittently (connection resets seen
// across accounts, ~10 failures in ~4h on 2026-12-04/05); a failed call
// is retried once after 2s so one blip doesn't leave the whole round
// reporting traffic unknown. Read-only call, safe to repeat.
func (c *AliyunClient) GetTrafficGB() (float64, error) {
	data, err := c.callJSON(CDTDomain, CDTVersion, "ListCdtInternetTraffic", CDTRegion, nil)
	if err != nil {
		time.Sleep(2 * time.Second)
		data, err = c.callJSON(CDTDomain, CDTVersion, "ListCdtInternetTraffic", CDTRegion, nil)
	}
	if err != nil {
		return 0, NewAliyunError("CDT 流量查询失败：" + BriefError(err))
	}
	var total float64
	for _, d := range asList(data["TrafficDetails"]) {
		if f, ok := asFloat(asMap(d)["Traffic"]); ok {
			total += f
		}
	}
	return total / math.Pow(1024, 3), nil
}

// ---------- CMS NIC rates ----------

// cmsFailLoggedAt records, per (instance, metric), when a CMS failure
// was last logged. A persistent failure — e.g. the AK has no CMS
// permission, which the panel does not need when traffic_source is CDT —
// is logged once and then at most once an hour, instead of every
// refresh round. A successful query clears the record, so a later
// failure is logged again. The query itself still runs every round;
// only the log line is throttled.
var (
	cmsFailLogMu    sync.Mutex
	cmsFailLoggedAt = map[string]time.Time{}
	cmsFailLogEvery = time.Hour
)

// logCMSFailure logs a CMS query failure at most once an hour per
// (instance, metric) while it keeps failing.
func logCMSFailure(instanceID, metric string, err error) {
	key := instanceID + "|" + metric
	now := time.Now()
	cmsFailLogMu.Lock()
	last, ok := cmsFailLoggedAt[key]
	if !ok || now.Sub(last) >= cmsFailLogEvery {
		cmsFailLoggedAt[key] = now
		cmsFailLogMu.Unlock()
		log.Printf("aliyun: 云监控 %s 查询失败（%s）：%s", metric, instanceID, BriefError(err))
		return
	}
	cmsFailLogMu.Unlock()
}

// clearCMSFailure forgets a recorded CMS failure after a successful
// query, so a later failure is logged again.
func clearCMSFailure(instanceID, metric string) {
	cmsFailLogMu.Lock()
	delete(cmsFailLoggedAt, instanceID+"|"+metric)
	cmsFailLogMu.Unlock()
}

// cmsLatestRate mirrors _cms_latest_rate: the newest datapoint of one
// acs_ecs_dashboard metric (bit/s), or nil on any failure. The regional
// metrics endpoint is tried first, then the central one. Datapoints may
// be a JSON string or a list; the value is read by metric name first,
// then Average, then Value.
func (c *AliyunClient) cmsLatestRate(metric string) *float64 {
	now := time.Now().UTC()
	start := now.Add(-5 * time.Minute)
	dims, _ := json.Marshal([]map[string]string{{"instanceId": c.InstanceID}})
	params := map[string]string{
		"RegionId":   c.Region,
		"Namespace":  "acs_ecs_dashboard",
		"MetricName": metric,
		"Dimensions": string(dims),
		"StartTime":  start.Format("2006-01-02T15:04:05Z"),
		"EndTime":    now.Format("2006-01-02T15:04:05Z"),
		"Period":     "60",
	}
	var raw map[string]any
	var lastErr error
	for _, domain := range []string{cmsDomain(c.Region), CMSDomain} {
		data, err := c.callJSON(domain, CMSVersion, "DescribeMetricList", c.Region, params)
		if err == nil {
			raw = data
			lastErr = nil
			break
		}
		lastErr = err
	}
	if raw == nil {
		logCMSFailure(c.InstanceID, metric, lastErr)
		return nil
	}
	clearCMSFailure(c.InstanceID, metric)
	var points []any
	switch p := raw["Datapoints"].(type) {
	case string:
		var decoded []any
		if json.Unmarshal([]byte(p), &decoded) == nil {
			points = decoded
		}
	case []any:
		points = p
	}
	if len(points) == 0 {
		return nil
	}
	var latest map[string]any
	var latestTS float64 = -1
	for _, p := range points {
		m := asMap(p)
		ts, _ := asFloat(m["timestamp"])
		if ts >= latestTS {
			latestTS, latest = ts, m
		}
	}
	if latest == nil {
		return nil
	}
	val := latest[metric]
	if val == nil {
		val = latest["Average"]
	}
	if val == nil {
		val = latest["Value"]
	}
	if val == nil {
		return nil
	}
	f, ok := asFloat(val)
	if !ok {
		return nil
	}
	return &f
}

// GetNICRates mirrors get_nic_rates_bps: (out, in) NIC rates in bit/s,
// each the newest datapoint. SWAS instances have no ECS metrics, so they
// return (nil, nil). A failed direction returns nil for that direction
// only; this never returns an error and never blocks scheduling.
func (c *AliyunClient) GetNICRates() (out, in *float64) {
	if IsSWASInstanceID(c.InstanceID) {
		return nil, nil
	}
	return c.cmsLatestRate("InternetOutRate"), c.cmsLatestRate("InternetInRate")
}

// GetNICOutRate mirrors get_nic_out_rate_bps: outbound NIC rate only.
func (c *AliyunClient) GetNICOutRate() *float64 {
	if IsSWASInstanceID(c.InstanceID) {
		return nil
	}
	return c.cmsLatestRate("InternetOutRate")
}

// ---------- BSS billing ----------

type billingCacheEntry struct {
	expires time.Time
	billing Billing
}

var (
	billingCache   = map[string]billingCacheEntry{}
	billingCacheMu sync.Mutex
)

// ClearBillingCache mirrors clear_billing_cache (tests / manual refresh).
func ClearBillingCache() {
	billingCacheMu.Lock()
	defer billingCacheMu.Unlock()
	billingCache = map[string]billingCacheEntry{}
}

func billItems(data map[string]any) []any {
	items := asMap(data["Data"])["Items"]
	if m := asMap(items); m != nil {
		return asList(m["Item"])
	}
	return asList(items)
}

// GetBilling mirrors get_billing: {"cost", "currency", "cycle",
// "balance", "balance_currency"}. DescribeInstanceBill is tried first,
// QueryBillOverview as fallback, on both BSS endpoints (international
// site first for USD, domestic first for CNY). QueryAccountBalance is
// queried separately; a failed balance lookup leaves Balance nil.
// Results are cached 6 hours keyed by (AccessKeyId, currency, cycle);
// failures are not cached. A failed billing lookup returns an error;
// callers treat that as "unknown" and never stop/switch on it.
func (c *AliyunClient) GetBilling(timezone string) (*Billing, error) {
	return c.GetBillingForceRefresh(timezone, false)
}

// GetBillingForceRefresh is GetBilling with an explicit cache bypass,
// mirroring Python's force_refresh parameter.
func (c *AliyunClient) GetBillingForceRefresh(timezone string, forceRefresh bool) (*Billing, error) {
	tz, err := time.LoadLocation(strings.TrimSpace(timezone))
	if err != nil || timezone == "" {
		tz, _ = time.LoadLocation("Asia/Shanghai")
	}
	cycle := time.Now().In(tz).Format("2006-01")
	currency := "USD"
	if c.Site == "cn" {
		currency = "CNY"
	}
	cacheKey := c.AccessKeyID + "|" + currency + "|" + cycle
	if !forceRefresh {
		billingCacheMu.Lock()
		if hit, ok := billingCache[cacheKey]; ok && time.Now().Before(hit.expires) {
			b := hit.billing
			billingCacheMu.Unlock()
			return &b, nil
		}
		billingCacheMu.Unlock()
	}
	domains := []string{BSSDomainIntl, BSSDomain}
	if currency == "CNY" {
		domains = []string{BSSDomain, BSSDomainIntl}
	}
	var cost *float64
	for _, action := range []string{"DescribeInstanceBill", "QueryBillOverview"} {
		for _, domain := range domains {
			data, err := c.callJSON(domain, BSSVersion, action, CDTRegion,
				map[string]string{"BillingCycle": cycle})
			if err != nil {
				log.Printf("aliyun: BSS %s 查询失败（%s，不影响调度）: %s", action, domain, BriefError(err))
				continue
			}
			// A response without a Data dict is an API-level error body,
			// not a success: keep trying the next endpoint/action. Data
			// present with zero items still counts (cost 0).
			if asMap(data["Data"]) == nil {
				continue
			}
			var sum float64
			for _, item := range billItems(data) {
				if f, ok := asFloat(asMap(item)["PretaxAmount"]); ok {
					sum += f
				}
			}
			cost = &sum
			if bc := asString(asMap(data["Data"])["BillingCycle"]); bc != "" {
				cycle = bc
			}
			break
		}
		if cost != nil {
			break
		}
	}
	if cost == nil {
		log.Printf("aliyun: BSS 查询失败（不影响调度）: DescribeInstanceBill 与 QueryBillOverview 在两站端点均失败")
		return nil, NewAliyunError("BSS 账单查询失败")
	}
	result := Billing{
		Cost:            math.Round(*cost*1e6) / 1e6,
		Currency:        currency,
		Cycle:           cycle,
		BalanceCurrency: currency,
	}
	for _, domain := range domains {
		data, err := c.callJSON(domain, BSSVersion, "QueryAccountBalance", CDTRegion, nil)
		if err != nil {
			log.Printf("aliyun: 余额查询失败（%s，财报余额显示 —）: %s", domain, BriefError(err))
			continue
		}
		bal := asMap(data["Data"])
		avail := bal["AvailableAmount"]
		if avail == nil {
			continue
		}
		f, ok := asFloat(avail)
		if !ok {
			continue
		}
		b := math.Round(f*100) / 100
		result.Balance = &b
		if cur := asString(bal["Currency"]); cur != "" {
			result.BalanceCurrency = cur
		}
		break
	}
	billingCacheMu.Lock()
	billingCache[cacheKey] = billingCacheEntry{expires: time.Now().Add(BillingCacheTTL), billing: result}
	billingCacheMu.Unlock()
	return &result, nil
}

// ---------- wait_status ----------

// WaitStatus mirrors wait_status: poll DescribeInstance until the status
// equals want or the timeout elapses. Non-positive timeout/interval fall
// back to the 180s / 10s defaults.
func WaitStatus(client *AliyunClient, want string, timeout, interval time.Duration) bool {
	if timeout <= 0 {
		timeout = DefaultWaitStatusTimeout
	}
	if interval <= 0 {
		interval = DefaultWaitStatusInterval
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if info, err := client.DescribeInstance(); err == nil && info.Status == want {
			return true
		}
		time.Sleep(interval)
	}
	return false
}

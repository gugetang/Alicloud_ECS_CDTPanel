// Package ddns mirrors Python app/ddns.py: Cloudflare DDNS.
//
//   - Zone ID is discovered by exact name (/zones?name=zone); Record ID by
//     name+type (/zones/{id}/dns_records).
//   - A PUT is only sent when the IP really changed; an unchanged IP
//     returns "unchanged" without any write request.
//   - After a PUT the record is read back to verify the change.
//   - Multiple records with the same name+type are never auto-edited:
//     sync returns "conflict" and leaves the cleanup to the user.
//
// Zone resolution order for Sync: the zone argument, then a "zone" entry
// in the cached map, then the domain with its first label stripped —
// except for a bare domain (e.g. example.com), where stripping the first
// label would leave just "com", so the domain itself is used (this fixes
// the M-后端-15 "com" bug).
package ddns

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// API is the Cloudflare API base URL.
const API = "https://api.cloudflare.com/client/v4"

// DefaultTimeout mirrors the Python client's 12s timeout.
const DefaultTimeout = 12 * time.Second

// Sync statuses.
const (
	StatusSynced    = "synced"
	StatusUnchanged = "unchanged"
	StatusInvalidIP = "invalid_ip"
	StatusNoRecord  = "no_record"
	StatusFailed    = "failed"
	StatusConflict  = "conflict"
)

// DDNSResult mirrors the Python DDNSResult dataclass.
type DDNSResult struct {
	Status   string `json:"status"` // synced | unchanged | invalid_ip | no_record | failed | conflict
	Changed  bool   `json:"changed"`
	IP       string `json:"ip"`
	Previous string `json:"previous"`
	ZoneID   string `json:"zone_id"`
	RecordID string `json:"record_id"`
	Detail   string `json:"detail"`
}

// DNSRecord is one Cloudflare DNS record.
type DNSRecord struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
}

// cfZone is one entry of a /zones list response.
type cfZone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ErrMultipleRecords is returned by FindRecord when several records share
// the same name+type; Sync maps it to StatusConflict.
var ErrMultipleRecords = errors.New("同名存在多条记录，请先手动整理")

// CloudflareClient is the port of Python's CloudflareClient.
//
// Token is the API token (Bearer auth). HTTPClient may be set to inject a
// custom transport (tests); when nil a client with the 12s timeout is
// used. BaseURL overrides the API base (tests with httptest.Server);
// empty means API.
type CloudflareClient struct {
	Token      string
	HTTPClient *http.Client
	BaseURL    string
}

// NewClient builds a client with the given API token.
func NewClient(token string) *CloudflareClient {
	return &CloudflareClient{Token: token}
}

func (c *CloudflareClient) baseURL() string {
	if c.BaseURL != "" {
		return strings.TrimSuffix(c.BaseURL, "/")
	}
	return API
}

func (c *CloudflareClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: DefaultTimeout}
}

// IsValidIP mirrors Python's is_valid_ip (IPv4 or IPv6).
func IsValidIP(value string) bool {
	return net.ParseIP(strings.TrimSpace(value)) != nil
}

func brief(err error) string {
	if err == nil {
		return ""
	}
	r := []rune(err.Error())
	if len(r) > 300 {
		r = r[:300]
	}
	return strings.TrimSpace(string(r))
}

// cfEnvelope is the Cloudflare response envelope.
type cfEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result json.RawMessage `json:"result"`
}

// do performs one API call and unmarshals result into out (when out != nil).
// A non-2xx status or success:false is an error.
func (c *CloudflareClient) do(method, path string, params map[string]string, payload any, out any) error {
	u := c.baseURL() + path
	if len(params) > 0 {
		q := url.Values{}
		for k, v := range params {
			q.Set(k, v)
		}
		u += "?" + q.Encode()
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBody))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("Cloudflare HTTP %d: %s", resp.StatusCode, msg)
	}
	var env cfEnvelope
	if err := json.Unmarshal(respBody, &env); err != nil {
		return fmt.Errorf("Cloudflare 返回解析失败：%w", err)
	}
	if !env.Success {
		return fmt.Errorf("Cloudflare API 错误：%v", env.Errors)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("Cloudflare result 解析失败：%w", err)
		}
	}
	return nil
}

func (c *CloudflareClient) get(path string, params map[string]string, out any) error {
	return c.do(http.MethodGet, path, params, nil, out)
}

func (c *CloudflareClient) put(path string, payload any, out any) error {
	return c.do(http.MethodPut, path, nil, payload, out)
}

// FindZoneID mirrors find_zone_id: query /zones by exact name.
func (c *CloudflareClient) FindZoneID(zone string) (string, error) {
	var zones []cfZone
	if err := c.get("/zones", map[string]string{"name": zone, "per_page": "5"}, &zones); err != nil {
		return "", err
	}
	for _, z := range zones {
		if z.Name == zone {
			return z.ID, nil
		}
	}
	return "", fmt.Errorf("Zone 未找到: %s", zone)
}

// FindRecord mirrors find_record: the single record with this name+type,
// nil when there is none. More than one is an error (ErrMultipleRecords).
func (c *CloudflareClient) FindRecord(zoneID, name, rtype string) (*DNSRecord, error) {
	var records []DNSRecord
	if err := c.get("/zones/"+zoneID+"/dns_records",
		map[string]string{"name": name, "type": rtype, "per_page": "10"}, &records); err != nil {
		return nil, err
	}
	if len(records) > 1 {
		return nil, fmt.Errorf("%w：%s %s", ErrMultipleRecords, rtype, name)
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}

// GetRecord mirrors get_record: fetch one record by ID. Any failure
// returns nil (the cached Zone/Record IDs simply missed).
func (c *CloudflareClient) GetRecord(zoneID, recordID string) *DNSRecord {
	var rec DNSRecord
	if err := c.get("/zones/"+zoneID+"/dns_records/"+recordID, nil, &rec); err != nil {
		return nil
	}
	if rec.ID == "" {
		return nil
	}
	return &rec
}

// DeriveZone strips the first label of a domain to guess its zone, except
// a bare domain (example.com) resolves to itself instead of "com".
func DeriveZone(domain string) string {
	d := strings.TrimSpace(domain)
	parts := strings.SplitN(d, ".", 2)
	if len(parts) < 2 {
		return d
	}
	if !strings.Contains(parts[1], ".") {
		return d
	}
	return parts[1]
}

// resolveZone implements the zone fallback: explicit zone argument, then
// a "zone" entry in the cached map, then the derived zone.
func resolveZone(domain, zone string, cached map[string]string) string {
	if z := strings.TrimSpace(zone); z != "" {
		return z
	}
	if cached != nil {
		if z := strings.TrimSpace(cached["zone"]); z != "" {
			return z
		}
	}
	return DeriveZone(domain)
}

// LookupIP reads the live record content from Cloudflare without
// changing anything. It mirrors the discovery half of Sync (cached
// record first, then find_zone_id + find_record).
// Returns ("", false, nil) when the record does not exist.
func (c *CloudflareClient) LookupIP(domain, zone, rtype string, cached map[string]string) (string, bool, error) {
	var zoneID string
	var rec *DNSRecord
	if cached != nil && cached["zone_id"] != "" && cached["record_id"] != "" {
		zoneID = cached["zone_id"]
		if got := c.GetRecord(zoneID, cached["record_id"]); got != nil && got.Name == domain {
			rec = got
		}
	}
	if rec == nil {
		var err error
		zoneID, err = c.FindZoneID(resolveZone(domain, zone, cached))
		if err != nil {
			return "", false, err
		}
		rec, err = c.FindRecord(zoneID, domain, rtype)
		if err != nil {
			return "", false, err
		}
	}
	if rec == nil {
		return "", false, nil
	}
	return rec.Content, true, nil
}

// Sync mirrors sync: point domain at newIP.
//
//   - Invalid IP -> invalid_ip (no API call).
//   - cached={"zone_id": ..., "record_id": ...} tries GetRecord first and
//     falls back to discovery (find_zone_id + find_record) on a miss.
//   - No record -> no_record. Same content -> unchanged (no PUT sent).
//   - Otherwise PUT, then read back: matching content -> synced,
//     anything else -> failed. Any error -> failed, except a
//     multi-record FindRecord which -> conflict.
func (c *CloudflareClient) Sync(domain, zone, newIP, rtype string, ttl int, proxied bool, cached map[string]string) DDNSResult {
	if !IsValidIP(newIP) {
		return DDNSResult{Status: StatusInvalidIP, IP: newIP, Detail: "IP 无效，跳过"}
	}
	if rtype == "" {
		rtype = "A"
	}
	if ttl <= 0 {
		ttl = 1
	}
	res, err := c.syncOnce(domain, zone, newIP, rtype, ttl, proxied, cached)
	if err != nil {
		if errors.Is(err, ErrMultipleRecords) {
			return DDNSResult{Status: StatusConflict, IP: newIP, Detail: brief(err)}
		}
		return DDNSResult{Status: StatusFailed, IP: newIP, Detail: brief(err)}
	}
	return res
}

func (c *CloudflareClient) syncOnce(domain, zone, newIP, rtype string, ttl int, proxied bool, cached map[string]string) (DDNSResult, error) {
	var zoneID string
	var rec *DNSRecord
	if cached != nil && cached["zone_id"] != "" && cached["record_id"] != "" {
		zoneID = cached["zone_id"]
		if got := c.GetRecord(zoneID, cached["record_id"]); got != nil && got.Name == domain {
			rec = got
		}
	}
	if rec == nil {
		var err error
		zoneID, err = c.FindZoneID(resolveZone(domain, zone, cached))
		if err != nil {
			return DDNSResult{}, err
		}
		rec, err = c.FindRecord(zoneID, domain, rtype)
		if err != nil {
			return DDNSResult{}, err
		}
	}
	if rec == nil {
		return DDNSResult{Status: StatusNoRecord, IP: newIP, ZoneID: zoneID,
			Detail: "Cloudflare 上没有该记录，请先创建"}, nil
	}
	recordID := rec.ID
	current := rec.Content
	if current == newIP {
		return DDNSResult{Status: StatusUnchanged, Changed: false, IP: newIP,
			Previous: current, ZoneID: zoneID, RecordID: recordID}, nil
	}
	if err := c.put("/zones/"+zoneID+"/dns_records/"+recordID,
		map[string]any{"type": rtype, "name": domain, "content": newIP,
			"ttl": ttl, "proxied": proxied}, nil); err != nil {
		return DDNSResult{}, err
	}
	// Verify: read back (by ID first, discovery as fallback).
	after := c.GetRecord(zoneID, recordID)
	if after == nil {
		after, _ = c.FindRecord(zoneID, domain, rtype)
	}
	if after != nil && after.Content == newIP {
		return DDNSResult{Status: StatusSynced, Changed: true, IP: newIP,
			Previous: current, ZoneID: zoneID, RecordID: recordID}, nil
	}
	return DDNSResult{Status: StatusFailed, IP: newIP, Previous: current,
		ZoneID: zoneID, RecordID: recordID, Detail: "PUT 已发但回读不一致"}, nil
}

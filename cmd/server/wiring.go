// Wiring adapters: bridge the concrete clients (aliyun, ddns, notify,
// bot, scheduler) to the small interfaces the api package expects.
// All adapters are constructed per-request where credentials are
// involved; no secrets are cached beyond the process lifetime.
package main

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/aliyun"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/api"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/bot"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/ddns"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/engine"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/notify"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/scheduler"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

// cloudAdapter implements scheduler.Cloud (Refresh + engine.CloudOps)
// and api.AliyunIface for one master key.
type cloudAdapter struct {
	mk  *security.MasterKey
	dns engine.DNSOps
}

func (c *cloudAdapter) clientFor(a db.Account) (*aliyun.AliyunClient, error) {
	secret := c.mk.DecryptSecret(a.AccessKeySecretEnc)
	if a.AccessKeyID == "" || secret == "" {
		return nil, fmt.Errorf("账户 %s 未配齐 AK", a.Name)
	}
	cl := aliyun.NewClient(a.AccessKeyID, secret, a.Region, a.InstanceID)
	cl.Site = a.Site
	return cl, nil
}

func (c *cloudAdapter) clientForKeys(akID, secret, region, instanceID, site string) *aliyun.AliyunClient {
	cl := aliyun.NewClient(akID, secret, region, instanceID)
	cl.Site = site
	return cl
}

// Refresh implements scheduler.CloudRefresher.
func (c *cloudAdapter) Refresh(ctx context.Context, a db.Account, settings map[string]string) (scheduler.Snapshot, error) {
	_ = ctx
	cl, err := c.clientFor(a)
	if err != nil {
		return scheduler.Snapshot{}, err
	}
	info, err := cl.DescribeInstance()
	if err != nil {
		return scheduler.Snapshot{}, err
	}
	traffic, err := cl.GetTrafficGB()
	if err != nil {
		return scheduler.Snapshot{}, err
	}
	out, in := cl.GetNICRates()
	var billing *scheduler.Billing
	if b, err := cl.GetBilling(settings["timezone"]); err == nil && b != nil {
		billing = &scheduler.Billing{Cost: b.Cost, Currency: b.Currency, Balance: b.Balance, BalanceCurrency: b.BalanceCurrency}
	}
	return scheduler.Snapshot{
		Status: info.Status, PublicIP: info.PublicIP,
		InstanceType: info.InstanceType, ZoneID: info.ZoneID,
		TrafficGB: traffic, OutBPS: out, InBPS: in, Billing: billing,
	}, nil
}

// Start implements engine.CloudOps.
func (c *cloudAdapter) Start(account *engine.AccountView) error {
	a, err := db.GetAccount(account.ID)
	if err != nil || a == nil {
		return fmt.Errorf("账户不存在")
	}
	cl, err := c.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.StartInstance()
}

// Stop implements engine.CloudOps.
func (c *cloudAdapter) Stop(account *engine.AccountView, stopCharging bool) error {
	a, err := db.GetAccount(account.ID)
	if err != nil || a == nil {
		return fmt.Errorf("账户不存在")
	}
	cl, err := c.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.StopInstance(stopCharging)
}

// applySnapshot writes a refresh snapshot back to the DB (subset of
// scheduler.refreshOne's persistence, for the single-account API path).
func (c *cloudAdapter) applySnapshot(a db.Account, snap scheduler.Snapshot, settings map[string]string) {
	now := time.Now().Unix()
	updates := map[string]interface{}{
		"instance_status": snap.Status, "public_ip": snap.PublicIP,
		"traffic_used_gb": snap.TrafficGB, "last_seen_at": now,
	}
	if snap.InstanceType != "" {
		updates["instance_type"] = snap.InstanceType
	}
	if snap.ZoneID != "" {
		updates["zone_id"] = snap.ZoneID
	}
	if settings["billing_enabled"] == "1" && snap.Billing != nil {
		updates["billing_month_cost"] = snap.Billing.Cost
		updates["billing_currency"] = snap.Billing.Currency
		if snap.Billing.Balance != nil {
			updates["billing_balance"] = *snap.Billing.Balance
			updates["billing_balance_currency"] = snap.Billing.BalanceCurrency
		}
		updates["billing_updated_at"] = now
	}
	_, _ = db.UpdateAccount(a.ID, updates)
}

// RefreshAccount implements api.AliyunIface.
func (c *cloudAdapter) RefreshAccount(ctx context.Context, a *db.Account) (map[string]interface{}, error) {
	settings, _ := db.GetSettings()
	snap, err := c.Refresh(ctx, *a, settings)
	if err != nil {
		return nil, err
	}
	c.applySnapshot(*a, snap, settings)
	after, _ := db.GetAccount(a.ID)
	if after == nil {
		return map[string]interface{}{"ok": true}, nil
	}
	return map[string]interface{}{"ok": true, "account_id": after.ID, "status": after.InstanceStatus, "public_ip": after.PublicIP}, nil
}

// StartInstance implements api.AliyunIface.
func (c *cloudAdapter) StartInstance(ctx context.Context, a *db.Account) error {
	cl, err := c.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.StartInstance()
}

// StopInstance implements api.AliyunIface (plain stop, KeepCharging).
func (c *cloudAdapter) StopInstance(ctx context.Context, a *db.Account) error {
	cl, err := c.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.StopInstance(false)
}

// RestartInstance implements api.AliyunIface.
func (c *cloudAdapter) RestartInstance(ctx context.Context, a *db.Account) error {
	cl, err := c.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.RebootInstance()
}

// ReplaceEIP implements api.AliyunIface: allocate a new EIP, swap it in,
// move the shared bandwidth package, release the old one. On failure
// after unbinding, the old EIP is re-associated (rollback).
func (c *cloudAdapter) ReplaceEIP(ctx context.Context, a *db.Account) (map[string]interface{}, error) {
	cl, err := c.clientFor(*a)
	if err != nil {
		return nil, err
	}
	old, err := cl.DescribeEIPForInstance()
	if err != nil {
		return nil, err
	}
	if old == nil {
		return nil, fmt.Errorf("该实例未绑定 EIP（轻量服务器不支持换 EIP）")
	}
	oldIP := old.IP
	alloc, err := cl.AllocateEIP(0)
	if err != nil {
		return nil, fmt.Errorf("申请新 EIP 失败：%w", err)
	}
	rollback := func() {
		_ = cl.AssociateEIP(old.AllocationID, a.InstanceID)
		_ = cl.ReleaseEIP(alloc.AllocationID)
	}
	if err := cl.UnassociateEIP(old.AllocationID, a.InstanceID); err != nil {
		_ = cl.ReleaseEIP(alloc.AllocationID)
		return nil, fmt.Errorf("解绑旧 EIP 失败：%w", err)
	}
	if err := cl.WaitEIPUnassociated(0); err != nil {
		rollback()
		return nil, fmt.Errorf("等待旧 EIP 解绑超时：%w", err)
	}
	if err := cl.AssociateEIP(alloc.AllocationID, a.InstanceID); err != nil {
		rollback()
		return nil, fmt.Errorf("绑定新 EIP 失败：%w", err)
	}
	if old.Bandwidth != nil {
		_ = cl.SetEIPBandwidth(alloc.AllocationID, *old.Bandwidth)
	}
	if old.BandwidthPackageID != nil && *old.BandwidthPackageID != "" {
		_ = cl.RemoveEIPFromBandwidthPackage(*old.BandwidthPackageID, old.AllocationID)
		_ = cl.AddEIPToBandwidthPackage(*old.BandwidthPackageID, alloc.AllocationID)
	}
	_ = cl.ReleaseEIP(old.AllocationID)
	_, _ = db.UpdateAccount(a.ID, map[string]interface{}{"public_ip": alloc.IP})
	// Switch DNS for domains currently pointing at this account.
	var dnsDomains []string
	if c.dns != nil {
		domains, _ := db.ListDomains()
		for _, d := range domains {
			if d.CurrentAccountID != nil && *d.CurrentAccountID == a.ID {
				view := engine.DomainView{ID: d.ID, Name: d.Name, Zone: d.Zone, RecordType: d.RecordType, TTL: int(d.TTL), Proxied: d.Proxied == 1}
				if _, err := c.dns.SetRecord(&view, alloc.IP); err == nil {
					dnsDomains = append(dnsDomains, d.Name)
				}
			}
		}
	}
	return map[string]interface{}{
		"old_ip": oldIP, "new_ip": alloc.IP,
		"dns_domains": dnsDomains,
	}, nil
}

// ListRegions implements api.AliyunIface. Without credentials the live
// call cannot be authenticated, so the builtin fallback list is used
// (mirrors Python's failure fallback) — returned as region objects
// ({region_id, local_name, endpoint}), not bare IDs, so the frontend
// dropdown can read local_name.
func (c *cloudAdapter) ListRegions(ctx context.Context, site string) ([]aliyun.Region, error) {
	_ = ctx
	_ = site
	return append([]aliyun.Region(nil), aliyun.BuiltinRegions...), nil
}

// DiscoverRegions implements api.AliyunIface, mirroring Python
// aliyun_discover_regions: full region objects in "all", owned ones
// (with owned:true) in "owned". A DescribeRegions failure is an error
// so the handler answers 502 + fallback_regions (Python
// _regions_error); it is not silently replaced with the builtin list.
func (c *cloudAdapter) DiscoverRegions(ctx context.Context, akID, secret, site string) (map[string]interface{}, error) {
	_ = ctx
	cl := c.clientForKeys(akID, secret, "cn-hongkong", "", site)
	regions, err := cl.DescribeRegions()
	if err != nil {
		return nil, err
	}
	ownedIDs, err := cl.DiscoverInstanceRegions(regions)
	if err != nil {
		return nil, err
	}
	if regions == nil {
		regions = []aliyun.Region{}
	}
	return map[string]interface{}{
		"owned":  ownedRegionViews(regions, ownedIDs),
		"all":    regions,
		"source": "aliyun",
	}, nil
}

// ownedRegionViews merges owned region IDs onto the full region list,
// mirroring Python aliyun_discover_regions: known regions gain
// owned:true; IDs missing from the full list get a minimal entry
// ({region_id, local_name: id, endpoint: "", owned: true}).
func ownedRegionViews(regions []aliyun.Region, ownedIDs []string) []map[string]interface{} {
	byID := make(map[string]aliyun.Region, len(regions))
	for _, r := range regions {
		byID[r.RegionID] = r
	}
	owned := make([]map[string]interface{}, 0, len(ownedIDs))
	for _, rid := range ownedIDs {
		if r, ok := byID[rid]; ok {
			owned = append(owned, map[string]interface{}{
				"region_id": r.RegionID, "local_name": r.LocalName,
				"endpoint": r.Endpoint, "owned": true,
			})
			continue
		}
		owned = append(owned, map[string]interface{}{
			"region_id": rid, "local_name": rid, "endpoint": "", "owned": true,
		})
	}
	return owned
}

// FindInstanceRegion implements api.AliyunIface.
func (c *cloudAdapter) FindInstanceRegion(ctx context.Context, instanceID, akID, secret, site string) (map[string]interface{}, error) {
	_ = ctx
	cl := c.clientForKeys(akID, secret, "cn-hongkong", instanceID, site)
	region, err := cl.FindInstanceRegion(instanceID)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{"instance_id": instanceID, "region_id": region, "source": "aliyun"}, nil
}

// ---- DNS ----

// dnsOps implements engine.DNSOps on top of ddns.CloudflareClient,
// reading settings fresh on every call (so a token change applies
// without a restart). H2: a sync failure returns an error instead of
// false, so execute_plan records it in failed and run_once skips
// persisting that domain.
type dnsOps struct{}

func (dnsOps) SetRecord(domain *engine.DomainView, ip string) (bool, error) {
	st, _ := db.GetSettings()
	token := strings.TrimSpace(st["cloudflare_token"])
	if token == "" {
		_, _ = db.AddEvent("error", "DDNS 未配置", "Cloudflare Token 未配置，无法同步 DNS", nil, int64Ptr(domain.ID), time.Now().Unix())
		return false, fmt.Errorf("Cloudflare Token 未配置，无法同步 DNS")
	}
	if net.ParseIP(strings.TrimSpace(ip)) == nil {
		_, _ = db.AddEvent("error", "备用地址不是 IP",
			fmt.Sprintf("%s 备用地址 %s 不是 IPv4/IPv6，请在 Cloudflare 上为其建 CNAME 或改填 IP", domain.Name, ip),
			nil, int64Ptr(domain.ID), time.Now().Unix())
		return false, fmt.Errorf("备用地址 %s 不是 IP，无法同步 DNS", ip)
	}
	zone := strings.TrimSpace(st["cloudflare_zone"])
	if zone == "" {
		zone = domain.Zone
	}
	if zone == "" {
		if i := strings.Index(domain.Name, "."); i >= 0 {
			zone = domain.Name[i+1:]
		} else {
			zone = domain.Name
		}
	}
	var cached map[string]string
	if row, err := db.GetDNSRecord(domain.ID); err == nil && row != nil && row.ZoneID != "" && row.RecordID != "" {
		cached = map[string]string{"zone_id": row.ZoneID, "record_id": row.RecordID}
	}
	cl := ddns.NewClient(token)
	res := cl.Sync(domain.Name, zone, ip, domain.RecordType, domain.TTL, domain.Proxied, cached)
	if res.Changed {
		_ = db.UpsertDNSRecord(domain.ID, res.ZoneID, res.RecordID, ip, time.Now().Unix())
		_, _ = db.AddEvent("dns_change", "DNS 已同步",
			fmt.Sprintf("%s → %s（%s → %s）", domain.Name, ip, res.Previous, ip),
			nil, int64Ptr(domain.ID), time.Now().Unix())
		return true, nil
	}
	switch res.Status {
	case "failed", "no_record", "invalid_ip", "conflict":
		detail := res.Detail
		if detail == "" {
			detail = res.Status
		}
		_, _ = db.AddEvent("error", "DDNS 同步失败",
			fmt.Sprintf("%s → %s：%s", domain.Name, ip, detail),
			nil, int64Ptr(domain.ID), time.Now().Unix())
		return false, fmt.Errorf("DDNS 同步失败：%s → %s：%s", domain.Name, ip, detail)
	default:
		return false, nil
	}
}

func int64Ptr(v int64) *int64 { return &v }

// ---- Notifier ----

// notifierAdapter adapts notify.Notifier to api.NotifierIface.
type notifierAdapter struct{}

func (notifierAdapter) settings() map[string]string {
	st, _ := db.GetSettings()
	return st
}

func (n notifierAdapter) Test(ctx context.Context) error {
	_ = ctx
	st := n.settings()
	if st["telegram_enabled"] != "1" && st["email_enabled"] != "1" {
		return fmt.Errorf("未配置任何通知渠道")
	}
	nt := &notify.Notifier{Settings: st}
	errs := nt.Send("test", "测试通知", "这是一条测试通知", true)
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (n notifierAdapter) CheckTelegram(ctx context.Context) (map[string]interface{}, error) {
	_ = ctx
	res := notify.CheckTelegram(n.settings())
	steps := make([]map[string]interface{}, 0, len(res.Steps))
	for _, s := range res.Steps {
		steps = append(steps, map[string]interface{}{"name": s.Name, "ok": s.OK, "detail": s.Detail})
	}
	return map[string]interface{}{"ok": res.OK, "steps": steps}, nil
}

func (n notifierAdapter) reportAccounts() []notify.ReportAccount {
	accounts, _ := db.ListAccounts()
	var out []notify.ReportAccount
	for _, a := range accounts {
		ra := notify.ReportAccount{Name: a.Name, InstanceStatus: a.InstanceStatus, PublicIP: a.PublicIP}
		if a.TrafficUsedGB != nil {
			ra.TrafficUsedGB = a.TrafficUsedGB
		}
		out = append(out, ra)
	}
	return out
}

func (n notifierAdapter) DailyPreview(ctx context.Context) (string, error) {
	_ = ctx
	st := n.settings()
	chunks := notify.BuildDailyReport(n.reportAccounts(), time.Now().Format("2006-01-02"), st["site_name"])
	if len(chunks) == 0 {
		return "", nil
	}
	return chunks[0].Text, nil
}

func (n notifierAdapter) TestDaily(ctx context.Context) error {
	_ = ctx
	nt := &notify.Notifier{Settings: n.settings()}
	errs := nt.SendDailyReport(n.reportAccounts(), time.Now().Format("2006-01-02"), true, false, "")
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (n notifierAdapter) SendDaily(ctx context.Context) error {
	return n.TestDaily(ctx)
}

// ---- Bot ----

// botAdapter adapts bot.Bot to api.BotIface.
type botAdapter struct {
	b *bot.Bot
}

func (a botAdapter) IsConfigured() bool {
	return a.b != nil && a.b.IsConfigured()
}

func (a botAdapter) SendMessage(ctx context.Context, text string) error {
	if a.b == nil {
		return fmt.Errorf("机器人未配置")
	}
	return a.b.SendMessage(ctx, text)
}

// botOps adapts cloudAdapter + db to bot.AccountOps.
type botOps struct {
	cloud *cloudAdapter
}

func (o botOps) Start(accountID int64) error {
	a, err := db.GetAccount(accountID)
	if err != nil || a == nil {
		return fmt.Errorf("账户不存在")
	}
	return o.cloud.StartInstance(context.Background(), a)
}

func (o botOps) Stop(accountID int64, stopCharging bool) error {
	a, err := db.GetAccount(accountID)
	if err != nil || a == nil {
		return fmt.Errorf("账户不存在")
	}
	cl, err := o.cloud.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.StopInstance(stopCharging)
}

func (o botOps) ReplaceEIP(accountID int64) (bot.EIPResult, error) {
	a, err := db.GetAccount(accountID)
	if err != nil || a == nil {
		return bot.EIPResult{}, fmt.Errorf("账户不存在")
	}
	res, err := o.cloud.ReplaceEIP(context.Background(), a)
	if err != nil {
		return bot.EIPResult{}, err
	}
	oldIP, _ := res["old_ip"].(string)
	newIP, _ := res["new_ip"].(string)
	return bot.EIPResult{OldIP: oldIP, NewIP: newIP}, nil
}

func (o botOps) UpdateAccount(accountID int64, data map[string]interface{}) error {
	_, err := db.UpdateAccount(accountID, data)
	return err
}

var (
	_ api.AliyunIface   = (*cloudAdapter)(nil)
	_ scheduler.Cloud   = (*cloudAdapter)(nil)
	_ api.NotifierIface = (*notifierAdapter)(nil)
	_ api.BotIface      = (*botAdapter)(nil)
	_ engine.DNSOps     = dnsOps{}
	_ bot.AccountOps    = (*botOps)(nil)
)

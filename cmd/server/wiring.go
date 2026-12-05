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

// StopInstance implements api.AliyunIface: stopCharging selects
// StopCharging (default, Python stop_account) vs KeepCharging.
func (c *cloudAdapter) StopInstance(ctx context.Context, a *db.Account, stopCharging bool) error {
	cl, err := c.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.StopInstance(stopCharging)
}

// RestartInstance implements api.AliyunIface.
func (c *cloudAdapter) RestartInstance(ctx context.Context, a *db.Account) error {
	cl, err := c.clientFor(*a)
	if err != nil {
		return err
	}
	return cl.RebootInstance()
}

// ReplaceEIP implements api.AliyunIface, mirroring Python
// app/api.py replace_eip exactly:
//
//	① allocate a new EIP -> ② unassociate the old one -> wait ->
//	③ associate the new one -> ④ match the old bandwidth ->
//	⑤ refresh the instance IP and verify it is the new IP, then
//	switch DNS to the new IP (any failure here rolls back) ->
//	⑤b move the shared bandwidth package (warn only) ->
//	⑥ release the old EIP (warn only, DNS has already moved).
//
// Any failure after step ① rolls back (release the new EIP, re-bind
// the old one if it was unbound) and is reported as 400 with an
// error event + eip_replace notification; success records an info
// event + notification. The old EIP is only released at step ⑥.
func (c *cloudAdapter) ReplaceEIP(ctx context.Context, a *db.Account) (map[string]interface{}, error) {
	cl, err := c.clientFor(*a)
	if err != nil {
		return nil, err
	}
	if aliyun.IsSWASInstanceID(a.InstanceID) {
		return nil, fmt.Errorf("轻量应用服务器没有 EIP，不能更换 EIP")
	}
	old, err := cl.DescribeEIPForInstance()
	if err != nil {
		return nil, fmt.Errorf("查询当前 EIP 失败：%w", err)
	}
	if old == nil || old.AllocationID == "" || old.IP == "" {
		return nil, fmt.Errorf("该实例当前未绑定 EIP，不能更换 EIP")
	}
	oldIP, oldAlloc := old.IP, old.AllocationID
	oldBW := 0
	if old.Bandwidth != nil {
		oldBW = *old.Bandwidth
	}
	oldPkg := ""
	if old.BandwidthPackageID != nil {
		oldPkg = *old.BandwidthPackageID
	}
	// ① 申请新 EIP（失败则旧 IP 一点没动）。
	alloc, err := cl.AllocateEIP(oldBW)
	if err != nil {
		return nil, fmt.Errorf("申请新 EIP 失败：%w（旧 IP 未动）", err)
	}
	newIP, newAlloc := alloc.IP, alloc.AllocationID
	var oldUnassociated, newAssociated bool
	fail := func(stepErr error) (map[string]interface{}, error) {
		note := c.rollbackReplaceEIP(cl, a.InstanceID, oldAlloc, oldIP, newAlloc, oldUnassociated, newAssociated)
		// Re-refresh so the stored IP matches the instance's real IP.
		_, _ = c.RefreshAccount(ctx, a)
		detail := fmt.Sprintf("%s 更换 EIP 失败：%s；%s", a.Name, stepErr, note)
		_, _ = db.AddEvent("error", "更换 EIP 失败", detail, &a.ID, nil, time.Now().Unix())
		st, _ := db.GetSettings()
		(&notify.Notifier{Settings: st}).Send("eip_replace", "更换 EIP 失败", detail, false)
		return nil, fmt.Errorf("更换 EIP 失败：%s；%s", stepErr, note)
	}
	// ② 解绑旧 EIP，等解绑真正生效再绑新 EIP。
	if err := cl.UnassociateEIP(oldAlloc, a.InstanceID); err != nil {
		return fail(fmt.Errorf("解绑旧 EIP 失败：%w", err))
	}
	oldUnassociated = true
	if err := cl.WaitEIPUnassociated(0); err != nil {
		return fail(fmt.Errorf("等待旧 EIP 解绑超时：%w", err))
	}
	// ③ 绑定新 EIP。
	if err := cl.AssociateEIP(newAlloc, a.InstanceID); err != nil {
		return fail(fmt.Errorf("绑定新 EIP 失败：%w", err))
	}
	newAssociated = true
	// ④ 带宽与旧 EIP 一致（查不到旧带宽时跳过）。
	if oldBW > 0 {
		if err := cl.SetEIPBandwidth(newAlloc, oldBW); err != nil {
			return fail(fmt.Errorf("设置新 EIP 带宽失败：%w", err))
		}
	}
	// ⑤ 刷新实例 IP 并校验库里 IP 确为新 IP，再把 DNS 指向新 IP。
	refreshed, err := c.RefreshAccount(ctx, a)
	if err != nil {
		return fail(fmt.Errorf("刷新实例 IP 失败：%w", err))
	}
	pubIP, _ := refreshed["public_ip"].(string)
	if pubIP != newIP {
		return fail(fmt.Errorf("刷新后实例 IP 仍为 %s，不是新 EIP %s", emptyOr(pubIP, "空"), newIP))
	}
	dnsDomains, err := c.refreshDNSForAccount(a.ID, newIP)
	if err != nil {
		return fail(err)
	}
	// ⑤b 共享带宽包：旧 EIP 移出包、新 EIP 加入包。DNS 已切走，失败
	// 只告警不回滚。
	var warnings []string
	pkgNote := ""
	if oldPkg != "" {
		if err := cl.RemoveEIPFromBandwidthPackage(oldPkg, oldAlloc); err != nil {
			warnings = append(warnings, fmt.Sprintf("旧 EIP 移出共享带宽包失败（%s），请手动移出", aliyun.BriefError(err)))
		}
		if err := cl.AddEIPToBandwidthPackage(oldPkg, newAlloc); err != nil {
			warnings = append(warnings, fmt.Sprintf("新 EIP 加入共享带宽包失败（%s），请手动加入", aliyun.BriefError(err)))
		} else {
			pkgNote = fmt.Sprintf("；新 EIP 已加入共享带宽包 %s", oldPkg)
		}
	}
	// ⑥ 释放旧 EIP（DNS 已切走；失败只告警，不推翻已成功的结果）。
	if err := cl.ReleaseEIP(oldAlloc); err != nil {
		warnings = append(warnings, fmt.Sprintf("旧 EIP %s 释放失败（%s），请手动释放", oldIP, aliyun.BriefError(err)))
	}
	warning := strings.Join(warnings, "；")
	warnSuffix := ""
	if warning != "" {
		warnSuffix = "；" + warning
	}
	_, _ = db.AddEvent("info", "更换 EIP",
		fmt.Sprintf("%s EIP 已更换：%s → %s%s%s", a.Name, oldIP, newIP, pkgNote, warnSuffix),
		&a.ID, nil, time.Now().Unix())
	st, _ := db.GetSettings()
	dnsNote := ""
	if len(dnsDomains) > 0 {
		dnsNote = fmt.Sprintf("；DNS 已切：%s", strings.Join(dnsDomains, ", "))
	}
	(&notify.Notifier{Settings: st}).Send("eip_replace", "EIP 已更换",
		fmt.Sprintf("%s EIP 已更换：%s → %s%s%s%s", a.Name, oldIP, newIP, dnsNote, pkgNote, warnSuffix), false)
	return map[string]interface{}{
		"old_ip": oldIP, "new_ip": newIP,
		"dns_domains": dnsDomains, "warning": warning,
	}, nil
}

// rollbackReplaceEIP mirrors Python _rollback_replace_eip: the new EIP
// is always released (it must not sit idle consuming quota); the old
// EIP is re-bound only if it was actually unbound, and never released
// mid-flow. Returns the Chinese status note for the user.
func (c *cloudAdapter) rollbackReplaceEIP(cl *aliyun.AliyunClient, iid, oldAlloc, oldIP, newAlloc string, oldUnassociated, newAssociated bool) string {
	var notes []string
	if newAssociated {
		if err := cl.UnassociateEIP(newAlloc, iid); err != nil {
			notes = append(notes, "新 EIP 解绑失败")
		} else {
			notes = append(notes, "新 EIP 已解绑")
			// Wait for the unbind to take effect before releasing
			// and re-binding; a timeout here does not stop recovery.
			_ = cl.WaitEIPUnassociated(0)
		}
	}
	if err := cl.ReleaseEIP(newAlloc); err != nil {
		notes = append(notes, "新 EIP 释放失败，请到阿里云控制台手动释放")
	} else {
		notes = append(notes, "新 EIP 已释放")
	}
	if oldUnassociated {
		if err := cl.AssociateEIP(oldAlloc, iid); err != nil {
			notes = append(notes, fmt.Sprintf("旧 EIP %s 未释放但已解绑，实例当前无公网 IP，请手动处理", oldIP))
		} else {
			notes = append(notes, fmt.Sprintf("旧 EIP %s 已重新绑回，实例恢复使用旧 IP", oldIP))
		}
	} else {
		notes = append(notes, fmt.Sprintf("旧 EIP %s 未动，实例仍使用旧 IP", oldIP))
	}
	return strings.Join(notes, "；")
}

// refreshDNSForAccount mirrors Python _refresh_dns_for_account: only
// domains currently served by this account are moved; a domain whose
// current IP is already the new one counts as done; after set_record
// the cached dns_records row must show the new IP, otherwise the whole
// replacement fails (and rolls back).
func (c *cloudAdapter) refreshDNSForAccount(aid int64, newIP string) ([]string, error) {
	done := []string{}
	domains, _ := db.ListDomains()
	for _, d := range domains {
		if d.CurrentAccountID == nil || *d.CurrentAccountID != aid {
			continue
		}
		if d.CurrentIP == newIP {
			done = append(done, d.Name)
			continue
		}
		if c.dns == nil {
			return nil, fmt.Errorf("DNS 同步失败：%s 未指向新 IP %s", d.Name, newIP)
		}
		view := engine.DomainView{ID: d.ID, Name: d.Name, Zone: d.Zone, RecordType: d.RecordType, TTL: int(d.TTL), Proxied: d.Proxied == 1}
		if _, err := c.dns.SetRecord(&view, newIP); err != nil {
			return nil, fmt.Errorf("DNS 同步失败：%s 未指向新 IP %s", d.Name, newIP)
		}
		rec, rerr := db.GetDNSRecord(d.ID)
		if rerr != nil || rec == nil || rec.IP != newIP {
			return nil, fmt.Errorf("DNS 同步失败：%s 未指向新 IP %s", d.Name, newIP)
		}
		done = append(done, d.Name)
	}
	return done, nil
}

func emptyOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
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

// CurrentIP 只读 Cloudflare 上的真实记录，不改任何东西。Token 未配
// 或查询失败时返回 checked=false，本轮调度按以前的行为继续，不报错
// 也不写事件——核对是尽力而为，失败不该打断调度。
func (dnsOps) CurrentIP(domain *engine.DomainView) (string, bool, error) {
	st, _ := db.GetSettings()
	token := strings.TrimSpace(st["cloudflare_token"])
	if token == "" {
		return "", false, fmt.Errorf("Cloudflare Token 未配置，无法核对 DNS")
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
	return cl.LookupIP(domain.Name, zone, domain.RecordType, cached)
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
	warning, _ := res["warning"].(string)
	var dnsDomains []string
	if arr, ok := res["dns_domains"].([]string); ok {
		dnsDomains = arr
	}
	return bot.EIPResult{OldIP: oldIP, NewIP: newIP, DNSDomains: dnsDomains, Warning: warning}, nil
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

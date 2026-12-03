package backup

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/config"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/db"
	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/security"
)

func setupTestService(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir:       dir,
		DBPath:        filepath.Join(dir, "cdt.db"),
		MasterKeyPath: filepath.Join(dir, "master.key"),
		TZ:            "Asia/Shanghai",
	}
	db.Close()
	if err := db.InitDB(cfg); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	conn, err := db.Connect(cfg.DBPath)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	mk := security.NewMasterKey(cfg.MasterKeyPath)
	if _, err := mk.Get(); err != nil {
		t.Fatalf("MasterKey.Get: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return New(conn, mk), dir
}

// jsonRoundTrip simulates a backup file on disk: marshal then
// unmarshal, so numbers become float64 like a real restore.
func jsonRoundTrip(t *testing.T, data map[string]interface{}) map[string]interface{} {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out map[string]interface{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	return out
}

func seedTestData(t *testing.T) {
	t.Helper()
	if _, err := db.CreateGroup(map[string]interface{}{
		"name": "分组A", "switch_mode": "time", "fixed_switch_time": "08:30",
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := db.CreateAccount(map[string]interface{}{
		"name": "账号1", "access_key_id": "AKID",
		"access_key_secret_enc": "aesgcm$placeholder",
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if _, err := db.CreateDomain(map[string]interface{}{
		"name": "example.com", "group_id": int64(1),
	}); err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if _, err := db.AddEvent("info", "测试事件", "", nil, nil, 1700000000); err != nil {
		t.Fatalf("AddEvent: %v", err)
	}
	if err := db.SetFlag("test_flag", "1"); err != nil {
		t.Fatalf("SetFlag: %v", err)
	}
}

// TestRoundTrip: export -> delete data -> restore -> everything is back.
func TestRoundTrip(t *testing.T) {
	svc, _ := setupTestService(t)
	seedTestData(t)

	data, err := svc.BuildBackup()
	if err != nil {
		t.Fatalf("BuildBackup: %v", err)
	}
	if data["version"] != Version {
		t.Fatalf("version = %v, want %d", data["version"], Version)
	}
	keyB64, _ := data["master_key_b64"].(string)
	if keyB64 == "" {
		t.Fatal("master_key_b64 missing")
	}
	key, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil || len(key) != 32 {
		t.Fatalf("master_key_b64 decodes to %d bytes, err=%v", len(key), err)
	}
	groups, _ := data["groups"].([]map[string]interface{})
	if len(groups) != 2 {
		t.Fatalf("groups = %d rows, want 2 (默认分组 + 分组A)", len(groups))
	}
	accounts, _ := data["accounts"].([]map[string]interface{})
	if len(accounts) != 1 || accounts[0]["name"] != "账号1" {
		t.Fatalf("accounts = %v, want 1 row named 账号1", accounts)
	}

	// Mutate the live DB, then restore from the JSON round-tripped file.
	accts, _ := db.ListAccounts()
	for _, a := range accts {
		if err := db.DeleteAccount(a.ID); err != nil {
			t.Fatalf("DeleteAccount: %v", err)
		}
	}
	if err := db.DeleteGroup(2); err != nil {
		t.Fatalf("DeleteGroup: %v", err)
	}
	restored, err := svc.RestoreBackup(jsonRoundTrip(t, data))
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	if restored["accounts"] != 1 || restored["groups"] != 2 || restored["domains"] != 1 {
		t.Fatalf("counts = %v, want accounts=1 groups=2 domains=1", restored)
	}
	accts, _ = db.ListAccounts()
	if len(accts) != 1 || accts[0].Name != "账号1" {
		t.Fatalf("accounts after restore = %v, want 账号1", accts)
	}
	gs, _ := db.ListGroups()
	found := false
	for _, g := range gs {
		if g.Name == "分组A" && g.FixedSwitchTime != nil && *g.FixedSwitchTime == "08:30" {
			found = true
		}
	}
	if !found {
		t.Fatalf("分组A with fixed_switch_time 08:30 missing after restore: %+v", gs)
	}
	if got := db.GetFlag("test_flag"); got != "1" {
		t.Fatalf("test_flag = %q, want 1", got)
	}
}

// TestInvalidBackups: every malformed backup is rejected and the
// live database is left untouched.
func TestInvalidBackups(t *testing.T) {
	svc, _ := setupTestService(t)
	seedTestData(t)

	good, err := svc.BuildBackup()
	if err != nil {
		t.Fatalf("BuildBackup: %v", err)
	}
	newKey := make([]byte, 10)
	_, _ = rand.Read(newKey)

	cases := map[string]func(map[string]interface{}){
		"version=2": func(d map[string]interface{}) {
			d["version"] = 2
		},
		"version 缺失": func(d map[string]interface{}) {
			delete(d, "version")
		},
		"settings 不是对象": func(d map[string]interface{}) {
			d["settings"] = "nope"
		},
		"flags 不是对象": func(d map[string]interface{}) {
			d["flags"] = 42
		},
		"groups 不是列表": func(d map[string]interface{}) {
			d["groups"] = map[string]interface{}{}
		},
		"行不是对象": func(d map[string]interface{}) {
			d["events"] = []interface{}{"nope"}
		},
		"账户缺少名称": func(d map[string]interface{}) {
			accts := d["accounts"].([]interface{})
			accts[0] = map[string]interface{}{"id": 99}
			d["accounts"] = accts
		},
		"settings 里 fixed_switch_time 非法": func(d map[string]interface{}) {
			s := d["settings"].(map[string]interface{})
			s["fixed_switch_time"] = "25:00"
		},
		"groups 里 fixed_switch_time 非法": func(d map[string]interface{}) {
			gs := d["groups"].([]interface{})
			gs[1].(map[string]interface{})["fixed_switch_time"] = "9:30"
		},
		"主密钥不是合法 base64": func(d map[string]interface{}) {
			d["master_key_b64"] = "!!!not-base64!!!"
		},
		"主密钥太短": func(d map[string]interface{}) {
			d["master_key_b64"] = base64.StdEncoding.EncodeToString(newKey)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			data := jsonRoundTrip(t, good)
			mutate(data)
			if _, err := svc.RestoreBackup(data); err == nil {
				t.Fatalf("RestoreBackup accepted an invalid backup (%s)", name)
			}
		})
	}

	// The live DB must be untouched after all the rejected restores.
	accts, _ := db.ListAccounts()
	if len(accts) != 1 {
		t.Fatalf("accounts after rejected restores = %d, want 1", len(accts))
	}
	gs, _ := db.ListGroups()
	if len(gs) != 2 {
		t.Fatalf("groups after rejected restores = %d, want 2", len(gs))
	}
}

// TestKeyWrittenBeforeCommit: the new key is written before the DB
// transaction commits, and a DB failure rolls the old key back.
func TestKeyWrittenBeforeCommit(t *testing.T) {
	svc, dir := setupTestService(t)
	seedTestData(t)
	keyPath := filepath.Join(dir, "master.key")
	oldKey, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read old key: %v", err)
	}
	if len(oldKey) != 32 {
		t.Fatalf("old key = %d bytes, want 32", len(oldKey))
	}

	data, err := svc.BuildBackup()
	if err != nil {
		t.Fatalf("BuildBackup: %v", err)
	}
	// A brand-new key, so we can tell whether it was written.
	newKey := make([]byte, 32)
	if _, err := rand.Read(newKey); err != nil {
		t.Fatalf("rand: %v", err)
	}
	data["master_key_b64"] = base64.StdEncoding.EncodeToString(newKey)
	// Break the DB part: duplicate group id=1 violates the PK, so the
	// transaction fails after the key has already been written.
	groups := data["groups"].([]map[string]interface{})
	dup := map[string]interface{}{}
	for k, v := range groups[0] {
		dup[k] = v
	}
	data["groups"] = append(append([]map[string]interface{}{}, groups...), dup)

	if _, err := svc.RestoreBackup(jsonRoundTrip(t, data)); err == nil {
		t.Fatal("RestoreBackup succeeded with a duplicate group id")
	}
	// The key file must be back to the old key.
	after, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key after failed restore: %v", err)
	}
	if !bytes.Equal(after, oldKey) {
		t.Fatal("master key was NOT rolled back after DB failure")
	}
	// And the database must be unchanged.
	accts, _ := db.ListAccounts()
	if len(accts) != 1 {
		t.Fatalf("accounts after failed restore = %d, want 1", len(accts))
	}
	gs, _ := db.ListGroups()
	if len(gs) != 2 {
		t.Fatalf("groups after failed restore = %d, want 2", len(gs))
	}
}

// TestDefaultGroupGuaranteed: a backup without the default group
// restores it, unless flags.default_group_removed=1.
func TestDefaultGroupGuaranteed(t *testing.T) {
	svc, _ := setupTestService(t)
	seedTestData(t)
	data, err := svc.BuildBackup()
	if err != nil {
		t.Fatalf("BuildBackup: %v", err)
	}
	data["groups"] = []map[string]interface{}{
		{"id": 7, "name": "只剩它", "switch_mode": "time", "created_at": 1700000000},
	}
	data["domains"] = []map[string]interface{}{
		{"id": 3, "name": "orphan.example.com", "group_id": 99, "created_at": 1700000000},
	}
	if _, err := svc.RestoreBackup(jsonRoundTrip(t, data)); err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	g, err := db.GetGroup(1)
	if err != nil || g == nil {
		t.Fatalf("default group missing after restore: %v", err)
	}
	doms, _ := db.ListDomains()
	if len(doms) != 1 || doms[0].GroupID == nil || *doms[0].GroupID != 1 {
		t.Fatalf("orphan domain not re-homed to default group: %+v", doms)
	}
}

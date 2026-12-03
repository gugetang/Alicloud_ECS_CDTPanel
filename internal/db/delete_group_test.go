package db

import (
	"errors"
	"testing"
)

// TestDeleteGroupParity mirrors Python app/db.py delete_group: members
// are only unlinked (their primary group_id falls through to the first
// remaining group, or NULL), a group with a bound domain is refused,
// deleting the default group records flags.default_group_removed, and
// the group's scheduler flags are cleared.
func TestDeleteGroupParity(t *testing.T) {
	testDB(t)
	g2, err := CreateGroup(map[string]interface{}{"name": "G2"})
	if err != nil {
		t.Fatalf("CreateGroup G2: %v", err)
	}
	// A: groups [1, 2], primary 1. B: group [2] only, primary 2.
	a, err := CreateAccount(map[string]interface{}{"name": "HK-A", "group_id": float64(1)})
	if err != nil {
		t.Fatalf("CreateAccount A: %v", err)
	}
	if err := SetAccountGroups(a.ID, []int64{1, g2.ID}); err != nil {
		t.Fatalf("SetAccountGroups A: %v", err)
	}
	b, err := CreateAccount(map[string]interface{}{"name": "HK-B", "group_id": float64(g2.ID)})
	if err != nil {
		t.Fatalf("CreateAccount B: %v", err)
	}
	// Stale scheduler flags for group 1: must not survive the delete.
	if err := SetFlag("fixed_done:1", "2026-12-03"); err != nil {
		t.Fatalf("SetFlag: %v", err)
	}
	if err := SetFlag("last_time_switch:1", "1700000000"); err != nil {
		t.Fatalf("SetFlag: %v", err)
	}

	// Group 2 has a bound domain -> refuse, nothing changes.
	if _, err := CreateDomain(map[string]interface{}{"name": "example.com", "group_id": float64(g2.ID)}); err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if err := DeleteGroup(g2.ID); !errors.Is(err, ErrGroupHasDomains) {
		t.Fatalf("DeleteGroup 有域名分组 err = %v, 期望 ErrGroupHasDomains", err)
	}
	if g, _ := GetGroup(g2.ID); g == nil {
		t.Fatal("被拒绝删除后分组 2 不应消失")
	}

	// Delete group 1: A falls through to group 2, B untouched, flags cleared.
	if err := DeleteGroup(1); err != nil {
		t.Fatalf("DeleteGroup(1): %v", err)
	}
	row, _ := GetAccount(a.ID)
	if row.GroupID == nil || *row.GroupID != g2.ID {
		t.Fatalf("删组后 A group_id = %v, 期望 %d", row.GroupID, g2.ID)
	}
	if gids, _ := GetAccountGroupIDs(a.ID); len(gids) != 1 || gids[0] != g2.ID {
		t.Fatalf("删组后 A account_groups = %v, 期望 [%d]", gids, g2.ID)
	}
	rowB, _ := GetAccount(b.ID)
	if rowB.GroupID == nil || *rowB.GroupID != g2.ID {
		t.Fatalf("删组后 B group_id = %v, 期望 %d", rowB.GroupID, g2.ID)
	}
	if got := GetFlag("default_group_removed"); got != "1" {
		t.Fatalf("default_group_removed = %q, 期望 1", got)
	}
	if got := GetFlag("fixed_done:1"); got != "" {
		t.Fatalf("fixed_done:1 = %q, 删组后应清理", got)
	}
	if got := GetFlag("last_time_switch:1"); got != "" {
		t.Fatalf("last_time_switch:1 = %q, 删组后应清理", got)
	}
	if g, _ := GetGroup(1); g != nil {
		t.Fatal("分组 1 应已删除")
	}
}

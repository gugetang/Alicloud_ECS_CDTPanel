package security

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMasterKeyCreateAndRoundtrip(t *testing.T) {
	dir := t.TempDir()
	mk := NewMasterKey(filepath.Join(dir, "master.key"))
	key, err := mk.Get()
	if err != nil || len(key) != 32 {
		t.Fatalf("Get: %v len=%d", err, len(key))
	}
	if mk.Rotated {
		t.Fatalf("fresh install must not be marked rotated")
	}
	enc, err := mk.EncryptSecret("LTAI-test-secret")
	if err != nil || enc == "" {
		t.Fatalf("EncryptSecret: %v", err)
	}
	if got := mk.DecryptSecret(enc); got != "LTAI-test-secret" {
		t.Fatalf("roundtrip = %q", got)
	}
	// Backup must exist and decrypt with the same key.
	mk2 := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk2.Get(); err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if got := mk2.DecryptSecret(enc); got != "LTAI-test-secret" {
		t.Fatalf("second instance roundtrip = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key.bak")); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
}

func TestMasterKeyCorruptRestoresFromBackup(t *testing.T) {
	dir := t.TempDir()
	mk := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk.Get(); err != nil {
		t.Fatal(err)
	}
	enc, _ := mk.EncryptSecret("secret-xyz")
	// Corrupt the main key file.
	if err := os.WriteFile(filepath.Join(dir, "master.key"), []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	mk2 := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk2.Get(); err != nil {
		t.Fatalf("Get after corruption: %v", err)
	}
	if !mk2.RecoveredFromBackup {
		t.Fatalf("expected auto-restore from backup")
	}
	if got := mk2.DecryptSecret(enc); got != "secret-xyz" {
		t.Fatalf("after restore roundtrip = %q", got)
	}
}

func TestMasterKeyCorruptNoBackupRotatesAndStarts(t *testing.T) {
	dir := t.TempDir()
	mk := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk.Get(); err != nil {
		t.Fatal(err)
	}
	enc, _ := mk.EncryptSecret("secret-xyz")
	// Corrupt main key AND remove the backup: panel must still start.
	os.WriteFile(filepath.Join(dir, "master.key"), []byte("short"), 0600)
	os.Remove(filepath.Join(dir, "master.key.bak"))
	mk2 := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk2.Get(); err != nil {
		t.Fatalf("Get must not refuse to start: %v", err)
	}
	if !mk2.Rotated {
		t.Fatalf("expected Rotated=true")
	}
	// Old secret is undecryptable and detectable.
	if mk2.SecretDecryptable(enc) {
		t.Fatalf("old secret must not decrypt with the new key")
	}
	if got := mk2.DecryptSecret(enc); got != "" {
		t.Fatalf("old secret decrypt = %q, want empty", got)
	}
	// New secrets work fine with the new key.
	enc2, _ := mk2.EncryptSecret("new-secret")
	if got := mk2.DecryptSecret(enc2); got != "new-secret" {
		t.Fatalf("new secret roundtrip = %q", got)
	}
}

func TestMasterKeyStatus(t *testing.T) {
	dir := t.TempDir()
	mk := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk.Get(); err != nil {
		t.Fatal(err)
	}
	if st := mk.Status(); st["status"] != "ok" || st["detail"] != "" {
		t.Fatalf("fresh status = %v", st)
	}
	// Corrupt main key with no valid backup: regenerated.
	os.WriteFile(filepath.Join(dir, "master.key"), []byte("short"), 0600)
	os.Remove(filepath.Join(dir, "master.key.bak"))
	mk2 := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk2.Get(); err != nil {
		t.Fatal(err)
	}
	st := mk2.Status()
	if st["status"] != "regenerated" {
		t.Fatalf("rotated status = %v", st)
	}
	if st["detail"] == "" {
		t.Fatalf("regenerated detail must not be empty")
	}
	// Corrupt main key with a valid backup: restored_from_backup.
	dir3 := t.TempDir()
	mk3 := NewMasterKey(filepath.Join(dir3, "master.key"))
	if _, err := mk3.Get(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir3, "master.key"), []byte("short"), 0600)
	mk4 := NewMasterKey(filepath.Join(dir3, "master.key"))
	if _, err := mk4.Get(); err != nil {
		t.Fatal(err)
	}
	if st := mk4.Status(); st["status"] != "restored_from_backup" {
		t.Fatalf("restored status = %v", st)
	}
}

func TestPasswordRoundtrip(t *testing.T) {
	h, err := HashPassword("correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("correct-horse", h) {
		t.Fatalf("correct password rejected")
	}
	if VerifyPassword("wrong", h) {
		t.Fatalf("wrong password accepted")
	}
	if VerifyPassword("x", "garbage") {
		t.Fatalf("garbage hash accepted")
	}
}

func TestSessions(t *testing.T) {
	tok := NewSession()
	if !CheckSession(tok) {
		t.Fatalf("fresh session rejected")
	}
	RevokeSession(tok)
	if CheckSession(tok) {
		t.Fatalf("revoked session accepted")
	}
	if CheckSession("") || CheckSession("nope") {
		t.Fatalf("empty/unknown session accepted")
	}
}

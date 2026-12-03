package security

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// H-B7: EncryptSecret("") returns "" and must not create the key file.
func TestHighB7EncryptEmptyNoKeyFile(t *testing.T) {
	dir := t.TempDir()
	mk := NewMasterKey(filepath.Join(dir, "master.key"))
	out, err := mk.EncryptSecret("")
	if err != nil || out != "" {
		t.Fatalf("EncryptSecret(\"\") = %q, err=%v, want \"\"", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !os.IsNotExist(err) {
		t.Fatalf("EncryptSecret(\"\") created the key file")
	}
}

// H-B8: a rotated key file must be visible immediately (no in-process
// cache); the old code froze the first-read key in memory.
func TestHighB8RotationVisible(t *testing.T) {
	dir := t.TempDir()
	mk := NewMasterKey(filepath.Join(dir, "master.key"))
	k1, err := mk.Get()
	if err != nil {
		t.Fatal(err)
	}
	k2 := make([]byte, 32)
	for i := range k2 {
		k2[i] = byte(200 + i%56)
	}
	// Rotate the key file out from under the running instance (and its
	// backup, so Get() cannot "restore" the old one).
	if err := os.WriteFile(filepath.Join(dir, "master.key"), k2, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "master.key.bak"), k2, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := mk.Get()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, k2) {
		t.Fatalf("Get after rotation returned the stale cached key")
	}
	if bytes.Equal(got, k1) {
		t.Fatalf("Get after rotation returned the old key")
	}
	// A secret encrypted with the new key must decrypt via the same
	// (already-running) instance.
	enc, err := mk.EncryptSecret("after-rotation")
	if err != nil {
		t.Fatal(err)
	}
	if mk.DecryptSecret(enc) != "after-rotation" {
		t.Fatalf("roundtrip with rotated key failed")
	}
}

// H-B9: backup skips rewriting when the backup already holds the same
// key; atomic writes are 0600 and leave no fixed-temp file behind.
func TestHighB9BackupSkipSameAndAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	mk := NewMasterKey(filepath.Join(dir, "master.key"))
	if _, err := mk.Get(); err != nil {
		t.Fatal(err)
	}
	bak := filepath.Join(dir, "master.key.bak")
	st1, err := os.Stat(bak)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := mk.Get(); err != nil {
		t.Fatal(err)
	}
	st2, err := os.Stat(bak)
	if err != nil {
		t.Fatal(err)
	}
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("backup rewritten although the key did not change (mtime %v -> %v)", st1.ModTime(), st2.ModTime())
	}
	if st2.Mode().Perm() != 0600 {
		t.Fatalf("backup mode = %o, want 0600", st2.Mode().Perm())
	}
	// WriteAtomic: 0600, exact content, no leftover temp file.
	newKey := make([]byte, 32)
	for i := range newKey {
		newKey[i] = byte(i + 1)
	}
	if err := mk.WriteAtomic(newKey); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, "master.key"))
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("WriteAtomic mode = %v, err=%v, want 0600", st.Mode(), err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "master.key"))
	if !bytes.Equal(raw, newKey) {
		t.Fatalf("WriteAtomic content mismatch")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("leftover temp file after atomic write: %s", e.Name())
		}
	}
	// Corrupt twice in a row: two distinct archive files (nanosecond
	// suffix), not one overwriting the other.
	for i := 0; i < 2; i++ {
		if err := os.WriteFile(filepath.Join(dir, "master.key"), []byte("short"), 0600); err != nil {
			t.Fatal(err)
		}
		mk2 := NewMasterKey(filepath.Join(dir, "master.key"))
		if _, err := mk2.Get(); err != nil {
			t.Fatal(err)
		}
	}
	arch := 0
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		if len(e.Name()) > len("master.key.corrupt-") && e.Name()[:len("master.key.corrupt-")] == "master.key.corrupt-" {
			arch++
		}
	}
	if arch != 2 {
		t.Fatalf("corrupt archives = %d, want 2", arch)
	}
}

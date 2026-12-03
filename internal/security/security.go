// Package security mirrors Python app/security.py, with the H3-both
// behaviour the user chose: master.key is auto-backed-up and
// auto-restored when corrupt; if no valid backup exists the panel
// still starts (with a new key) and accounts whose AK no longer
// decrypts are flagged for re-entry instead of refusing to start.
//
// Compatibility is hard: key file is 32 raw bytes, 0600; secrets are
// stored as "aesgcm$"+base64(nonce12+ciphertext+tag); passwords are
// "pbkdf2_sha256$260000$b64(salt)$b64(hash)".
package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

const (
	// PBKDF2Rounds mirrors Python PBKDF2_ROUNDS.
	PBKDF2Rounds = 260000
	// SessionTTL mirrors Python SESSION_TTL.
	SessionTTL = 14 * 24 * time.Hour
	// LockSeconds / MaxFails mirror Python login rate limiting.
	LockSeconds = 900
	MaxFails    = 5
)

var (
	ErrKeyCorrupt = errors.New("主密钥文件已损坏")
	ErrNoKey      = errors.New("主密钥不可用")
)

// MasterKey manages the data-dir master key.
type MasterKey struct {
	Path       string
	BackupPath string
	mu         sync.Mutex
	// RecoveredFromBackup is set when the main key was corrupt and the
	// backup was used instead. Callers surface this as a warning.
	RecoveredFromBackup bool
	// Rotated is set when the main key was corrupt, no valid backup
	// existed, and a fresh key was generated so the panel can start.
	// Previously encrypted secrets are then undecryptable.
	Rotated bool
	// statusDetail holds the detail text for Status() when the key was
	// restored from backup (corrupt vs missing differ, like Python).
	statusDetail string
}

// NewMasterKey creates the manager for the given key path.
func NewMasterKey(path string) *MasterKey {
	return &MasterKey{Path: path, BackupPath: path + ".bak"}
}

// writeFileAtomic0600 mirrors Python _write_file_atomic_0600: a
// pid-unique temp file in the same directory, write + fsync, forced
// chmod 0600, os.replace, and a directory fsync so the rename is
// durable. The pid suffix also keeps cleanup (which deletes *.tmp)
// from ever touching an in-flight temp file.
func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.tmp-%d", filepath.Base(path), os.Getpid()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// backup writes an atomic 0600 copy of key, unless the backup already
// holds the same key (Python ensure_master_key_backup). Failures only
// warn, like Python.
func (m *MasterKey) backup(key []byte) {
	if old, ok := readValid(m.BackupPath); ok && string(old) == string(key) {
		return
	}
	if err := writeFileAtomic0600(m.BackupPath, key); err != nil {
		log.Printf("security: 备份主密钥失败: %v", err)
	}
}

// readValid returns the key bytes if the file holds >=32 bytes.
func readValid(path string) ([]byte, bool) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) < 32 {
		return nil, false
	}
	return raw[:32], true
}

// Get returns the master key, applying the H3-both policy:
//  1. main key valid -> use it, refresh the backup.
//  2. main corrupt, backup valid -> restore from backup (and repair main).
//  3. both bad -> archive the corrupt file, generate a fresh key and
//     start anyway (Rotated=true); callers must flag accounts for AK re-entry.
//
// H-B8: like Python get_master_key, the key is read from disk on every
// call — there is no in-process cache, so a rotated key file is
// visible immediately.
func (m *MasterKey) Get() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key, ok := readValid(m.Path); ok {
		m.backup(key)
		return key, nil
	}
	// Main key missing or corrupt.
	existed := false
	if _, err := os.Stat(m.Path); err == nil {
		existed = true
		// Archive the corrupt file for forensics, never silently delete it.
		// Nanosecond suffix: two corruptions in the same second must
		// not overwrite each other (M-B7).
		arch := fmt.Sprintf("%s.corrupt-%d", m.Path, time.Now().UnixNano())
		_ = os.Rename(m.Path, arch)
		log.Printf("security: 主密钥文件已损坏，已留档为 %s", arch)
	}
	if key, ok := readValid(m.BackupPath); ok {
		m.RecoveredFromBackup = true
		if existed {
			m.statusDetail = "主密钥文件已损坏，已用备份 master.key.bak 恢复；请检查磁盘，并重新备份。"
		} else {
			m.statusDetail = "主密钥文件缺失，已用备份 master.key.bak 恢复；请检查数据目录。"
		}
		log.Printf("security: 主密钥已损坏，已用备份自动恢复")
		// Repair the main file from the backup, atomically (H-B9).
		if err := writeFileAtomic0600(m.Path, key); err != nil {
			log.Printf("security: 修复主密钥文件失败: %v", err)
		}
		return key, nil
	}
	// No valid backup: generate a fresh key so the panel can start.
	// Only call it "corrupt" when a file actually existed; a first
	// run simply has no key yet.
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(m.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		// Lost a race with another process; re-read.
		if k, ok := readValid(m.Path); ok {
			return k, nil
		}
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, err
	}
	f.Close()
	m.Rotated = existed
	m.backup(key)
	if existed {
		log.Printf("security: 主密钥已损坏且无有效备份，已生成新密钥启动，旧加密 AK 需重新录入")
	}
	return key, nil
}

// Status mirrors Python get_master_key_status(): the process-lifetime
// master-key state {status, detail} with no key material. Status is
// "ok", "restored_from_backup" or "regenerated".
func (m *MasterKey) Status() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.Rotated:
		return map[string]string{
			"status": "regenerated",
			"detail": "主密钥文件已损坏且无有效备份，已生成新密钥继续启动；旧的加密 AK 无法解密，请重新录入 AccessKey Secret。",
		}
	case m.RecoveredFromBackup:
		return map[string]string{"status": "restored_from_backup", "detail": m.statusDetail}
	default:
		return map[string]string{"status": "ok", "detail": ""}
	}
}

// ResetStatus clears the process-lifetime status (tests only, mirrors
// Python reset_master_key_status).
func (m *MasterKey) ResetStatus() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.RecoveredFromBackup = false
	m.Rotated = false
	m.statusDetail = ""
}

// WriteAtomic replaces the master key atomically (backup restore path).
// The old key is kept in memory by the caller for rollback.
// H-B9: pid-unique temp + fsync + chmod 0600 + rename, like Python.
func (m *MasterKey) WriteAtomic(key []byte) error {
	if len(key) < 32 {
		return ErrKeyCorrupt
	}
	key = key[:32]
	if err := writeFileAtomic0600(m.Path, key); err != nil {
		return err
	}
	m.backup(key)
	return nil
}

// EncryptSecret encrypts plaintext as "aesgcm$"+base64(nonce+ciphertext).
// H-B7: an empty plaintext returns "" without touching the key file
// (Python encrypt_secret: `if not plain: return ""`).
func (m *MasterKey) EncryptSecret(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	key, err := m.Get()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, []byte(plain), nil)
	out := append(append([]byte{}, nonce...), ct...)
	return "aesgcm$" + base64.StdEncoding.EncodeToString(out), nil
}

// DecryptSecret mirrors Python: "" stays "", a non-aesgcm$ value is
// returned as-is (legacy plaintext), any failure returns "".
func (m *MasterKey) DecryptSecret(enc string) string {
	if enc == "" {
		return ""
	}
	if !strings.HasPrefix(enc, "aesgcm$") {
		return enc
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, "aesgcm$"))
	if err != nil || len(raw) <= 12 {
		return ""
	}
	key, err := m.Get()
	if err != nil {
		return ""
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return ""
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return ""
	}
	pt, err := gcm.Open(nil, raw[:12], raw[12:], nil)
	if err != nil {
		return ""
	}
	return string(pt)
}

// SecretDecryptable reports whether an encrypted secret can be decrypted
// with the current key. Used to flag accounts needing AK re-entry after
// a key rotation.
func (m *MasterKey) SecretDecryptable(enc string) bool {
	if enc == "" {
		return true
	}
	if !strings.HasPrefix(enc, "aesgcm$") {
		return true // legacy plaintext
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, "aesgcm$"))
	if err != nil || len(raw) <= 12 {
		return false
	}
	key, err := m.Get()
	if err != nil {
		return false
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return false
	}
	_, err = gcm.Open(nil, raw[:12], raw[12:], nil)
	return err == nil
}

// HashPassword hashes with PBKDF2-HMAC-SHA256, 260k rounds.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2.Key([]byte(pw), salt, PBKDF2Rounds, 32, sha256.New)
	return fmt.Sprintf("pbkdf2_sha256$%d$%s$%s", PBKDF2Rounds,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(dk)), nil
}

// VerifyPassword checks a stored hash. Any parse error returns false.
func VerifyPassword(pw, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" {
		return false
	}
	rounds, err := strconv.Atoi(parts[1])
	if err != nil || rounds < 1 || rounds > 1000000 {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	dk := pbkdf2.Key([]byte(pw), salt, rounds, len(want), sha256.New)
	return hmac.Equal(dk, want)
}

// ---- sessions (in-memory, 14d TTL, like Python) ----

type sessionStore struct {
	mu sync.Mutex
	m  map[string]time.Time
}

var sessions = &sessionStore{m: map[string]time.Time{}}

// NewSession creates a token valid for 14 days.
func NewSession() string {
	b := make([]byte, 32)
	rand.Read(b)
	tok := base64.RawURLEncoding.EncodeToString(b)
	sessions.mu.Lock()
	sessions.m[tok] = time.Now().Add(SessionTTL)
	sessions.mu.Unlock()
	return tok
}

// CheckSession validates a token.
func CheckSession(tok string) bool {
	if tok == "" {
		return false
	}
	sessions.mu.Lock()
	defer sessions.mu.Unlock()
	exp, ok := sessions.m[tok]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(sessions.m, tok)
		return false
	}
	return true
}

// RevokeSession removes a token.
func RevokeSession(tok string) {
	sessions.mu.Lock()
	delete(sessions.m, tok)
	sessions.mu.Unlock()
}

// ---- login rate limiting (in-memory) ----

type failStore struct {
	mu sync.Mutex
	m  map[string][]time.Time
}

var fails = &failStore{m: map[string][]time.Time{}}

// RecordLoginFail records a failure; returns true if the key is now locked.
func RecordLoginFail(key string) bool {
	fails.mu.Lock()
	defer fails.mu.Unlock()
	now := time.Now()
	list := fails.m[key]
	kept := list[:0]
	for _, t := range list {
		if now.Sub(t) < LockSeconds*time.Second {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	fails.m[key] = kept
	return len(kept) >= MaxFails
}

// LoginLocked reports whether the key is currently locked.
func LoginLocked(key string) bool {
	fails.mu.Lock()
	defer fails.mu.Unlock()
	now := time.Now()
	n := 0
	for _, t := range fails.m[key] {
		if now.Sub(t) < LockSeconds*time.Second {
			n++
		}
	}
	return n >= MaxFails
}

// ClearLoginFails clears failures after a successful login.
func ClearLoginFails(key string) {
	fails.mu.Lock()
	delete(fails.m, key)
	fails.mu.Unlock()
}

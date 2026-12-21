// Package secrets mirrors Electron safeStorage secret storage for Dox.
// Windows: Chromium OSCrypt v10 (AES-256-GCM key protected by DPAPI, stored in Local State).
// Stored Dox format: "enc:<base64(v10...)>" and the legacy fallback "plain:<base64>".
package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// AuthDecryptFailed mirrors AUTH_DECRYPT_FAILED; the renderer keys off this marker.
const AuthDecryptFailed = "[AUTH_DECRYPT_FAILED]"

var errDecrypt = errors.New(AuthDecryptFailed + " 保存的密码无法解密（系统钥匙串或应用身份已变更），请重新输入一次密码")

// Store reads/writes encrypted secrets using the userData Local State key.
type Store struct {
	dir string

	mu  sync.Mutex
	key []byte
}

func New(userDataDir string) *Store { return &Store{dir: userDataDir} }

func (s *Store) localStatePath() string { return filepath.Join(s.dir, "Local State") }

// loadKey returns the 32-byte OSCrypt key, creating Local State on first use (Windows only).
func (s *Store) loadKey() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.key) == 32 {
		return s.key, nil
	}
	key, err := s.loadKeyLocked()
	if err != nil {
		return nil, err
	}
	s.key = key
	return key, nil
}

// Encrypt encrypts plain and returns "enc:<base64>".
func (s *Store) Encrypt(plain string) (string, error) {
	key, err := s.loadKey()
	if err != nil {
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
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, nonce, []byte(plain), nil)
	out := make([]byte, 0, 3+len(nonce)+len(sealed))
	out = append(out, 'v', '1', '0')
	out = append(out, nonce...)
	out = append(out, sealed...)
	return "enc:" + base64.StdEncoding.EncodeToString(out), nil
}

// Decrypt decodes a stored secret (enc: OSCrypt v10/DPAPI, or legacy plain base64).
func (s *Store) Decrypt(stored string) (string, error) {
	scheme, payload, ok := strings.Cut(stored, ":")
	if !ok {
		scheme, payload = "", stored
	}
	buf, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		// tolerate unpadded base64
		buf, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(payload, "="))
		if err != nil {
			if scheme == "enc" {
				return "", errDecrypt
			}
			return "", fmt.Errorf("凭据格式无效: %w", err)
		}
	}
	if scheme != "enc" {
		// Matches Electron: non-enc schemes fall through to plain base64 utf8.
		return string(buf), nil
	}
	if len(buf) >= 3 && (bytes.Equal(buf[:3], []byte("v10")) || bytes.Equal(buf[:3], []byte("v11"))) {
		key, err := s.loadKey()
		if err != nil {
			return "", errDecrypt
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return "", errDecrypt
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return "", errDecrypt
		}
		ns := gcm.NonceSize()
		if len(buf) < 3+ns+gcm.Overhead() {
			return "", errDecrypt
		}
		nonce := buf[3 : 3+ns]
		ct := buf[3+ns:]
		plain, err := gcm.Open(nil, nonce, ct, nil)
		if err != nil {
			return "", errDecrypt
		}
		return string(plain), nil
	}
	// Legacy Chromium DPAPI-only payload.
	plain, err := dpapiUnprotect(buf)
	if err != nil {
		return "", errDecrypt
	}
	return string(plain), nil
}

// loadKeyLocked parses Local State os_crypt.encrypted_key, generating one if absent.
func (s *Store) loadKeyLocked() ([]byte, error) {
	raw, err := os.ReadFile(s.localStatePath())
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if key, err := keyFromLocalState(raw); err == nil && len(key) == 32 {
			return key, nil
		}
	}
	// Generate a fresh key and persist it in Chromium's Local State format.
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	blob, err := dpapiProtect(key)
	if err != nil {
		return nil, fmt.Errorf("系统凭据加密不可用: %w", err)
	}
	encKey := encodeBase64(append([]byte("DPAPI"), blob...))

	doc := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &doc)
	}
	oc, _ := doc["os_crypt"].(map[string]any)
	if oc == nil {
		oc = map[string]any{}
	}
	oc["encrypted_key"] = encKey
	if _, exists := oc["audit_enabled"]; !exists {
		oc["audit_enabled"] = false
	}
	doc["os_crypt"] = oc

	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	out = append(out, '\n')
	tmp, err := os.CreateTemp(s.dir, ".Local State.tmp-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	_ = os.Rename(tmpName, s.localStatePath())
	return key, nil
}

func keyFromLocalState(raw []byte) ([]byte, error) {
	var doc struct {
		OSCrypt struct {
			EncryptedKey string `json:"encrypted_key"`
		} `json:"os_crypt"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.OSCrypt.EncryptedKey == "" {
		return nil, errors.New("Local State 中没有 os_crypt.encrypted_key")
	}
	blob, err := base64.StdEncoding.DecodeString(doc.OSCrypt.EncryptedKey)
	if err != nil {
		return nil, err
	}
	if len(blob) < 5 || string(blob[:5]) != "DPAPI" {
		return nil, errors.New("不支持的 encrypted_key 前缀")
	}
	return dpapiUnprotect(blob[5:])
}

func encodeBase64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

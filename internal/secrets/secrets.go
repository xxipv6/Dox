// Package secrets mirrors Electron safeStorage secret storage for Dox.
// Windows: Chromium OSCrypt v10 (AES-256-GCM key protected by DPAPI, stored in Local State).
// macOS: AES-256-GCM key stored in the system Keychain (generic password item).
// Stored Dox format: "enc:<base64(v10...)>" and the legacy fallback "plain:<base64>".
package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// AuthDecryptFailed mirrors AUTH_DECRYPT_FAILED; the renderer keys off this marker.
const AuthDecryptFailed = "[AUTH_DECRYPT_FAILED]"

var errDecrypt = errors.New(AuthDecryptFailed + " 保存的密码无法解密（系统钥匙串或应用身份已变更），请重新输入一次密码")

// Store reads/writes encrypted secrets using the platform-protected master key.
type Store struct {
	dir     string
	service string

	mu  sync.Mutex
	key []byte
}

func New(userDataDir string) *Store {
	return &Store{dir: userDataDir, service: platformKeyService()}
}

// loadKey returns the 32-byte OSCrypt key, creating the platform key entry on first use.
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
	// Legacy Chromium DPAPI-only payload (Windows).
	plain, err := legacyUnprotect(buf)
	if err != nil {
		return "", errDecrypt
	}
	return string(plain), nil
}

// loadKeyLocked loads the platform key or generates and persists a new one.
func (s *Store) loadKeyLocked() ([]byte, error) {
	key, found, err := s.loadPlatformKey()
	if err != nil {
		return nil, fmt.Errorf("系统凭据加密不可用: %w", err)
	}
	if found {
		if len(key) != 32 {
			return nil, errors.New("系统凭据密钥长度无效")
		}
		return key, nil
	}
	key = make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := s.savePlatformKey(key); err != nil {
		return nil, fmt.Errorf("系统凭据加密不可用: %w", err)
	}
	return key, nil
}

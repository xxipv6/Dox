//go:build darwin

package secrets

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const (
	defaultKeychainService = "com.dox.terminal"
	keychainAccount        = "os-crypt-key"
)

var errKeychainNotFound = errors.New("keychain item not found")

func platformKeyService() string {
	// Test isolation hook: production uses the fixed application service.
	if v := strings.TrimSpace(os.Getenv("DOX_KEYCHAIN_SERVICE")); v != "" {
		return v
	}
	return defaultKeychainService
}

// loadPlatformKey reads the master key from the macOS login Keychain.
func (s *Store) loadPlatformKey() ([]byte, bool, error) {
	value, err := keychainRead(s.service, keychainAccount)
	if errors.Is(err, errKeychainNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return nil, false, fmt.Errorf("macOS 钥匙串中的密钥格式无效: %w", err)
	}
	if len(key) != 32 {
		return nil, false, errors.New("macOS 钥匙串中的密钥长度无效")
	}
	return key, true, nil
}

// savePlatformKey writes the master key to the macOS login Keychain.
func (s *Store) savePlatformKey(key []byte) error {
	return keychainWrite(s.service, keychainAccount, base64.StdEncoding.EncodeToString(key))
}

func legacyUnprotect(data []byte) ([]byte, error) {
	return nil, errors.New("macOS 不支持解密旧版 Windows DPAPI 凭据")
}

func keychainRead(service, account string) (string, error) {
	cmd := exec.Command("/usr/bin/security", "find-generic-password", "-s", service, "-a", account, "-w")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
			return "", errKeychainNotFound
		}
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "could not be found in keychain") {
			return "", errKeychainNotFound
		}
		if msg != "" {
			return "", fmt.Errorf("读取 macOS 钥匙串失败: %v: %s", err, msg)
		}
		return "", fmt.Errorf("读取 macOS 钥匙串失败: %w", err)
	}
	value := strings.TrimSpace(string(out))
	if value == "" {
		return "", errors.New("macOS 钥匙串返回了空密钥")
	}
	return value, nil
}

func keychainWrite(service, account, value string) error {
	cmd := exec.Command("/usr/bin/security", "add-generic-password", "-U", "-s", service, "-a", account, "-w", value, "-l", "Dox encryption key")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("写入 macOS 钥匙串失败: %v: %s", err, msg)
		}
		return fmt.Errorf("写入 macOS 钥匙串失败: %w", err)
	}
	return nil
}

func keychainDelete(service, account string) error {
	cmd := exec.Command("/usr/bin/security", "delete-generic-password", "-s", service, "-a", account)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "could not be found") {
			return errKeychainNotFound
		}
		if msg != "" {
			return fmt.Errorf("删除 macOS 钥匙串项失败: %v: %s", err, msg)
		}
		return fmt.Errorf("删除 macOS 钥匙串项失败: %w", err)
	}
	return nil
}

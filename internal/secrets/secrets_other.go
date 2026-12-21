//go:build !windows && !darwin

package secrets

import "errors"

func platformKeyService() string { return "" }

// Platform credential encryption is implemented on Windows (DPAPI/OSCrypt) and macOS (Keychain).
func (s *Store) loadPlatformKey() ([]byte, bool, error) {
	return nil, false, errors.New("当前平台凭据加密尚未实现（Windows DPAPI 与 macOS 钥匙串已实现）")
}

func (s *Store) savePlatformKey(key []byte) error {
	return errors.New("当前平台凭据加密尚未实现（Windows DPAPI 与 macOS 钥匙串已实现）")
}

func legacyUnprotect(data []byte) ([]byte, error) {
	return nil, errors.New("当前平台凭据解密尚未实现（Windows DPAPI 与 macOS 钥匙串已实现）")
}

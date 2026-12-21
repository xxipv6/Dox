//go:build !windows

package secrets

import "errors"

// dpapiProtect/Unprotect are unavailable outside Windows in this increment.
func dpapiProtect(data []byte) ([]byte, error) {
	return nil, errors.New("当前平台凭据加密尚未实现（Windows DPAPI/OSCrypt 已实现）")
}

func dpapiUnprotect(data []byte) ([]byte, error) {
	return nil, errors.New("当前平台凭据解密尚未实现（Windows DPAPI/OSCrypt 已实现）")
}

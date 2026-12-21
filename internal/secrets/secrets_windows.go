//go:build windows

package secrets

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	crypt32                = windows.NewLazySystemDLL("crypt32.dll")
	kernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procCryptProtectData   = crypt32.NewProc("CryptProtectData")
	procCryptUnprotectData = crypt32.NewProc("CryptUnprotectData")
	procLocalFree          = kernel32.NewProc("LocalFree")
)

const cryptProtectUIForbidden = 0x1

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func platformKeyService() string { return "" }

func (s *Store) localStatePath() string { return filepath.Join(s.dir, "Local State") }

// loadPlatformKey parses Local State os_crypt.encrypted_key. Missing or invalid entries are
// reported as not found so a fresh key is generated (preserving unrelated Local State keys).
func (s *Store) loadPlatformKey() ([]byte, bool, error) {
	raw, err := os.ReadFile(s.localStatePath())
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil, false, nil
	}
	key, err := keyFromLocalState(raw)
	if err != nil || len(key) != 32 {
		return nil, false, nil
	}
	return key, true, nil
}

// savePlatformKey persists the 32-byte key in Chromium's Local State format (DPAPI-protected).
func (s *Store) savePlatformKey(key []byte) error {
	raw, _ := os.ReadFile(s.localStatePath())
	blob, err := dpapiProtect(key)
	if err != nil {
		return err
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
		return err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	tmp, err := os.CreateTemp(s.dir, ".Local State.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.localStatePath())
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

func legacyUnprotect(data []byte) ([]byte, error) { return dpapiUnprotect(data) }

func encodeBase64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func dpapiProtect(data []byte) ([]byte, error) {
	return dpapiCall(procCryptProtectData, data)
}

func dpapiUnprotect(data []byte) ([]byte, error) {
	return dpapiCall(procCryptUnprotectData, data)
}

func dpapiCall(proc *windows.LazyProc, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, syscall.EINVAL
	}
	in := dataBlob{cbData: uint32(len(data)), pbData: &data[0]}
	var out dataBlob
	r1, _, err := proc.Call(
		uintptr(unsafe.Pointer(&in)),
		0, // description / description out (not needed)
		0, // optional entropy
		0, // reserved
		0, // prompt struct
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(data)
	runtime.KeepAlive(&in)
	if r1 == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	result := make([]byte, int(out.cbData))
	copy(result, unsafe.Slice(out.pbData, int(out.cbData)))
	return result, nil
}

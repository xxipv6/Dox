package secrets

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPlainLegacyDecrypt(t *testing.T) {
	s := New(t.TempDir())
	got, err := s.Decrypt("plain:" + base64.StdEncoding.EncodeToString([]byte("hello")))
	if err != nil || got != "hello" {
		t.Fatalf("plain = %q err=%v", got, err)
	}
	// non-enc scheme falls through to base64 utf8 just like Electron
	got, err = s.Decrypt("other:" + base64.StdEncoding.EncodeToString([]byte("world")))
	if err != nil || got != "world" {
		t.Fatalf("other = %q err=%v", got, err)
	}
	if _, err := s.Decrypt("enc:notbase64!!!"); err == nil || !strings.Contains(err.Error(), AuthDecryptFailed) {
		t.Fatalf("bad ciphertext err = %v", err)
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	isolateTestStore(t, s)
	ct, err := s.Encrypt("s3cr3t-密码")
	if err != nil {
		t.Skipf("platform encryption unavailable: %v", err)
	}
	if !strings.HasPrefix(ct, "enc:") {
		t.Fatalf("ciphertext prefix: %q", ct[:min(len(ct), 10)])
	}
	// stored blob must be OSCrypt v10 + random nonce
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(ct, "enc:"))
	if len(raw) < 3 || string(raw[:3]) != "v10" {
		t.Fatalf("ciphertext does not start with v10: %q", raw[:min(len(raw), 4)])
	}
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(filepath.Join(dir, "Local State")); err != nil {
			t.Fatalf("Local State not created: %v", err)
		}
	}
	got, err := s.Decrypt(ct)
	if err != nil || got != "s3cr3t-密码" {
		t.Fatalf("decrypt = %q err=%v", got, err)
	}
	// a fresh Store instance re-loads the same platform key
	s2 := New(dir)
	s2.service = s.service
	got, err = s2.Decrypt(ct)
	if err != nil || got != "s3cr3t-密码" {
		t.Fatalf("fresh store decrypt = %q err=%v", got, err)
	}
	// second ciphertext uses a different nonce
	ct2, err := s.Encrypt("s3cr3t-密码")
	if err != nil || ct2 == ct {
		t.Fatalf("nonce not randomized")
	}
	// tampered ciphertext must fail with auth marker
	bad := []byte(ct)
	bad[len(bad)-1] ^= 1
	if _, err := s.Decrypt(string(bad)); err == nil || !errors.Is(err, errDecrypt) {
		t.Fatalf("tampered err = %v", err)
	}
}

func TestLocalStatePreservesOtherKeys(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Local State key storage is Windows-only")
	}
	dir := t.TempDir()
	seed := `{"os_crypt":{"audit_enabled":true},"uninstall_metrics":{"a":1}}`
	if err := os.WriteFile(filepath.Join(dir, "Local State"), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(dir)
	if _, err := s.Encrypt("x"); err != nil {
		t.Skipf("platform encryption unavailable: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "Local State"))
	if !strings.Contains(string(b), `"uninstall_metrics"`) || !strings.Contains(string(b), `"audit_enabled": true`) {
		t.Fatalf("Local State lost keys: %s", b)
	}
}

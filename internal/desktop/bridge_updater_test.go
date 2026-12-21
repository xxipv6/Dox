package desktop

import (
	"strings"
	"testing"
)

func TestParseUpdaterManifest(t *testing.T) {
	data := "version: 0.2.8\npath: Dox-0.2.8-windows-amd64.exe\nsha512: abc+/==\nsize: 23557632\n"
	m, err := parseUpdaterManifest([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "0.2.8" || m.Path != "Dox-0.2.8-windows-amd64.exe" || m.SHA512 != "abc+/==" || m.Size != 23557632 {
		t.Fatalf("manifest = %+v", m)
	}
	if _, err := parseUpdaterManifest([]byte("version: 0.2.8\n")); err == nil || !strings.Contains(err.Error(), "sha512") {
		t.Fatalf("missing sha512 should error, got %v", err)
	}
	if _, err := parseUpdaterManifest([]byte("version: 0.2.8\npath: ../evil.exe\nsha512: x\n")); err == nil {
		t.Fatal("path traversal should be rejected")
	}
	if !versionOlder("0.2.7", "0.2.8") || versionOlder("0.2.8", "0.2.8") || versionOlder("0.3.0", "0.2.9") {
		t.Fatal("versionOlder mismatch")
	}
}

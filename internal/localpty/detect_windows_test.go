//go:build windows

package localpty

import (
	"strings"
	"testing"
	"unicode/utf16"
)

func utf16le(s string) []byte {
	u := utf16.Encode([]rune(s))
	out := make([]byte, 0, len(u)*2)
	for _, r := range u {
		out = append(out, byte(r), byte(r>>8))
	}
	return out
}

func TestParseWslVerboseUTF16(t *testing.T) {
	sample := "  NAME            STATE           VERSION\r\n* Ubuntu-24.04    Running         2\r\n  docker-desktop  Stopped         2\r\n"
	got, err := parseWslVerbose(utf16le(sample))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Distro != "Ubuntu-24.04" || !got[0].IsDefault || got[0].State != "running" {
		t.Fatalf("row0 = %+v", got[0])
	}
	if got[1].Distro != "docker-desktop" || got[1].IsDefault || got[1].State != "stopped" {
		t.Fatalf("row1 = %+v", got[1])
	}
}

func TestParseWslVerboseLocalizedHeaderIgnored(t *testing.T) {
	// Only column structure is trusted: name, state, numeric version.
	sample := "名称  状态  版本\n* Debian   Running   2\n"
	got, err := parseWslVerbose([]byte(sample))
	if err != nil || len(got) != 1 || got[0].Distro != "Debian" || got[0].State != "running" {
		t.Fatalf("got %+v err=%v", got, err)
	}
}

func TestParseWslVerboseBadRowFailsForQuietFallback(t *testing.T) {
	sample := "NAME STATE VERSION\nbroken line\n"
	if _, err := parseWslVerbose([]byte(sample)); err == nil {
		t.Fatal("expected error on malformed row")
	}
}

func TestParseWslQuiet(t *testing.T) {
	got, err := parseWslQuiet(utf16le("Ubuntu-24.04\r\nDebian\r\n"))
	if err != nil || len(got) != 2 || got[0] != "Ubuntu-24.04" || got[1] != "Debian" {
		t.Fatalf("got %v err=%v", got, err)
	}
}

func TestProbeWslEntriesAndFallback(t *testing.T) {
	orig := runWsl
	defer func() { runWsl = orig }()
	runWsl = func(args ...string) ([]byte, error) {
		if args[0] == "-l" && len(args) > 1 && args[1] == "-v" {
			return []byte("NAME STATE VERSION\ngarbage row\n"), nil
		}
		return utf16le("Ubuntu-24.04\r\n"), nil
	}
	entries := probeWSL()
	if len(entries) != 1 || entries[0].ID != "wsl:Ubuntu-24.04" || entries[0].Name != "WSL · Ubuntu-24.04" {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].WSL == nil || entries[0].WSL.State != "unknown" {
		t.Fatalf("wsl info = %+v", entries[0].WSL)
	}
	if !strings.Contains(entries[0].ID, "Ubuntu") {
		t.Fatal("unreachable")
	}
}

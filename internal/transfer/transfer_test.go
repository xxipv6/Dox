package transfer

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSanitizeWinNamePlatformAware(t *testing.T) {
	if runtime.GOOS != "windows" {
		if got := sanitizeWinName("backup:2026?.tar"); got != "backup:2026?.tar" {
			t.Fatalf("non-windows should preserve name, got %q", got)
		}
		return
	}
	samples := map[string]string{
		"backup:2026?.tar": "backup_2026_.tar",
		"CON.txt":          "_CON.txt",
		"a\x01b":           "a_b",
		"trail. ":          "trail",
	}
	for in, want := range samples {
		if got := sanitizeWinName(in); got != want {
			t.Errorf("sanitizeWinName(%q)=%q want %q", in, got, want)
		}
	}
}

func TestSafeLocalJoinBackslashSemantics(t *testing.T) {
	root := t.TempDir()
	dest, ok := safeLocalJoin(root, "dir/a\\b.txt")
	if !ok {
		t.Fatal("join rejected")
	}
	if runtime.GOOS == "windows" {
		if strings.Contains(filepath.Base(dest), "\\") {
			t.Fatalf("windows must sanitize backslash: %q", dest)
		}
	} else if filepath.Base(dest) != "a\\b.txt" {
		t.Fatalf("posix preserved filename expected, got %q", dest)
	}
	if _, ok := safeLocalJoin(root, "../evil"); ok {
		t.Fatal("traversal accepted")
	}
}

func TestSafeMkdirAllRejectsSymlinkParents(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := safeMkdirAll(root, filepath.Join(blocker, "child"), 0o755); err == nil {
		t.Fatal("expected non-directory parent to be rejected")
	}
	outside := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err == nil {
		if err := safeMkdirAll(root, filepath.Join(link, "child"), 0o755); err == nil {
			t.Fatal("expected symlink parent to be rejected")
		}
	}
	if err := safeMkdirAll(root, filepath.Join(root, "ok", "nested"), 0o755); err != nil {
		t.Fatalf("normal nested mkdir: %v", err)
	}
}

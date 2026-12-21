package desktop

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func buildTestTarBytes(t *testing.T, entries []archiveLocalEntry) ([]byte, int64) {
	t.Helper()
	var out bytes.Buffer
	var total int64
	for _, en := range entries {
		for _, blk := range archiveHeaderBlocks(en) {
			out.Write(blk)
			total += int64(len(blk))
		}
		if en.IsDir {
			continue
		}
		data, err := os.ReadFile(en.AbsPath)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(data)
		total += int64(len(data))
		if pad := archivePadSize(int64(len(data))); pad > 0 {
			out.Write(make([]byte, pad))
			total += int64(pad)
		}
	}
	out.Write(make([]byte, archiveTarTrailerSize))
	total += archiveTarTrailerSize
	return out.Bytes(), total
}

func TestArchiveWriterRoundTripWithPAXAndEmptyDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "项目目录")
	if err := os.MkdirAll(filepath.Join(root, "empty", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	longName := strings.Repeat("长文件名", 20) + ".txt"
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello archive"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "empty", "nested", longName), []byte("long path content"), 0o644); err != nil {
		t.Fatal(err)
	}
	var entries []archiveLocalEntry
	var files int
	var total int64
	if err := collectArchiveEntries(root, "项目目录", nil, &entries, &files, &total); err != nil {
		t.Fatal(err)
	}
	if files != 2 || total <= 0 {
		t.Fatalf("files=%d total=%d", files, total)
	}
	data, built := buildTestTarBytes(t, entries)
	if built != total || int64(len(data)) != total {
		t.Fatalf("total mismatch declared=%d built=%d actual=%d", total, built, len(data))
	}
	// Verify Go's archive/tar reader (what dox-agent uses) parses it.
	tr := tar.NewReader(bytes.NewReader(data))
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar parse: %v", err)
		}
		seen[hdr.Name] = true
		if hdr.Typeflag == tar.TypeReg {
			if _, err := io.ReadAll(tr); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, want := range []string{"项目目录/", "项目目录/a.txt", "项目目录/empty/", "项目目录/empty/nested/", "项目目录/empty/nested/" + longName} {
		if !seen[want] {
			t.Fatalf("missing tar entry %q in %v", want, seen)
		}
	}
	// Extract locally and verify contents + empty dirs survive.
	outDir := t.TempDir()
	var progressed int64
	if err := extractAgentArchive(bytes.NewReader(data), outDir, func(n int64) { progressed = n }); err != nil {
		t.Fatalf("extract: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "项目目录", "a.txt"))
	if err != nil || string(got) != "hello archive" {
		t.Fatalf("a.txt=%q err=%v", got, err)
	}
	gotLong, err := os.ReadFile(filepath.Join(outDir, "项目目录", "empty", "nested", longName))
	if err != nil || string(gotLong) != "long path content" {
		t.Fatalf("long=%q err=%v", gotLong, err)
	}
	if st, err := os.Stat(filepath.Join(outDir, "项目目录", "empty", "nested")); err != nil || !st.IsDir() {
		t.Fatalf("empty dir missing: %v", err)
	}
	if progressed == 0 {
		t.Fatal("progress not reported")
	}
}

func TestArchiveSplitAndSafeJoin(t *testing.T) {
	if _, _, ok := archiveSplitUstarName("short.txt"); !ok {
		t.Fatal("short name should fit ustar")
	}
	pre, base, ok := archiveSplitUstarName("mydir/sub/" + strings.Repeat("a", 90) + ".txt")
	if !ok || len(pre) > 155 || len(base) > 100 {
		t.Fatalf("split pre=%q baseLen=%d ok=%v", pre, len(base), ok)
	}
	root := t.TempDir()
	if _, ok := archiveSafeLocalJoin(root, "../evil"); ok {
		t.Fatal("traversal accepted")
	}
	if _, ok := archiveSafeLocalJoin(root, "/abs"); ok {
		t.Fatal("absolute accepted")
	}
	dest, ok := archiveSafeLocalJoin(root, "a/b\\c.txt")
	if !ok {
		t.Fatal("normal join rejected")
	}
	if runtime.GOOS != "windows" && filepath.Base(dest) != "b\\c.txt" {
		t.Fatalf("posix backslash preserved expected, got %q", dest)
	}
}

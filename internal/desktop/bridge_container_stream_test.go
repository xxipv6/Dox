package desktop

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestContainerAgentDownloadResetsStaleLargerPartial(t *testing.T) {
	remote := []byte("0123456789abcdef-new-content")
	state := &fakeArchiveAgent{
		tb: t, remoteDirs: map[string]string{}, readFiles: map[string][]byte{"/data/x.bin": remote},
		extracts: map[string]*fakeExtractStream{}, begunSizes: map[string]int64{},
	}
	b := newFakeArchiveBridge(t, state)
	local := filepath.Join(t.TempDir(), "x.bin")
	stale := bytes.Repeat([]byte("Z"), len(remote)+50)
	if err := os.WriteFile(local+".dox-part", stale, 0o644); err != nil {
		t.Fatal(err)
	}
	var progress int64
	used, err := b.containerAgentDownload("s1", "ctr1", "/data/x.bin", local,
		func(n int64) { progress = n }, func() bool { return false })
	if !used || err != nil {
		t.Fatalf("download used=%v err=%v", used, err)
	}
	got, err := os.ReadFile(local)
	if err != nil || !bytes.Equal(got, remote) {
		t.Fatalf("downloaded stale content: got=%q want=%q err=%v", got, remote, err)
	}
	if progress != int64(len(remote)) {
		t.Fatalf("progress=%d want=%d", progress, len(remote))
	}
	state.mu.Lock()
	offsets := append([]int64(nil), state.readOffsets...)
	state.mu.Unlock()
	if len(offsets) != 1 || offsets[0] != 0 {
		t.Fatalf("expected single offset-0 read after stat preflight, got %v", offsets)
	}
}

func TestContainerAgentDownloadSurfacesMissingFileError(t *testing.T) {
	state := &fakeArchiveAgent{
		tb: t, remoteDirs: map[string]string{}, readFiles: map[string][]byte{},
		extracts: map[string]*fakeExtractStream{}, begunSizes: map[string]int64{},
	}
	b := newFakeArchiveBridge(t, state)
	local := filepath.Join(t.TempDir(), "missing.bin")
	if _, err := b.containerAgentDownload("s1", "ctr1", "/data/missing", local,
		func(int64) {}, func() bool { return false }); err == nil {
		t.Fatal("expected error for missing remote file")
	}
}

func TestArchiveEnsureDirRejectsSymlinkParents(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := archiveEnsureDir(root, filepath.Join(blocker, "child"), 0o755); err == nil {
		t.Fatal("expected regular-file parent to be rejected")
	}
	outside := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err == nil {
		if err := archiveEnsureDir(root, filepath.Join(link, "child"), 0o755); err == nil {
			t.Fatal("expected symlink parent to be rejected")
		}
	}
}

func TestArchiveHubRebindsAfterUninstall(t *testing.T) {
	remoteSource := t.TempDir()
	if err := os.WriteFile(filepath.Join(remoteSource, "file.txt"), []byte("archive-after-uninstall"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := &fakeArchiveAgent{
		tb: t, remoteDirs: map[string]string{"/srv/data": remoteSource},
		readFiles: map[string][]byte{}, extracts: map[string]*fakeExtractStream{}, begunSizes: map[string]int64{},
	}
	b := newFakeArchiveBridge(t, state)
	dl1 := t.TempDir()
	if err := b.containerArchiveDownload("s1", "ctr1", "/srv/data", dl1, func(int64) {}, nil, func() bool { return false }); err != nil {
		t.Fatalf("first download: %v", err)
	}
	// Simulate agent uninstall: manager clears archive handlers.
	if _, err := b.ag.Uninstall("s1", "ctr1"); err == nil {
		t.Fatal("expected uninstall to fail without SSH transport, got nil")
	}
	dl2 := t.TempDir()
	errCh := make(chan error, 1)
	var cancelMu = make(chan struct{}, 1)
	var cancelFn func()
	go func() {
		errCh <- b.containerArchiveDownload("s1", "ctr1", "/srv/data", dl2,
			func(int64) {},
			func(fn func()) {
				cancelMu <- struct{}{}
				cancelFn = fn
			},
			func() bool { return false })
	}()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("second download after uninstall: %v", err)
		}
	case <-time.After(2 * time.Second):
		if cancelFn != nil {
			cancelFn()
		}
		select {
		case err := <-errCh:
			t.Fatalf("second download hung after uninstall (handler not rebound): %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("second download did not unblock on cancel")
		}
	}
	got, err := os.ReadFile(filepath.Join(dl2, "data", "file.txt"))
	if err != nil || string(got) != "archive-after-uninstall" {
		t.Fatalf("second download content=%q err=%v", got, err)
	}
}

func TestContainerAgentDownloadMultiChunkWithPreflight(t *testing.T) {
	remote := make([]byte, 2*1024*1024+123)
	for i := range remote {
		remote[i] = byte((i*13 + 5) % 251)
	}
	state := &fakeArchiveAgent{
		tb: t, remoteDirs: map[string]string{}, readFiles: map[string][]byte{"/data/big.bin": remote},
		extracts: map[string]*fakeExtractStream{}, begunSizes: map[string]int64{},
	}
	b := newFakeArchiveBridge(t, state)
	local := filepath.Join(t.TempDir(), "big.bin")
	var progress int64
	used, err := b.containerAgentDownload("s1", "ctr1", "/data/big.bin", local,
		func(n int64) { progress = n }, func() bool { return false })
	if !used || err != nil {
		t.Fatalf("download used=%v err=%v", used, err)
	}
	got, err := os.ReadFile(local)
	if err != nil || !bytes.Equal(got, remote) {
		t.Fatalf("content mismatch len=%d want=%d err=%v", len(got), len(remote), err)
	}
	if progress != int64(len(remote)) {
		t.Fatalf("progress=%d want=%d", progress, len(remote))
	}
	state.mu.Lock()
	offsets := append([]int64(nil), state.readOffsets...)
	state.mu.Unlock()
	if len(offsets) != 3 {
		t.Fatalf("expected 3 chunk reads, got %v", offsets)
	}
	want := map[int64]bool{0: true, 1024 * 1024: true, 2 * 1024 * 1024: true}
	for _, off := range offsets {
		if !want[off] {
			t.Fatalf("unexpected offset %d in %v", off, offsets)
		}
	}
}

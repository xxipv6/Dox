package desktop

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/xxipv6/Dox/internal/agent"
)

type fakeExtractStream struct {
	dest   string
	size   int64
	chunks map[int64][]byte
}

type fakeArchiveAgent struct {
	tb           *testing.T
	mu           sync.Mutex
	encMu        sync.Mutex
	out          io.Writer
	uploadDest   string
	remoteDirs   map[string]string
	readFiles    map[string][]byte
	readOffsets  []int64
	extracts     map[string]*fakeExtractStream
	begunSizes   map[string]int64
	archiveStart int
	archiveShut  int
}

func (f *fakeArchiveAgent) write(obj any) {
	f.encMu.Lock()
	defer f.encMu.Unlock()
	buf, _ := json.Marshal(obj)
	_, _ = f.out.Write(append(buf, '\n'))
}

func (f *fakeArchiveAgent) serve(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var req struct {
				ID     int             `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &req) == nil {
				f.handle(req.ID, req.Method, req.Params)
			}
		}
		if err != nil {
			return
		}
	}
}

func (f *fakeArchiveAgent) reply(id int, result any, errMsg string) {
	if errMsg != "" {
		f.write(map[string]any{"id": id, "error": errMsg})
		return
	}
	f.write(map[string]any{"id": id, "result": result})
}

func (f *fakeArchiveAgent) handle(id int, method string, raw json.RawMessage) {
	switch method {
	case "hello":
		f.reply(id, map[string]any{"agent": "dox-agent", "version": "0.9.6"}, "")
	case "fs_extract_begin":
		var p struct {
			ID   string `json:"id"`
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		_ = json.Unmarshal(raw, &p)
		f.mu.Lock()
		f.extracts[p.ID] = &fakeExtractStream{dest: f.uploadDest, size: p.Size, chunks: map[int64][]byte{}}
		f.begunSizes[p.ID] = p.Size
		f.mu.Unlock()
		f.reply(id, map[string]any{"ok": true}, "")
	case "fs_extract_chunk":
		var p struct {
			ID     string `json:"id"`
			Offset int64  `json:"offset"`
			Data   string `json:"data"`
		}
		_ = json.Unmarshal(raw, &p)
		data, derr := base64.StdEncoding.DecodeString(p.Data)
		if derr != nil {
			f.reply(id, nil, derr.Error())
			return
		}
		f.mu.Lock()
		st := f.extracts[p.ID]
		if st != nil {
			st.chunks[p.Offset] = data
		}
		f.mu.Unlock()
		if st == nil {
			f.reply(id, nil, "归档上传流不存在")
			return
		}
		f.reply(id, map[string]any{"ok": true}, "")
	case "fs_extract_commit":
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &p)
		f.mu.Lock()
		st := f.extracts[p.ID]
		delete(f.extracts, p.ID)
		f.mu.Unlock()
		if st == nil {
			f.reply(id, nil, "归档上传流不存在")
			return
		}
		var offsets []int64
		for o := range st.chunks {
			offsets = append(offsets, o)
		}
		sort.Slice(offsets, func(i, j int) bool { return offsets[i] < offsets[j] })
		var all []byte
		for _, o := range offsets {
			all = append(all, st.chunks[o]...)
		}
		if int64(len(all)) != st.size {
			f.reply(id, nil, "归档大小不一致")
			return
		}
		if err := extractAgentArchive(bytes.NewReader(all), st.dest, func(int64) {}); err != nil {
			f.reply(id, nil, err.Error())
			return
		}
		f.reply(id, map[string]any{"ok": true}, "")
	case "fs_extract_abort":
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &p)
		f.mu.Lock()
		delete(f.extracts, p.ID)
		f.mu.Unlock()
		f.reply(id, map[string]any{"ok": true}, "")
	case "fs_archive_start":
		var p struct {
			ID     string `json:"id"`
			Path   string `json:"path"`
			Window int    `json:"window"`
		}
		_ = json.Unmarshal(raw, &p)
		f.mu.Lock()
		dir := f.remoteDirs[p.Path]
		f.archiveStart++
		f.mu.Unlock()
		if dir == "" {
			f.reply(id, nil, "归档目录不存在")
			return
		}
		f.reply(id, map[string]any{"ok": true}, "")
		go func() {
			var entries []archiveLocalEntry
			var files int
			var total int64
			if err := collectArchiveEntries(dir, filepath.Base(p.Path), nil, &entries, &files, &total); err != nil {
				f.write(map[string]any{"event": "archive", "data": map[string]any{"id": p.ID, "type": "done", "error": err.Error()}})
				return
			}
			data, _ := buildTestTarBytes(f.tb, entries)
			const chunk = 512
			for off := 0; off < len(data); off += chunk {
				end := off + chunk
				if end > len(data) {
					end = len(data)
				}
				f.write(map[string]any{"event": "archive", "data": map[string]any{
					"id": p.ID, "type": "data", "data": base64.StdEncoding.EncodeToString(data[off:end]),
				}})
			}
			f.write(map[string]any{"event": "archive", "data": map[string]any{"id": p.ID, "type": "done"}})
		}()
	case "fs_stat":
		var p struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(raw, &p)
		f.mu.Lock()
		data, ok := f.readFiles[p.Path]
		f.mu.Unlock()
		if !ok {
			f.reply(id, nil, "文件不存在")
			return
		}
		f.reply(id, map[string]any{"name": filepath.Base(p.Path), "path": p.Path, "is_dir": false, "size": int64(len(data)), "mtime": 0}, "")
	case "fs_read_chunk":
		var p struct {
			Path   string `json:"path"`
			Offset int64  `json:"offset"`
			Length int64  `json:"length"`
		}
		_ = json.Unmarshal(raw, &p)
		f.mu.Lock()
		fileData, exists := f.readFiles[p.Path]
		f.readOffsets = append(f.readOffsets, p.Offset)
		f.mu.Unlock()
		if !exists {
			f.reply(id, nil, "文件不存在")
			return
		}
		size := int64(len(fileData))
		if p.Offset < 0 || p.Offset > size {
			f.reply(id, map[string]any{"data": "", "eof": true, "size": size}, "")
			return
		}
		end := p.Offset + p.Length
		if p.Length <= 0 || end > size {
			end = size
		}
		chunk := fileData[p.Offset:end]
		f.reply(id, map[string]any{
			"data": base64.StdEncoding.EncodeToString(chunk),
			"eof":  end >= size,
			"size": size,
		}, "")
	case "fs_archive_ack":
		f.reply(id, map[string]any{"ok": true}, "")
	case "fs_archive_cancel":
		f.mu.Lock()
		f.archiveShut++
		f.mu.Unlock()
		f.reply(id, map[string]any{"ok": true}, "")
	default:
		f.reply(id, nil, "unknown method: "+method)
	}
}

func newFakeArchiveBridge(t *testing.T, state *fakeArchiveAgent) *DoxBridge {
	t.Helper()
	m := agent.NewManager(agent.Options{
		StartChannel: func(sessionID, container string) (io.WriteCloser, io.Reader, func(), error) {
			reqR, reqW := io.Pipe()
			outR, outW := io.Pipe()
			state.encMu.Lock()
			state.out = outW
			state.encMu.Unlock()
			go state.serve(reqR)
			return reqW, outR, func() { _ = reqW.Close(); _ = outW.Close() }, nil
		},
	})
	b := &DoxBridge{ag: m}
	b.arch = newArchiveHub(b)
	t.Cleanup(func() { m.Close() })
	return b
}

func TestContainerArchiveUploadAndDownloadThroughAgent(t *testing.T) {
	srcRoot := filepath.Join(t.TempDir(), "bundle")
	if err := os.MkdirAll(filepath.Join(srcRoot, "empty", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "one.txt"), []byte("hello agent archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	longName := strings.Repeat("文件", 25) + ".txt"
	if err := os.WriteFile(filepath.Join(srcRoot, "empty", "dir", longName), []byte("long archived"), 0o644); err != nil {
		t.Fatal(err)
	}
	var entries []archiveLocalEntry
	var files int
	var total int64
	if err := collectArchiveEntries(srcRoot, "bundle", nil, &entries, &files, &total); err != nil {
		t.Fatal(err)
	}
	upDest := t.TempDir()
	state := &fakeArchiveAgent{
		tb: t, uploadDest: upDest, remoteDirs: map[string]string{},
		extracts: map[string]*fakeExtractStream{}, begunSizes: map[string]int64{},
	}
	b := newFakeArchiveBridge(t, state)
	var lastProgress int64
	var cancelMu sync.Mutex
	var cancelFn func()
	err := b.containerArchiveUpload("s1", "ctr1", entries, total, "/remote/root",
		func(n int64) { lastProgress = n },
		func(fn func()) { cancelMu.Lock(); cancelFn = fn; cancelMu.Unlock() },
		func() bool { return false })
	if err != nil {
		t.Fatalf("archive upload: %v", err)
	}
	if lastProgress != total {
		t.Fatalf("upload progress=%d want %d", lastProgress, total)
	}
	state.mu.Lock()
	if len(state.begunSizes) != 1 {
		t.Fatalf("extract begin not called: %v", state.begunSizes)
	}
	for _, sz := range state.begunSizes {
		if sz != total {
			t.Fatalf("begin size=%d want %d", sz, total)
		}
	}
	state.mu.Unlock()
	got, err := os.ReadFile(filepath.Join(upDest, "bundle", "one.txt"))
	if err != nil || string(got) != "hello agent archive" {
		t.Fatalf("uploaded file=%q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(upDest, "bundle", "empty", "dir")); err != nil {
		t.Fatalf("empty dir missing: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(upDest, "bundle", "empty", "dir", longName)); err != nil || string(got) != "long archived" {
		t.Fatalf("long file=%q err=%v", got, err)
	}

	// Download the same directory back through fs_archive_start events.
	remoteSource := filepath.Join(t.TempDir(), "remote-dl")
	if err := os.MkdirAll(filepath.Join(remoteSource, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteSource, "data.bin"), bytes.Repeat([]byte("download-"), 300), 0o644); err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	state.remoteDirs["/srv/remote-dl"] = remoteSource
	state.mu.Unlock()
	dlParent := t.TempDir()
	var dlProgress int64
	err = b.containerArchiveDownload("s1", "ctr1", "/srv/remote-dl", dlParent,
		func(n int64) { dlProgress = n },
		func(fn func()) { cancelMu.Lock(); cancelFn = fn; cancelMu.Unlock() },
		func() bool { return false })
	if err != nil {
		t.Fatalf("archive download: %v", err)
	}
	if dlProgress == 0 {
		t.Fatal("download progress not reported")
	}
	if got, err := os.ReadFile(filepath.Join(dlParent, "remote-dl", "data.bin")); err != nil || string(got) != strings.Repeat("download-", 300) {
		t.Fatalf("downloaded content len=%d err=%v", len(got), err)
	}
	if st, err := os.Stat(filepath.Join(dlParent, "remote-dl", "empty")); err != nil || !st.IsDir() {
		t.Fatalf("downloaded empty dir missing: %v", err)
	}
	_ = cancelFn
}

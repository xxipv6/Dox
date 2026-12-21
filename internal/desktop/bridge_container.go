package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xxipv6/Dox/internal/container"
	"github.com/xxipv6/Dox/internal/procutil"
	"github.com/xxipv6/Dox/internal/sshsvc"
	"github.com/xxipv6/Dox/internal/transfer"
)

var agentCallAllow = map[string]bool{
	"ps_list": true, "ps_kill": true, "exec": true, "fs_usage": true, "fs_du": true,
	"net_conns": true, "fs_read_chunk": true, "fs_write_begin": true, "fs_write_chunk": true,
	"fs_write_commit": true, "fs_write_abort": true, "fs_list": true, "fs_stat": true,
	"fs_read": true, "fs_write": true, "fs_mkdir": true, "fs_rename": true,
	"fs_delete": true, "fs_archive": true,
	"fs_archive_start": true, "fs_archive_ack": true, "fs_archive_cancel": true,
	"fs_extract_begin": true, "fs_extract_chunk": true, "fs_extract_commit": true, "fs_extract_abort": true,
}

func (b *DoxBridge) agentContainerCall(method, sessionID, containerName string, params map[string]any, _ bool) (json.RawMessage, error) {
	return b.ag.Call(sessionID, containerName, method, params)
}

func (b *DoxBridge) containerFSCall(method, sessionID, containerName string, params map[string]any) (json.RawMessage, error) {
	return b.ag.Call(sessionID, containerName, method, params)
}

func (b *DoxBridge) containerFS(method, sessionID, containerName string, params map[string]any, finish func(raw json.RawMessage, err error) (string, error)) (string, error) {
	raw, err := b.ag.Call(sessionID, containerName, method, params)
	return finish(raw, err)
}

// ---- container listing / lifecycle ----

func (b *DoxBridge) listContainers(args []json.RawMessage) (string, error) {
	parent, _ := argString(args, 0)
	var chain []string
	if len(args) > 1 && len(args[1]) > 0 && string(args[1]) != "null" {
		_ = json.Unmarshal(args[1], &chain)
	}
	res := b.ct.List(parent, chain)
	return jsonString(res)
}

func (b *DoxBridge) containerRuntimePrefix(sessionID string) (string, error) {
	if container.IsLocal(sessionID) {
		bin := container.LocalRuntime()
		if bin == "" {
			return "", errors.New("本机未找到 docker 或 podman")
		}
		return bin, nil
	}
	bin := b.ct.BinaryFor(sessionID)
	if bin == "" {
		res := b.ct.List(sessionID, nil)
		if !res.OK || res.List == nil {
			if res.Message != "" {
				return "", errors.New(res.Message)
			}
			return "", errors.New("容器运行时未就绪")
		}
		bin = res.List.Binary
	}
	if bin == "" {
		return "", errors.New("未找到 docker 或 podman")
	}
	return bin, nil
}

func (b *DoxBridge) connectContainer(args []json.RawMessage) (string, error) {
	parent, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	name, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	term, err := argTerm(args, 2)
	if err != nil {
		return "", err
	}
	var chain []string
	if len(args) > 3 && len(args[3]) > 0 && string(args[3]) != "null" {
		_ = json.Unmarshal(args[3], &chain)
	}
	shell, err := b.ct.ContainerShell(parent, name, chain)
	if err != nil {
		return "", err
	}
	argv, remote, err := b.ct.InteractiveCommand(parent, name, shell, chain)
	if err != nil {
		return "", err
	}
	if container.IsLocal(parent) {
		id, err := b.local.StartCommand(argv, term.Cols, term.Rows)
		if err != nil {
			return "", err
		}
		return jsonString(id)
	}
	id, err := b.ssh.StartContainerExec(parent, remote, term.Cols, term.Rows)
	if err != nil {
		return "", err
	}
	return jsonString(id)
}

func (b *DoxBridge) connectContainerLogs(args []json.RawMessage) (string, error) {
	parent, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	name, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	term, err := argTerm(args, 2)
	if err != nil {
		return "", err
	}
	var chain []string
	if len(args) > 3 && len(args[3]) > 0 && string(args[3]) != "null" {
		_ = json.Unmarshal(args[3], &chain)
	}
	argv, remote, err := b.ct.LogsCommand(parent, name, chain)
	if err != nil {
		return "", err
	}
	if container.IsLocal(parent) {
		id, err := b.local.StartCommand(argv, term.Cols, term.Rows)
		if err != nil {
			return "", err
		}
		return jsonString(id)
	}
	id, err := b.ssh.StartContainerExec(parent, remote, term.Cols, term.Rows)
	if err != nil {
		return "", err
	}
	return jsonString(id)
}

func (b *DoxBridge) controlContainer(args []json.RawMessage) (string, error) {
	parent, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	name, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	action, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	var chain []string
	if len(args) > 3 && len(args[3]) > 0 && string(args[3]) != "null" {
		_ = json.Unmarshal(args[3], &chain)
	}
	if err := b.ct.Control(parent, name, action, chain); err != nil {
		return "", err
	}
	return "null", nil
}

func (b *DoxBridge) containerIp(args []json.RawMessage) (string, error) {
	parent, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	name, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	ip := b.ct.ContainerIP(parent, name)
	if ip == nil {
		return "null", nil
	}
	return jsonString(*ip)
}

func (b *DoxBridge) containerListeners(args []json.RawMessage) (string, error) {
	parent, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	name, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	return jsonString(b.ct.Listeners(parent, name))
}

func (b *DoxBridge) containerImages(args []json.RawMessage) (string, error) {
	parent, _ := argString(args, 0)
	return jsonString(b.ct.Images(parent))
}

func (b *DoxBridge) containerImageDf(args []json.RawMessage) (string, error) {
	parent, _ := argString(args, 0)
	return jsonString(b.ct.ImageDf(parent))
}

func (b *DoxBridge) containerImagePull(args []json.RawMessage) (string, error) {
	parent, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	ref, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	return jsonString(b.ct.ImagePull(parent, ref))
}

func (b *DoxBridge) containerImagePullCancel(args []json.RawMessage) (string, error) {
	parent, _ := argString(args, 0)
	b.ct.ImagePullCancel(parent)
	return "null", nil
}

func (b *DoxBridge) containerImageRemove(args []json.RawMessage) (string, error) {
	parent, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	ids, err := argStringSlice(args, 1)
	if err != nil {
		return "", err
	}
	force := argBool(args, 2)
	return jsonString(b.ct.ImageRemove(parent, ids, force))
}

func (b *DoxBridge) containerImagePrune(args []json.RawMessage) (string, error) {
	parent, _ := argString(args, 0)
	all := argBool(args, 1)
	return jsonString(b.ct.ImagePrune(parent, all))
}

func (b *DoxBridge) containerBuilderPrune(args []json.RawMessage) (string, error) {
	parent, _ := argString(args, 0)
	return jsonString(b.ct.BuilderPrune(parent))
}

func (b *DoxBridge) containerImageSave(args []json.RawMessage) (string, error) {
	parent, _ := argString(args, 0)
	ref, _ := argString(args, 1)
	return jsonString(b.ct.ExportImage(parent, ref))
}

func (b *DoxBridge) containerImageSaveLocal(args []json.RawMessage) (string, error) {
	ref, _ := argString(args, 0)
	outPath, _ := argString(args, 1)
	return jsonString(b.ct.ExportImageLocal(ref, outPath))
}

type containerRef struct {
	SessionID string `json:"sessionId"`
	Container string `json:"container"`
}

func (b *DoxBridge) removeContainer(args []json.RawMessage) (string, error) {
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] == '{' {
		var ref containerRef
		_ = json.Unmarshal(args[0], &ref)
		b.fw.RemoveByContainer(ref.SessionID, ref.Container)
	} else {
		sessionID, _ := argString(args, 0)
		containerName, _ := argString(args, 1)
		b.fw.RemoveByContainer(sessionID, containerName)
	}
	return "null", nil
}

// ---- agent ----

func optString(args []json.RawMessage, i int) string {
	if i >= len(args) || len(args[i]) == 0 || string(args[i]) == "null" {
		return ""
	}
	var s string
	_ = json.Unmarshal(args[i], &s)
	return s
}

func (b *DoxBridge) agentStatus(args []json.RawMessage) (string, error) {
	sessionID, _ := argString(args, 0)
	containerName := optString(args, 1)
	fresh := argBool(args, 2)
	return jsonString(b.ag.Status(sessionID, containerName, fresh))
}

func (b *DoxBridge) agentInstall(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	containerName := optString(args, 1)
	st, err := b.ag.Install(sessionID, containerName)
	if err != nil {
		return "", err
	}
	return jsonString(st)
}

func (b *DoxBridge) agentUninstall(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	containerName := optString(args, 1)
	st, err := b.ag.Uninstall(sessionID, containerName)
	if err != nil {
		return "", err
	}
	return jsonString(st)
}

func (b *DoxBridge) agentWatchPorts(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	if err := b.ag.WatchPorts(s, optString(args, 1)); err != nil {
		return "", err
	}
	return "null", nil
}

func (b *DoxBridge) agentUnwatchPorts(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	b.ag.UnwatchPorts(s, optString(args, 1))
	return "null", nil
}

func (b *DoxBridge) agentWatchStats(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	if err := b.ag.WatchStats(s, optString(args, 1)); err != nil {
		return "", err
	}
	return "null", nil
}

func (b *DoxBridge) agentUnwatchStats(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	b.ag.UnwatchStats(s, optString(args, 1))
	return "null", nil
}

func (b *DoxBridge) agentFsHold(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	if err := b.ag.Hold(s, optString(args, 1)); err != nil {
		return "", err
	}
	return "null", nil
}

func (b *DoxBridge) agentFsRelease(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	b.ag.Release(s, optString(args, 1))
	return "null", nil
}

func (b *DoxBridge) agentWatchFs(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	dirs, err := argStringSlice(args, 2)
	if err != nil {
		return "", err
	}
	if err := b.ag.WatchFs(s, optString(args, 1), dirs); err != nil {
		return "", err
	}
	return "null", nil
}

func (b *DoxBridge) agentUnwatchFs(args []json.RawMessage) (string, error) {
	s, _ := argString(args, 0)
	b.ag.UnwatchFs(s, optString(args, 1))
	return "null", nil
}

func (b *DoxBridge) agentCall(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	containerName := optString(args, 1)
	method, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	if !agentCallAllow[method] {
		return "", fmt.Errorf("agent 方法不在白名单: %s", method)
	}
	var params any
	if len(args) > 3 && len(args[3]) > 0 && string(args[3]) != "null" {
		if err := json.Unmarshal(args[3], &params); err != nil {
			return "", fmt.Errorf("agent 参数无效: %w", err)
		}
	} else {
		params = map[string]any{}
	}
	raw, err := b.ag.Call(sessionID, containerName, method, params)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "null", nil
	}
	return string(raw), nil
}

var agentSemverRe = regexp.MustCompile(`^v?(\d+)\.(\d+)(?:\.(\d+))?`)

func agentVersionAtLeast(version, min string) bool {
	parse := func(v string) ([3]int, bool) {
		m := agentSemverRe.FindStringSubmatch(strings.TrimSpace(v))
		if m == nil {
			return [3]int{}, false
		}
		var out [3]int
		for i := 0; i < 3; i++ {
			if i+1 < len(m) && m[i+1] != "" {
				_, _ = fmt.Sscanf(m[i+1], "%d", &out[i])
			}
		}
		return out, true
	}
	a, ok := parse(version)
	if !ok {
		return false
	}
	bmin, ok := parse(min)
	if !ok {
		return false
	}
	for i := 0; i < 3; i++ {
		if a[i] != bmin[i] {
			return a[i] > bmin[i]
		}
	}
	return true
}

func (b *DoxBridge) agentCapable(sessionID, containerName string) bool {
	return b.agentCapableAt(sessionID, containerName, "0.4.0")
}

func (b *DoxBridge) agentCapableAt(sessionID, containerName, min string) bool {
	st := b.ag.Status(sessionID, containerName, false)
	return st.Installed && st.Version != "" && agentVersionAtLeast(st.Version, min)
}

const (
	agentChunkSize    = 1024 * 1024
	agentChunkWindow  = 6
	agentStreamMinVer = "0.9.6"
)

type agentChunkJob struct {
	offset int64
	length int
}

func (b *DoxBridge) containerAgentUpload(sessionID, containerName, localPath, containerPath string, progress func(int64), isCanceled func() bool) error {
	call := func(method string, params map[string]any) (json.RawMessage, error) {
		return b.ag.Call(sessionID, containerName, method, params)
	}
	fh, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return err
	}
	localSize := st.Size()
	begin := func() (string, int64, error) {
		raw, err := call("fs_write_begin", map[string]any{"path": containerPath})
		if err != nil {
			return "", 0, err
		}
		var res struct {
			Tmp          string `json:"tmp"`
			ExistingSize int64  `json:"existing_size"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return "", 0, err
		}
		return res.Tmp, res.ExistingSize, nil
	}
	tmp, offset, err := begin()
	if err != nil {
		return err
	}
	if offset > localSize {
		_, _ = call("fs_write_abort", map[string]any{"tmp": tmp})
		tmp, offset, err = begin()
		if err != nil {
			return err
		}
		offset = 0
	}
	if offset > 0 {
		progress(offset)
	}
	var mu sync.Mutex
	var firstErr error
	var confirmed int64
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	jobs := make(chan agentChunkJob)
	var wg sync.WaitGroup
	for w := 0; w < agentChunkWindow; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, agentChunkSize)
			for job := range jobs {
				mu.Lock()
				failed := firstErr != nil
				mu.Unlock()
				if failed || isCanceled() {
					continue
				}
				n, rerr := fh.ReadAt(buf[:job.length], job.offset)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					fail(rerr)
					continue
				}
				if n == 0 {
					continue
				}
				if _, err := call("fs_write_chunk", map[string]any{
					"tmp": tmp, "offset": job.offset, "data": encodeBase64(buf[:n]),
				}); err != nil {
					fail(err)
					continue
				}
				mu.Lock()
				confirmed += int64(n)
				progress(offset + confirmed)
				mu.Unlock()
			}
		}()
	}
	for pos := offset; pos < localSize; pos += agentChunkSize {
		if isCanceled() {
			break
		}
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed {
			break
		}
		length := int(localSize - pos)
		if length > agentChunkSize {
			length = agentChunkSize
		}
		jobs <- agentChunkJob{offset: pos, length: length}
	}
	close(jobs)
	wg.Wait()
	if isCanceled() || (isCanceled() && firstErr != nil) {
		_, _ = call("fs_write_abort", map[string]any{"tmp": tmp})
		return errors.New("__transfer_canceled__")
	}
	if firstErr != nil {
		// Failure keeps the deterministic tmp so the next attempt resumes.
		return firstErr
	}
	if _, err := call("fs_write_commit", map[string]any{"tmp": tmp, "path": containerPath}); err != nil {
		return err
	}
	return nil
}

// containerAgentDownload returns (true, err) when the agent ≥0.9.6 chunk
// channel handled the download; false means caller should use docker cp relay.
func (b *DoxBridge) containerAgentDownload(sessionID, containerName, remotePath, localPath string, progress func(int64), isCanceled func() bool) (bool, error) {
	call := func(method string, params map[string]any) (json.RawMessage, error) {
		return b.ag.Call(sessionID, containerName, method, params)
	}
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return true, err
	}
	// Ask the agent for the size up front: small files avoid several
	// out-of-range chunk probes, and a stale local partial longer than the
	// remote file can be restarted from byte 0 instead of keeping a corrupt
	// prefix.
	var remoteSize int64 = -1
	if raw, serr := call("fs_stat", map[string]any{"path": remotePath}); serr == nil {
		var st struct {
			IsDir bool  `json:"is_dir"`
			Size  int64 `json:"size"`
		}
		if json.Unmarshal(raw, &st) == nil {
			if st.IsDir {
				return true, fmt.Errorf("目标是目录：%s", remotePath)
			}
			remoteSize = st.Size
		}
	}
	localTmp := localPath + ".dox-part"
	var offset int64
	if st, err := os.Stat(localTmp); err == nil && st.Mode().IsRegular() {
		offset = st.Size()
	}
	localFile, err := os.OpenFile(localTmp, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return true, err
	}
	if remoteSize >= 0 && offset > remoteSize {
		offset = 0
		if err := localFile.Truncate(0); err != nil {
			_ = localFile.Close()
			return true, err
		}
	} else if offset > 0 {
		progress(offset)
	}
	var mu sync.Mutex
	var firstErr error
	var canceled bool
	var eofSeen bool
	readPos := offset
	var confirmed int64
	maxWritten := offset
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for w := 0; w < agentChunkWindow; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if isCanceled() {
					mu.Lock()
					canceled = true
					mu.Unlock()
					return
				}
				mu.Lock()
				if firstErr != nil || eofSeen || (remoteSize >= 0 && readPos >= remoteSize) {
					mu.Unlock()
					return
				}
				pos := readPos
				readPos += agentChunkSize
				mu.Unlock()
				raw, err := call("fs_read_chunk", map[string]any{"path": remotePath, "offset": pos, "length": agentChunkSize})
				if err != nil {
					if isCanceled() {
						mu.Lock()
						canceled = true
						mu.Unlock()
						return
					}
					fail(err)
					return
				}
				if isCanceled() {
					mu.Lock()
					canceled = true
					mu.Unlock()
					return
				}
				var res struct {
					Data string `json:"data"`
					EOF  bool   `json:"eof"`
					Size int64  `json:"size"`
				}
				if err := json.Unmarshal(raw, &res); err != nil {
					fail(err)
					return
				}
				data, derr := decodeBase64Tolerant(res.Data)
				if derr != nil {
					fail(derr)
					return
				}
				mu.Lock()
				if res.Size >= 0 {
					remoteSize = res.Size
				}
				mu.Unlock()
				if len(data) > 0 {
					if _, werr := localFile.WriteAt(data, pos); werr != nil {
						fail(werr)
						return
					}
					mu.Lock()
					confirmed += int64(len(data))
					if pos+int64(len(data)) > maxWritten {
						maxWritten = pos + int64(len(data))
					}
					progress(offset + confirmed)
					mu.Unlock()
				}
				if res.EOF || len(data) == 0 {
					mu.Lock()
					eofSeen = true
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	finishErr := func() error {
		if canceled || isCanceled() {
			return errors.New("__transfer_canceled__")
		}
		if firstErr != nil {
			return firstErr
		}
		mu.Lock()
		rsize, written := remoteSize, maxWritten
		mu.Unlock()
		if rsize >= 0 && written > rsize {
			if err := localFile.Truncate(rsize); err != nil {
				return err
			}
			written = rsize
		}
		if rsize >= 0 && written < rsize {
			return fmt.Errorf("下载不完整：已写入 %d/%d 字节", written, rsize)
		}
		return nil
	}()
	closeErr := localFile.Close()
	if finishErr == nil {
		finishErr = closeErr
	}
	if finishErr != nil {
		if isCanceled() || canceled {
			_ = os.Remove(localTmp)
			return true, finishErr
		}
		// Non-cancel failures keep the partial .dox-part for the next attempt.
		return true, finishErr
	}
	if err := os.Rename(localTmp, localPath); err != nil {
		return true, err
	}
	return true, nil
}

type procInfoOut struct {
	PID        int     `json:"pid"`
	PPID       int     `json:"ppid"`
	User       string  `json:"user"`
	RSSBytes   int64   `json:"rssBytes"`
	CPUPercent float64 `json:"cpuPercent"`
	MemPercent float64 `json:"memPercent"`
	Command    string  `json:"command"`
}

type procListOut struct {
	Via       string        `json:"via"`
	Processes []procInfoOut `json:"processes"`
}

var psLineRe = regexp.MustCompile(`^(\d+)\s+(\d+)\s+(\S+)\s+([\d.]+)\s+([\d.]+)\s+(\d+)\s+(.*)$`)

func (b *DoxBridge) procList(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	containerName := optString(args, 1)
	if b.agentCapable(sessionID, containerName) {
		raw, err := b.ag.Call(sessionID, containerName, "ps_list", map[string]any{"sample_ms": 300})
		if err != nil {
			return "", err
		}
		var res struct {
			Processes []struct {
				PID        int     `json:"pid"`
				PPID       int     `json:"ppid"`
				User       string  `json:"user"`
				RSSBytes   int64   `json:"rss_bytes"`
				CPUPercent float64 `json:"cpu_percent"`
				MemPercent float64 `json:"mem_percent"`
				Command    string  `json:"command"`
			} `json:"processes"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return "", err
		}
		out := procListOut{Via: "agent", Processes: make([]procInfoOut, 0, len(res.Processes))}
		for _, p := range res.Processes {
			out.Processes = append(out.Processes, procInfoOut{
				PID: p.PID, PPID: p.PPID, User: p.User, RSSBytes: p.RSSBytes,
				CPUPercent: p.CPUPercent, MemPercent: p.MemPercent, Command: p.Command,
			})
		}
		return jsonString(out)
	}
	if containerName != "" {
		return "", errors.New("容器里的进程管理需要容器助手 v0.4.0（侧栏「远程助手」安装/升级）")
	}
	client := b.ssh.Client(sessionID)
	if client == nil {
		return "", errors.New("会话不存在或已断开")
	}
	res, err := sshsvc.RunCapture(client, `ps -eo pid=,ppid=,user=,pcpu=,pmem=,rss=,args= 2>/dev/null`, 8*time.Second, 8*1024*1024)
	if err != nil {
		return "", err
	}
	out := procListOut{Via: "fallback-ps", Processes: []procInfoOut{}}
	for _, line := range strings.Split(res.Stdout, "\n") {
		m := psLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		var pid, ppid, rss int64
		var cpu, mem float64
		_, _ = fmt.Sscanf(m[1], "%d", &pid)
		_, _ = fmt.Sscanf(m[2], "%d", &ppid)
		_, _ = fmt.Sscanf(m[4], "%f", &cpu)
		_, _ = fmt.Sscanf(m[5], "%f", &mem)
		_, _ = fmt.Sscanf(m[6], "%d", &rss)
		out.Processes = append(out.Processes, procInfoOut{
			PID: int(pid), PPID: int(ppid), User: m[3], RSSBytes: rss * 1024,
			CPUPercent: cpu, MemPercent: mem, Command: m[7],
		})
	}
	return jsonString(out)
}

func (b *DoxBridge) procKill(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	pid, err := argInt(args, 1)
	if err != nil {
		return "", err
	}
	signal, err := argInt(args, 2)
	if err != nil {
		return "", err
	}
	containerName := optString(args, 3)
	if pid < 2 {
		return "", errors.New("非法的 pid")
	}
	if signal != 15 && signal != 9 {
		return "", errors.New("只允许 SIGTERM(15) / SIGKILL(9)")
	}
	if b.agentCapable(sessionID, containerName) {
		if _, err := b.ag.Call(sessionID, containerName, "ps_kill", map[string]any{"pid": pid, "signal": signal}); err != nil {
			return "", err
		}
		return "null", nil
	}
	if containerName != "" {
		return "", errors.New("容器里结束进程需要容器助手 v0.4.0（侧栏「远程助手」安装/升级）")
	}
	client := b.ssh.Client(sessionID)
	if client == nil {
		return "", errors.New("会话不存在或已断开")
	}
	if _, err := sshsvc.RunCapture(client, fmt.Sprintf("kill -%d %d", signal, pid), 8*time.Second, 1<<20); err != nil {
		return "", err
	}
	return "null", nil
}

// ---- container transfers (docker/podman cp relay + agent fs) ----

func (b *DoxBridge) runtimeBin(sessionID string) (string, error) {
	return b.containerRuntimePrefix(sessionID)
}

func (b *DoxBridge) runtimeCp(sessionID, src, dst string) error {
	return b.runtimeCpCancel(sessionID, src, dst, nil)
}

func (b *DoxBridge) runtimeCpCancel(sessionID, src, dst string, setCancel func(func())) error {
	bin, err := b.runtimeBin(sessionID)
	if err != nil {
		return err
	}
	var canceled atomic.Bool
	if container.IsLocal(sessionID) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "cp", src, dst)
		procutil.HideWindow(cmd)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if setCancel != nil {
			setCancel(func() {
				canceled.Store(true)
				cancel()
			})
		}
		if err := cmd.Run(); err != nil {
			if canceled.Load() {
				return errors.New("__transfer_canceled__")
			}
			if ctx.Err() == context.DeadlineExceeded {
				return errors.New("容器复制超时")
			}
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = err.Error()
			}
			return fmt.Errorf("容器复制失败：%s", msg)
		}
		return nil
	}
	client := b.ssh.Client(sessionID)
	if client == nil {
		return errors.New("会话已断开")
	}
	// Quote each argv for the remote login shell; never splice raw paths into
	// an inner `sh -c` script (spaces, $, backticks, ; would execute).
	cmdline := shQuote(bin) + " cp -- " + shQuote(src) + " " + shQuote(dst)
	sess, err := client.NewSession()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	sess.Stderr = &stderr
	if setCancel != nil {
		setCancel(func() {
			canceled.Store(true)
			_ = sess.Close()
		})
	}
	var timedOut atomic.Bool
	timer := time.AfterFunc(10*time.Minute, func() {
		timedOut.Store(true)
		_ = sess.Close()
	})
	err = sess.Run(cmdline)
	timer.Stop()
	_ = sess.Close()
	if err != nil {
		if canceled.Load() {
			return errors.New("__transfer_canceled__")
		}
		if timedOut.Load() {
			return errors.New("容器复制超时")
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("容器复制失败：%s", msg)
	}
	return nil
}

func (b *DoxBridge) containerHasTar(sessionID, bin, containerName string) bool {
	client := b.ssh.Client(sessionID)
	if client == nil {
		return false
	}
	cmd := shQuote(bin) + " exec " + shQuote(containerName) + " sh -c " + shQuote("command -v tar")
	_, err := sshsvc.RunCapture(client, cmd, 5*time.Second, 1<<20)
	return err == nil
}

func (b *DoxBridge) ensureContainerDir(sessionID, containerName, dir string) error {
	if dir == "" || dir == "/" || dir == "." {
		return nil
	}
	_, err := b.ag.Call(sessionID, containerName, "fs_mkdir", map[string]any{"path": dir})
	return err
}

func (b *DoxBridge) containerStat(sessionID, containerName, p string) (bool, int64, error) {
	raw, err := b.ag.Call(sessionID, containerName, "fs_stat", map[string]any{"path": p})
	if err != nil {
		return false, 0, err
	}
	var st struct {
		IsDir bool  `json:"is_dir"`
		Size  int64 `json:"size"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return false, 0, err
	}
	return st.IsDir, st.Size, nil
}

func (b *DoxBridge) enqueueContainerUpload(sessionID, containerName, localPath, remoteDir string) ([]transfer.Task, error) {
	if !container.ValidTarget(containerName) {
		return nil, fmt.Errorf("容器名不合法：%q", containerName)
	}
	st, err := os.Stat(localPath)
	if err != nil {
		return nil, err
	}
	created := []transfer.Task{}
	if st.Mode().IsRegular() {
		remotePath := path.Join(remoteDir, filepath.Base(localPath))
		t := b.addContainerUpTask(sessionID, containerName, localPath, remotePath, st.Size(), filepath.Base(localPath))
		created = append(created, t)
		return created, nil
	}
	if st.IsDir() {
		rootName := filepath.Base(localPath)
		if b.agentCapableAt(sessionID, containerName, archiveStreamMinVer) {
			gen := b.tr.Generation()
			var entries []archiveLocalEntry
			var fileCount int
			var total int64
			err := collectArchiveEntries(localPath, rootName, func() bool { return b.tr.IsStale(gen) }, &entries, &fileCount, &total)
			if err != nil && !errors.Is(err, filepath.SkipAll) {
				return nil, err
			}
			if b.tr.IsStale(gen) {
				return []transfer.Task{}, nil
			}
			display := fmt.Sprintf("%s/（%d 个文件，agent 整流）", rootName, fileCount)
			remoteTarget := path.Join(remoteDir, rootName)
			entCopy := entries
			totalCopy := total
			task := b.tr.EnqueueCustom(sessionID, containerName, transfer.DirUpload, localPath, remoteTarget, display, totalCopy,
				func(progress func(int64), setCancel func(func()), isCanceled func() bool) error {
					if err := b.ensureContainerDir(sessionID, containerName, remoteDir); err != nil {
						return fmt.Errorf("创建容器目录失败: %w", err)
					}
					return b.containerArchiveUpload(sessionID, containerName, entCopy, totalCopy, remoteDir, progress, setCancel, isCanceled)
				})
			return []transfer.Task{task}, nil
		}
		if err := b.ensureContainerDir(sessionID, containerName, path.Join(remoteDir, rootName)); err != nil {
			return nil, fmt.Errorf("创建容器目录失败: %w", err)
		}
		gen := b.tr.Generation()
		err = filepath.WalkDir(localPath, func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if b.tr.IsStale(gen) {
				return filepath.SkipAll
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			rel, _ := filepath.Rel(localPath, p)
			relPosix := filepath.ToSlash(rel)
			if d.IsDir() {
				if p == localPath {
					return nil
				}
				// Explicitly create directories so empty subdirectories survive
				// (only files are enumerated as tasks in this relay path).
				if err := b.ensureContainerDir(sessionID, containerName, path.Join(remoteDir, rootName, relPosix)); err != nil {
					return err
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			if b.tr.IsStale(gen) {
				return filepath.SkipAll
			}
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			remotePath := path.Join(remoteDir, rootName, relPosix)
			t := b.addContainerUpTask(sessionID, containerName, p, remotePath, info.Size(), rootName+"/"+relPosix)
			created = append(created, t)
			return nil
		})
		if err != nil && !errors.Is(err, filepath.SkipAll) {
			return created, err
		}
	}
	return created, nil
}

func (b *DoxBridge) addContainerUpTask(sessionID, containerName, localPath, containerPath string, size int64, displayName string) transfer.Task {
	return b.tr.EnqueueCustom(sessionID, containerName, transfer.DirUpload, localPath, containerPath, displayName, size,
		func(progress func(int64), setCancel func(func()), isCanceled func() bool) error {
			if err := b.ensureContainerDir(sessionID, containerName, path.Dir(containerPath)); err != nil {
				return fmt.Errorf("创建容器目录失败: %w", err)
			}
			direct := false
			if b.agentCapableAt(sessionID, containerName, agentStreamMinVer) {
				direct = true
				if err := b.containerAgentUpload(sessionID, containerName, localPath, containerPath, progress, isCanceled); err != nil {
					return err
				}
			}
			hostSrc := localPath
			if !direct && !container.IsLocal(sessionID) {
				sc, err := b.ssh.SFTP(sessionID)
				if err != nil {
					return err
				}
				stage := fmt.Sprintf("/tmp/.dox-stage-%s", strings.ReplaceAll(uuidString(), "-", "")[:8])
				if err := sc.MkdirAll(stage); err != nil {
					return err
				}
				defer func() {
					if client := b.ssh.Client(sessionID); client != nil {
						_, _ = sshsvc.RunCapture(client, shellRun("rm -rf -- "+shQuote(stage)), 30*time.Second, 1<<20)
					} else if sc2, err := b.ssh.SFTP(sessionID); err == nil {
						_ = removeRecursiveSFTP(sc2, stage)
					}
				}()
				stagePath := path.Join(stage, path.Base(containerPath))
				in, err := os.Open(localPath)
				if err != nil {
					return err
				}
				out, err := sc.OpenFile(stagePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
				if err != nil {
					_ = in.Close()
					return err
				}
				buf := make([]byte, 256*1024)
				var written int64
				for {
					if isCanceled() {
						_ = in.Close()
						_ = out.Close()
						return errors.New("__transfer_canceled__")
					}
					n, rerr := in.Read(buf)
					if n > 0 {
						if _, werr := out.Write(buf[:n]); werr != nil {
							_ = in.Close()
							_ = out.Close()
							return werr
						}
						written += int64(n)
						progress(written)
					}
					if rerr == io.EOF {
						break
					}
					if rerr != nil {
						_ = in.Close()
						_ = out.Close()
						return rerr
					}
				}
				_ = in.Close()
				if err := out.Close(); err != nil {
					return err
				}
				hostSrc = stagePath
			}
			if !direct {
				if err := b.runtimeCpCancel(sessionID, hostSrc, containerName+":"+containerPath, setCancel); err != nil {
					return err
				}
			}
			isDir, landedSize, err := b.containerStat(sessionID, containerName, containerPath)
			if err != nil {
				return fmt.Errorf("容器上传校验失败：%w", err)
			}
			if isDir {
				return fmt.Errorf("容器上传校验失败：目标是目录 %s", containerPath)
			}
			if landedSize != size {
				return fmt.Errorf("上传校验失败：容器内大小 %d，预期 %d", landedSize, size)
			}
			progress(size)
			return nil
		})
}

func (b *DoxBridge) enqueueContainerDownload(sessionID, containerName, remotePath, localPath string) (*transfer.Task, error) {
	if !container.ValidTarget(containerName) {
		return nil, fmt.Errorf("容器名不合法：%q", containerName)
	}
	isDir, size, err := b.containerStat(sessionID, containerName, remotePath)
	if err != nil {
		return nil, err
	}
	if isDir {
		return nil, fmt.Errorf("目标是目录：%s", remotePath)
	}
	return b.enqueueContainerDownloadFile(sessionID, containerName, remotePath, localPath, size), nil
}

func (b *DoxBridge) enqueueContainerDownloadFile(sessionID, containerName, remotePath, localPath string, size int64) *transfer.Task {
	t := b.tr.EnqueueCustom(sessionID, containerName, transfer.DirDownload, localPath, remotePath, "", size,
		func(progress func(int64), setCancel func(func()), isCanceled func() bool) error {
			if isCanceled() {
				return errors.New("__transfer_canceled__")
			}
			if b.agentCapableAt(sessionID, containerName, agentStreamMinVer) {
				if used, err := b.containerAgentDownload(sessionID, containerName, remotePath, localPath, progress, isCanceled); used {
					return err
				}
			}
			stage := filepath.Join(os.TempDir(), ".dox-stage-"+strings.ReplaceAll(uuidString(), "-", "")[:8])
			if err := os.MkdirAll(stage, 0o755); err != nil {
				return err
			}
			defer os.RemoveAll(stage)
			stagePath := filepath.Join(stage, path.Base(remotePath))
			srcSpec := containerName + ":" + remotePath
			var sourcePath string
			if container.IsLocal(sessionID) {
				if err := b.runtimeCpCancel(sessionID, srcSpec, stagePath, setCancel); err != nil {
					return err
				}
				sourcePath = stagePath
			} else {
				client := b.ssh.Client(sessionID)
				if client == nil {
					return errors.New("会话已断开")
				}
				hostStage := fmt.Sprintf("/tmp/.dox-stage-%s", strings.ReplaceAll(uuidString(), "-", "")[:8])
				if _, err := sshsvc.RunCapture(client, shellRun("mkdir -p -- "+shQuote(hostStage)), 30*time.Second, 1<<20); err != nil {
					return err
				}
				defer func() {
					if c := b.ssh.Client(sessionID); c != nil {
						_, _ = sshsvc.RunCapture(c, shellRun("rm -rf -- "+shQuote(hostStage)), 30*time.Second, 1<<20)
					} else if sc2, err := b.ssh.SFTP(sessionID); err == nil {
						_ = removeRecursiveSFTP(sc2, hostStage)
					}
				}()
				hostDst := path.Join(hostStage, path.Base(remotePath))
				if err := b.runtimeCpCancel(sessionID, srcSpec, hostDst, setCancel); err != nil {
					return err
				}
				if isCanceled() {
					return errors.New("__transfer_canceled__")
				}
				sc, err := b.ssh.SFTP(sessionID)
				if err != nil {
					return err
				}
				rf, err := sc.Open(hostDst)
				if err != nil {
					return err
				}
				defer rf.Close()
				if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
					return err
				}
				localTmp := localPath + ".dox-part-" + strings.ReplaceAll(uuidString(), "-", "")[:8]
				lf, err := os.OpenFile(localTmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
				if err != nil {
					return err
				}
				done := false
				defer func() {
					if !done {
						_ = lf.Close()
						_ = os.Remove(localTmp)
					}
				}()
				buf := make([]byte, 256*1024)
				var copied int64
				for {
					if isCanceled() {
						return errors.New("__transfer_canceled__")
					}
					n, rerr := rf.Read(buf)
					if n > 0 {
						if _, werr := lf.Write(buf[:n]); werr != nil {
							return werr
						}
						copied += int64(n)
						progress(copied)
					}
					if rerr == io.EOF {
						break
					}
					if rerr != nil {
						return rerr
					}
				}
				if err := lf.Close(); err != nil {
					return err
				}
				if err := os.Rename(localTmp, localPath); err != nil {
					return err
				}
				done = true
				return nil
			}
			// local container: copy staged file next to destination then rename so
			// cancelling mid-copy never truncates/deletes a pre-existing file.
			if isCanceled() {
				return errors.New("__transfer_canceled__")
			}
			in, err := os.Open(sourcePath)
			if err != nil {
				return err
			}
			defer in.Close()
			if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
				return err
			}
			localTmp := localPath + ".dox-part-" + strings.ReplaceAll(uuidString(), "-", "")[:8]
			out, err := os.OpenFile(localTmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			done := false
			defer func() {
				if !done {
					_ = out.Close()
					_ = os.Remove(localTmp)
				}
			}()
			buf := make([]byte, 256*1024)
			var copied int64
			for {
				if isCanceled() {
					return errors.New("__transfer_canceled__")
				}
				n, rerr := in.Read(buf)
				if n > 0 {
					if _, werr := out.Write(buf[:n]); werr != nil {
						return werr
					}
					copied += int64(n)
					progress(copied)
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					return rerr
				}
			}
			if err := out.Close(); err != nil {
				return err
			}
			if err := os.Rename(localTmp, localPath); err != nil {
				return err
			}
			done = true
			return nil
		})
	return &t
}

func (b *DoxBridge) enqueueContainerDownloadDir(sessionID, containerName, remotePath, localDir string) ([]transfer.Task, error) {
	if !container.ValidTarget(containerName) {
		return nil, fmt.Errorf("容器名不合法：%q", containerName)
	}
	rootName := sanitizeName(path.Base(remotePath))
	rootLocal := filepath.Join(localDir, rootName)
	// Remote containers that have sh + tar stream one raw tar without relying on
	// dox-agent or host-side staging files (Electron parity).
	if !container.IsLocal(sessionID) {
		if bin, err := b.runtimeBin(sessionID); err == nil && b.containerHasTar(sessionID, bin, containerName) {
			cmd := shQuote(bin) + " exec -i " + shQuote(containerName) + " tar -cf - -C " +
				shQuote(path.Dir(remotePath)) + " -- " + shQuote(path.Base(remotePath))
			t, err := b.tr.EnqueueCommandTar(sessionID, localDir, remotePath, rootName+"/（容器整流）", cmd)
			if err != nil {
				return nil, err
			}
			return []transfer.Task{*t}, nil
		}
	}
	if b.agentCapableAt(sessionID, containerName, archiveStreamMinVer) {
		task := b.tr.EnqueueCustom(sessionID, containerName, transfer.DirDownload, rootLocal, remotePath, rootName+"/（agent 整流）", 0,
			func(progress func(int64), setCancel func(func()), isCanceled func() bool) error {
				return b.containerArchiveDownload(sessionID, containerName, remotePath, localDir, progress, setCancel, isCanceled)
			})
		return []transfer.Task{task}, nil
	}
	if err := os.MkdirAll(rootLocal, 0o755); err != nil {
		return nil, err
	}
	gen := b.tr.Generation()
	created := []transfer.Task{}
	var walk func(rDir, lDir string) error
	walk = func(rDir, lDir string) error {
		if b.tr.IsStale(gen) {
			return nil
		}
		raw, err := b.ag.Call(sessionID, containerName, "fs_list", map[string]any{"path": rDir})
		if err != nil {
			return err
		}
		if b.tr.IsStale(gen) {
			return nil
		}
		var res struct {
			Entries []struct {
				Name      string `json:"name"`
				IsDir     bool   `json:"is_dir"`
				IsSymlink bool   `json:"is_symlink"`
				Size      int64  `json:"size"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return err
		}
		for _, e := range res.Entries {
			if b.tr.IsStale(gen) {
				break
			}
			if e.IsSymlink {
				continue
			}
			rChild := path.Join(rDir, e.Name)
			lChild := filepath.Join(lDir, sanitizeName(e.Name))
			if e.IsDir {
				if err := os.MkdirAll(lChild, 0o755); err != nil {
					return err
				}
				if err := walk(rChild, lChild); err != nil {
					return err
				}
			} else {
				t := b.enqueueContainerDownloadFile(sessionID, containerName, rChild, lChild, e.Size)
				created = append(created, *t)
			}
		}
		return nil
	}
	if err := walk(remotePath, rootLocal); err != nil {
		return created, err
	}
	if b.tr.IsStale(gen) {
		return created, nil
	}
	if len(created) == 0 {
		t := b.tr.EnqueueCustom(sessionID, containerName, transfer.DirDownload, rootLocal, remotePath, rootName+"/", 0,
			func(progress func(int64), setCancel func(func()), isCanceled func() bool) error { return nil })
		created = append(created, t)
	}
	return created, nil
}

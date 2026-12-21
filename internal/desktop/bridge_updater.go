package desktop

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xxipv6/Dox/internal/procutil"
)

const (
	updaterMirrorFeed   = "https://gh-proxy.org/https://github.com/xxipv6/Dox/releases/latest/download/"
	updaterGithubFeed   = "https://github.com/xxipv6/Dox/releases/latest/download/"
	updaterReleasesPage = "https://github.com/xxipv6/Dox/releases/latest"
	updaterStallTimeout = 60 * time.Second
)

type updaterState struct {
	Phase          string   `json:"phase"`
	CurrentVersion string   `json:"currentVersion"`
	Version        string   `json:"version,omitempty"`
	Error          string   `json:"error,omitempty"`
	Source         string   `json:"source,omitempty"`
	ManualURL      string   `json:"manualUrl,omitempty"`
	Notes          []string `json:"notes,omitempty"`
	Supported      bool     `json:"supported"`
	Percent        float64  `json:"percent,omitempty"`
	BytesPerSecond int64    `json:"bytesPerSecond,omitempty"`
	Transferred    int64    `json:"transferred,omitempty"`
	Total          int64    `json:"total,omitempty"`
}

type updaterManifest struct {
	Version string
	Path    string
	SHA512  string
	Size    int64
}

type updaterService struct {
	emit    func(updaterState)
	dataDir string

	mu             sync.Mutex
	state          updaterState
	notes          []string
	manifest       updaterManifest
	assetBase      string
	assetSource    string
	downloadedPath string
	stop           chan struct{}
	once           sync.Once
	cancelDownload context.CancelFunc
	installing     atomic.Bool
}

func newUpdaterService(emit func(updaterState), dataDir string) *updaterService {
	u := &updaterService{emit: emit, dataDir: dataDir, stop: make(chan struct{})}
	u.state = updaterState{
		Phase:          "idle",
		CurrentVersion: appVersion,
		Supported:      PlatformName() == "win32",
	}
	return u
}

func (u *updaterService) start() {
	go func() {
		select {
		case <-time.After(10 * time.Second):
			_ = u.check(false)
		case <-u.stop:
		}
	}()
}

// Close stops background work; an already downloaded update is installed on
// normal quit (matching Electron's autoInstallOnAppQuit), without relaunching.
func (u *updaterService) Close() {
	u.mu.Lock()
	cancel := u.cancelDownload
	u.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if !u.installing.Load() {
		u.mu.Lock()
		hasDownload := u.downloadedPath != "" && u.state.Phase == "downloaded" && u.state.Supported
		u.mu.Unlock()
		if hasDownload {
			_ = u.Install(false)
		}
	}
	u.once.Do(func() { close(u.stop) })
}

func (u *updaterService) Get() updaterState {
	u.mu.Lock()
	defer u.mu.Unlock()
	cp := u.state
	cp.Notes = append([]string(nil), u.state.Notes...)
	return cp
}

func (u *updaterService) emitLocked() {
	cp := u.state
	cp.Notes = append([]string(nil), u.state.Notes...)
	emit := u.emit
	if emit != nil {
		emit(cp)
	}
}

func (u *updaterService) setPhase(phase string, patch func(*updaterState)) {
	u.mu.Lock()
	u.state.Phase = phase
	if patch != nil {
		patch(&u.state)
	}
	u.emitLocked()
	u.mu.Unlock()
}

func parseSemver(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, _ := strconv.Atoi(parts[i])
		out[i] = n
	}
	return out
}

func versionOlder(a, b string) bool {
	pa, pb := parseSemver(a), parseSemver(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func updaterChannelFile() string {
	switch PlatformName() {
	case "darwin":
		// macOS 只做轻量版本检查（不自动安装）。发布流程只产 latest.yml
		//（Windows 清单），没有 latest-mac.yml；沿用 latest.yml 的 version 字段，
		// 否则轻量检查永远 404。
		return "latest.yml"
	case "win32":
		return "latest.yml"
	default:
		return "latest-linux.yml"
	}
}

func updaterAssetName(version string) string {
	return "Dox-" + version + "-windows-amd64.exe"
}

func trimYamlValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func parseUpdaterManifest(data []byte) (updaterManifest, error) {
	var m updaterManifest
	for _, raw := range bytes.Split(data, []byte("\n")) {
		line := strings.TrimRight(string(raw), "\r")
		if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = trimYamlValue(val)
		switch strings.TrimSpace(key) {
		case "version":
			m.Version = val
		case "path":
			m.Path = val
		case "sha512":
			m.SHA512 = val
		case "size":
			n, err := strconv.ParseInt(val, 10, 64)
			if err == nil {
				m.Size = n
			}
		}
	}
	if m.Version == "" {
		return m, errors.New("更新清单里没有版本号")
	}
	if m.Path == "" {
		m.Path = updaterAssetName(m.Version)
	}
	if filepath.Base(m.Path) != m.Path {
		return m, errors.New("更新清单里的文件名无效")
	}
	if m.SHA512 == "" {
		return m, errors.New("更新清单缺少 sha512")
	}
	return m, nil
}

func (u *updaterService) manualURLFor(m updaterManifest, base string) string {
	if PlatformName() != "win32" {
		return updaterReleasesPage
	}
	name := m.Path
	if name == "" {
		name = updaterAssetName(m.Version)
	}
	if base == "" {
		base = updaterMirrorFeed
	}
	return base + name
}

var updaterHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 20 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	},
}

func updaterFetch(url string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Dox/"+appVersion)
	resp, err := updaterHTTPClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("请求超时")
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
}

func (u *updaterService) check(manual bool) error {
	u.mu.Lock()
	phase := u.state.Phase
	supported := u.state.Supported
	u.mu.Unlock()
	if phase == "checking" || phase == "downloading" || phase == "downloaded" {
		return nil
	}
	u.setPhase("checking", func(s *updaterState) {
		s.Error = ""
		s.Notes = nil
		s.Version = ""
		s.Percent = 0
		s.BytesPerSecond = 0
		s.Transferred = 0
		s.Total = 0
		s.ManualURL = ""
	})
	if !supported {
		return u.lightweightCheck(manual)
	}
	channel := updaterChannelFile()
	type source struct {
		label string
		base  string
	}
	sources := []source{{"mirror", updaterMirrorFeed}, {"github", updaterGithubFeed}}
	var lastErr error
	for _, src := range sources {
		data, err := updaterFetch(src.base+channel, 10*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		m, err := parseUpdaterManifest(data)
		if err != nil {
			lastErr = err
			continue
		}
		if versionOlder(appVersion, m.Version) {
			u.mu.Lock()
			u.manifest = m
			u.assetBase = src.base
			u.assetSource = src.label
			u.mu.Unlock()
			u.setPhase("available", func(s *updaterState) {
				s.Version = m.Version
				s.ManualURL = u.manualURLFor(m, src.base)
				s.Source = src.label
				s.Notes = nil
			})
			go u.fetchNotes(m.Version)
			go u.download(m, src.label, src.base)
			return nil
		}
		u.setPhase("up-to-date", func(s *updaterState) {
			s.Version = ""
			s.ManualURL = ""
			s.Source = ""
		})
		return nil
	}
	return u.checkFailed(manual, lastErr)
}

func (u *updaterService) lightweightCheck(manual bool) error {
	channel := updaterChannelFile()
	type source struct {
		label string
		base  string
	}
	sources := []source{{"mirror", updaterMirrorFeed}, {"github", updaterGithubFeed}}
	var lastErr error
	for _, src := range sources {
		data, err := updaterFetch(src.base+channel, 10*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		m, err := parseUpdaterManifest(data)
		if err != nil {
			lastErr = err
			continue
		}
		if versionOlder(appVersion, m.Version) {
			u.mu.Lock()
			u.manifest = m
			u.mu.Unlock()
			u.setPhase("available", func(s *updaterState) {
				s.Version = m.Version
				s.ManualURL = u.manualURLFor(m, src.base)
				s.Source = src.label
			})
			go u.fetchNotes(m.Version)
			return nil
		}
		u.setPhase("up-to-date", func(s *updaterState) {
			s.Version = ""
			s.ManualURL = ""
			s.Source = ""
		})
		return nil
	}
	return u.checkFailed(manual, lastErr)
}

func (u *updaterService) checkFailed(manual bool, lastErr error) error {
	msg := "检查更新失败"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	u.mu.Lock()
	pending := u.state.Version
	var m updaterManifest
	if pending != "" {
		m = u.manifest
	}
	u.mu.Unlock()
	if pending != "" {
		u.setPhase("available", func(s *updaterState) {
			s.Version = pending
			s.ManualURL = u.manualURLFor(m, updaterMirrorFeed)
		})
	} else if manual {
		u.setPhase("error", func(s *updaterState) {
			s.Error = msg
			s.ManualURL = updaterReleasesPage
		})
	} else {
		u.setPhase("idle", nil)
	}
	return nil
}

func (u *updaterService) fetchNotes(version string) {
	for _, base := range []string{updaterMirrorFeed, updaterGithubFeed} {
		data, err := updaterFetch(base+"whatsnew.json", 10*time.Second)
		if err != nil {
			continue
		}
		var payload struct {
			Version string   `json:"version"`
			Notes   []string `json:"notes"`
		}
		if json.Unmarshal(data, &payload) != nil || payload.Version != version {
			continue
		}
		u.mu.Lock()
		u.notes = payload.Notes
		if u.state.Version == version {
			u.state.Notes = payload.Notes
			u.emitLocked()
		}
		u.mu.Unlock()
		return
	}
}

var errUpdaterStalled = errors.New("下载长时间没有进展（网络或镜像不稳定），请重试")

func (u *updaterService) download(m updaterManifest, primaryLabel, primaryBase string) {
	select {
	case <-u.stop:
		return
	default:
	}
	u.mu.Lock()
	if u.state.Phase != "available" && u.state.Phase != "downloading" {
		u.mu.Unlock()
		return
	}
	u.mu.Unlock()

	updatesDir := filepath.Join(u.dataDir, "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		u.downloadFailed(m, err.Error(), primaryBase)
		return
	}
	finalPath := filepath.Join(updatesDir, filepath.Base(m.Path))
	tmpPath := finalPath + ".part"

	type attempt struct {
		label string
		base  string
	}
	attempts := []attempt{{primaryLabel, primaryBase}}
	for _, a := range []attempt{{"mirror", updaterMirrorFeed}, {"github", updaterGithubFeed}} {
		if a.base != primaryBase {
			attempts = append(attempts, a)
		}
	}
	var lastErr error
	for _, a := range attempts {
		select {
		case <-u.stop:
			return
		default:
		}
		u.setPhase("downloading", func(s *updaterState) {
			s.Version = m.Version
			s.Source = a.label
			s.Error = ""
			s.Percent = 0
			s.BytesPerSecond = 0
			s.Transferred = 0
			s.Total = m.Size
			s.ManualURL = u.manualURLFor(m, primaryBase)
		})
		err := u.downloadAttempt(m, a.base+filepath.Base(m.Path), tmpPath)
		if err == nil {
			if err := verifyUpdaterFile(tmpPath, m); err != nil {
				_ = os.Remove(tmpPath)
				lastErr = err
				continue
			}
			_ = os.Remove(finalPath)
			if err := os.Rename(tmpPath, finalPath); err != nil {
				_ = os.Remove(tmpPath)
				lastErr = err
				continue
			}
			u.mu.Lock()
			u.downloadedPath = finalPath
			u.assetBase = a.base
			u.assetSource = a.label
			u.state.Phase = "downloaded"
			u.state.Version = m.Version
			u.state.Source = a.label
			u.state.Percent = 100
			u.state.BytesPerSecond = 0
			u.state.Transferred = m.Size
			u.state.Total = m.Size
			u.state.Error = ""
			u.state.ManualURL = ""
			u.emitLocked()
			u.mu.Unlock()
			return
		}
		_ = os.Remove(tmpPath)
		if errors.Is(err, context.Canceled) {
			select {
			case <-u.stop:
				return
			default:
				return
			}
		}
		lastErr = err
	}
	if lastErr != nil {
		u.downloadFailed(m, lastErr.Error(), primaryBase)
	}
}

func (u *updaterService) downloadFailed(m updaterManifest, msg, primaryBase string) {
	u.mu.Lock()
	u.downloadedPath = ""
	u.mu.Unlock()
	u.setPhase("error", func(s *updaterState) {
		s.Error = msg
		s.ManualURL = u.manualURLFor(m, primaryBase)
		s.Percent = 0
		s.BytesPerSecond = 0
	})
}

func (u *updaterService) downloadAttempt(m updaterManifest, url, tmpPath string) error {
	ctx, cancel := context.WithCancel(context.Background())
	u.mu.Lock()
	u.cancelDownload = cancel
	u.mu.Unlock()
	defer func() {
		cancel()
		u.mu.Lock()
		if u.cancelDownload != nil {
			u.cancelDownload = nil
		}
		u.mu.Unlock()
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Dox/"+appVersion)
	resp, err := updaterHTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return context.Canceled
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	total := m.Size
	if total <= 0 && resp.ContentLength > 0 {
		total = resp.ContentLength
	}
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	var stalled atomic.Bool
	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, lastProgress.Load())) > updaterStallTimeout {
					stalled.Store(true)
					runCancel()
					return
				}
			}
		}
	}()

	buf := make([]byte, 64*1024)
	var transferred int64
	started := time.Now()
	lastEmit := time.Time{}
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			transferred += int64(n)
			lastProgress.Store(time.Now().UnixNano())
			if time.Since(lastEmit) >= 100*time.Millisecond || transferred == total {
				lastEmit = time.Now()
				elapsed := time.Since(started).Seconds()
				var bps int64
				if elapsed > 0 {
					bps = int64(float64(transferred) / elapsed)
				}
				var pct float64
				if total > 0 {
					pct = float64(transferred) / float64(total) * 100
					if pct > 100 {
						pct = 100
					}
				}
				u.mu.Lock()
				if u.state.Phase == "downloading" {
					u.state.Percent = pct
					u.state.BytesPerSecond = bps
					u.state.Transferred = transferred
					if total > 0 {
						u.state.Total = total
					}
					u.emitLocked()
				}
				u.mu.Unlock()
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			if stalled.Load() {
				return errUpdaterStalled
			}
			if ctx.Err() != nil {
				return context.Canceled
			}
			return rerr
		}
	}
	if stalled.Load() {
		return errUpdaterStalled
	}
	if total > 0 && transferred != total {
		return fmt.Errorf("下载不完整：%d/%d 字节", transferred, total)
	}
	if err := f.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func verifyUpdaterFile(path string, m updaterManifest) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha512.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := base64.StdEncoding.EncodeToString(h.Sum(nil))
	if got != strings.TrimSpace(m.SHA512) {
		return errors.New("更新包校验失败（sha512 不匹配）")
	}
	if st, err := f.Stat(); err == nil && m.Size > 0 && st.Size() != m.Size {
		return errors.New("更新包校验失败（大小不符）")
	}
	return nil
}

func updaterCopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// Install stages a helper copy of this executable that replaces the running
// executable once the app exits. Caller is responsible for quitting afterwards
// when relaunch is true.
func (u *updaterService) Install(relaunch bool) error {
	u.mu.Lock()
	path := u.downloadedPath
	supported := u.state.Supported
	u.mu.Unlock()
	if !supported {
		return errors.New("当前构建不支持自动安装")
	}
	if path == "" {
		return errors.New("没有已下载的更新")
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("已下载的更新文件不存在: %w", err)
	}
	target, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	updatesDir := filepath.Join(u.dataDir, "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		return err
	}
	helperPath := filepath.Join(updatesDir, "dox-updater-helper.exe")
	if err := updaterCopyFile(target, helperPath); err != nil {
		return fmt.Errorf("准备更新助手失败: %w", err)
	}
	relaunchFlag := "0"
	if relaunch {
		relaunchFlag = "1"
	}
	cmd := exec.Command(helperPath, "--dox-apply-update", strconv.Itoa(os.Getpid()), target, path, relaunchFlag)
	procutil.HideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动更新助手失败: %w", err)
	}
	u.installing.Store(true)
	return nil
}

// handleUpdaterHelper implements the detached update helper mode used by a
// freshly copied executable after the main app exits.
func HandleUpdaterHelper(args []string) (bool, int) {
	if len(args) < 5 || args[1] != "--dox-apply-update" {
		return false, 0
	}
	pid, _ := strconv.Atoi(args[2])
	target := args[3]
	newExe := args[4]
	relaunch := len(args) > 5 && args[5] == "1"
	if target == "" || newExe == "" {
		return true, 1
	}
	if pid > 0 {
		waitForProcessExit(pid, 45*time.Second)
	}
	oldPath := target + ".old"
	_ = os.Remove(oldPath)
	deadline := time.Now().Add(20 * time.Second)
	var lastErr error
	for {
		if err := os.Rename(target, oldPath); err != nil {
			lastErr = err
		} else {
			lastErr = nil
			break
		}
		if time.Now().After(deadline) {
			return true, 1
		}
		time.Sleep(150 * time.Millisecond)
	}
	moved := false
	if err := os.Rename(newExe, target); err == nil {
		moved = true
		lastErr = nil
	} else if err := updaterCopyFile(newExe, target); err == nil {
		lastErr = nil
		_ = os.Remove(newExe)
	} else {
		lastErr = err
	}
	if lastErr != nil {
		_ = os.Rename(oldPath, target)
		return true, 1
	}
	_ = moved
	_ = os.Remove(oldPath)
	if relaunch {
		cmd := exec.Command(target)
		_ = cmd.Start()
	}
	return true, 0
}

func (b *DoxBridge) updaterGetState() (string, error) {
	return jsonString(b.up.Get())
}

func (b *DoxBridge) updaterCheck() (string, error) {
	_ = b.up.check(true)
	return "null", nil
}

func (b *DoxBridge) updaterQuitAndInstall() (string, error) {
	if b.up == nil {
		return "null", nil
	}
	if err := b.up.Install(true); err != nil {
		// No downloaded package (or manual-only build): open the download URL.
		if st := b.up.Get(); st.ManualURL != "" && b.app != nil {
			_ = b.app.Browser.OpenURL(st.ManualURL)
		}
		return "null", nil
	}
	go func() {
		time.Sleep(350 * time.Millisecond)
		if b.app != nil {
			b.app.Quit()
		} else {
			os.Exit(0)
		}
	}()
	return "null", nil
}

func (b *DoxBridge) bundleIntegrityCheck() (string, error) {
	if len(b.agentAMD64) == 0 || len(b.agentARM64) == 0 {
		msg := "随包携带的 dox-agent 缺失，远程助手功能可能不可用，请重新安装 Dox"
		return jsonString(msg)
	}
	return "null", nil
}

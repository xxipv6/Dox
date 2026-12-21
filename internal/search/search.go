// Package search implements Dox's project-wide text search with the engine
// fallback chain: agent fs_search → rg → grep → pure-Go local walker.
package search

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/xxipv6/Dox/internal/localenv"
	"github.com/xxipv6/Dox/internal/procutil"
	"github.com/xxipv6/Dox/internal/sshsvc"
)

const (
	maxPerFile    = 200
	maxTotal      = 2000
	previewMax    = 500
	timeoutMs     = 30_000
	batchSize     = 200
	batchInterval = 50 * time.Millisecond

	searchMinAgentVersion = "0.7.0"
	nodeMaxFileBytes      = 32 * 1024 * 1024
	nodeBudget            = 8 * time.Second
)

type Match struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Col  int    `json:"col"`
	Text string `json:"text"`
}

type StartParams struct {
	FsSessionID string `json:"fsSessionId"`
	Container   string `json:"containerName"`
	Root        string `json:"root"`
	Pattern     string `json:"pattern"`
	IsRegex     bool   `json:"isRegex"`
	IgnoreCase  bool   `json:"ignoreCase"`
}

type AgentBridge interface {
	AgentStatus(sessionID, container string) (installed bool, version string)
	AgentCall(sessionID, container, method string, params any) (json.RawMessage, error)
}

type Options struct {
	GetClient  func(sessionID string) *ssh.Client
	Agent      AgentBridge
	IsLocal    func(sessionID string) bool
	IsWsl      func(sessionID string) bool
	ToNative   func(sessionID, logical string) string
	FromNative func(sessionID, native string) string
	Emit       func(ev map[string]any)
	LocalExec  func(name string) string
}

type running struct {
	mu       sync.Mutex
	canceled bool
	stopped  bool
	cancelFn func()
	emitted  bool
	matches  int
	started  time.Time
	session  string
}

func (r *running) setCancel(fn func()) {
	r.mu.Lock()
	r.cancelFn = fn
	fire := r.canceled || r.stopped
	r.mu.Unlock()
	if fire && fn != nil {
		fn()
	}
}

func (r *running) cancel() {
	r.mu.Lock()
	r.canceled = true
	fn := r.cancelFn
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// stopEngine halts the running engine (e.g. result cap reached) without
// marking the search as user-canceled, so the done event reports truncated.
func (r *running) stopEngine() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	fn := r.cancelFn
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (r *running) isCanceled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.canceled
}

type Manager struct {
	opts Options

	mu     sync.Mutex
	runs   map[string]*running
	engine map[string]string
	rgPath map[string]string
}

func NewManager(opts Options) *Manager {
	return &Manager{opts: opts, runs: map[string]*running{}, engine: map[string]string{}, rgPath: map[string]string{}}
}

func (m *Manager) emit(ev map[string]any) {
	if m.opts.Emit != nil {
		m.opts.Emit(ev)
	}
}

func safePattern(p string) bool {
	return p != "" && !strings.ContainsAny(p, "\r\n\x00")
}

func truncatePreview(s string) string {
	r := []rune(s)
	if len(r) > previewMax {
		return string(r[:previewMax])
	}
	return s
}

func shellQuoteAll(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(parts, " ")
}

func (m *Manager) Start(p StartParams) (string, string, error) {
	if !safePattern(p.Pattern) {
		return "", "", errors.New("搜索词不合法（不能为空、不含换行）")
	}
	if p.Root == "" {
		return "", "", errors.New("搜索范围不能为空")
	}
	runID := uuid.NewString()
	slot := &running{started: time.Now(), session: p.FsSessionID}
	engine, err := m.pickEngine(p)
	if err != nil {
		return "", "", err
	}
	m.mu.Lock()
	m.runs[runID] = slot
	m.mu.Unlock()
	go m.drive(runID, slot, engine, p)
	return runID, engine, nil
}

func (m *Manager) Cancel(runID string) {
	m.mu.Lock()
	slot := m.runs[runID]
	m.mu.Unlock()
	if slot != nil {
		slot.cancel()
	}
}

func (m *Manager) CancelBySession(sessionID string) {
	m.mu.Lock()
	var slots []*running
	for _, s := range m.runs {
		if s.session == sessionID {
			slots = append(slots, s)
		}
	}
	m.mu.Unlock()
	for _, s := range slots {
		s.cancel()
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	var slots []*running
	for _, s := range m.runs {
		slots = append(slots, s)
	}
	m.mu.Unlock()
	for _, s := range slots {
		s.cancel()
	}
}

func (m *Manager) pickEngine(p StartParams) (string, error) {
	key := p.FsSessionID + "|" + p.Container
	m.mu.Lock()
	if e, ok := m.engine[key]; ok {
		m.mu.Unlock()
		return e, nil
	}
	m.mu.Unlock()
	e, err := m.detectEngine(p)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.engine[key] = e
	m.mu.Unlock()
	return e, nil
}

func (m *Manager) detectEngine(p StartParams) (string, error) {
	if p.Container != "" {
		if m.opts.Agent == nil {
			return "", errors.New("容器搜索需要容器助手（dox-agent）")
		}
		installed, version := m.opts.Agent.AgentStatus(p.FsSessionID, p.Container)
		if !installed {
			return "", fmt.Errorf("在容器里搜索需要容器助手（dox-agent），请在侧栏「远程助手」安装到容器 %s", p.Container)
		}
		if version != "" && !agentVersionAtLeast(version, searchMinAgentVersion) {
			return "", fmt.Errorf("容器内搜索需要容器助手 v%s（当前 v%s），请在侧栏「远程助手」升级", searchMinAgentVersion, version)
		}
		return "agent", nil
	}
	if m.opts.IsLocal != nil && m.opts.IsLocal(p.FsSessionID) {
		if m.opts.IsWsl != nil && m.opts.IsWsl(p.FsSessionID) {
			return "node", nil
		}
		if _, err := localenv.LookPath("rg"); err == nil {
			return "rg", nil
		}
		if runtime.GOOS != "windows" {
			if _, err := localenv.LookPath("grep"); err == nil {
				return "grep", nil
			}
		}
		return "node", nil
	}
	if m.opts.Agent != nil {
		installed, version := m.opts.Agent.AgentStatus(p.FsSessionID, "")
		if installed && (version == "" || agentVersionAtLeast(version, searchMinAgentVersion)) {
			return "agent", nil
		}
	}
	client := m.opts.GetClient(p.FsSessionID)
	if client == nil {
		return "", errors.New("连接已断开")
	}
	if _, err := sshsvc.RunCapture(client, "command -v rg", 5*time.Second, 1<<20); err == nil {
		return "rg", nil
	}
	return "grep", nil
}

var agentVersionRe = regexp.MustCompile(`^v?(\d+)\.(\d+)(?:\.(\d+))?`)

func parseAgentVersion(v string) ([3]int, bool) {
	m := agentVersionRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return [3]int{}, false
	}
	var out [3]int
	for i := 0; i < 3; i++ {
		if i+1 < len(m) && m[i+1] != "" {
			n, err := strconv.Atoi(m[i+1])
			if err != nil {
				return [3]int{}, false
			}
			out[i] = n
		}
	}
	return out, true
}

func agentVersionAtLeast(v, min string) bool {
	a, okA := parseAgentVersion(v)
	b, okB := parseAgentVersion(min)
	if !okA || !okB {
		return false
	}
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

func (m *Manager) drive(runID string, slot *running, engine string, p StartParams) {
	defer func() {
		m.mu.Lock()
		delete(m.runs, runID)
		m.mu.Unlock()
	}()
	var batch []Match
	var batchMu sync.Mutex
	var timer *time.Timer
	flush := func() {
		batchMu.Lock()
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		if len(batch) == 0 {
			batchMu.Unlock()
			return
		}
		out := batch
		batch = nil
		batchMu.Unlock()
		slot.mu.Lock()
		slot.emitted = true
		slot.matches += len(out)
		slot.mu.Unlock()
		m.emit(map[string]any{"runId": runID, "type": "match", "matches": out})
	}
	var pushMu sync.Mutex
	truncated := false
	truncatedFlag := false
	pushMatches := func(ms []Match) {
		pushMu.Lock()
		defer pushMu.Unlock()
		slot.mu.Lock()
		room := maxTotal - slot.matches
		slot.mu.Unlock()
		batchMu.Lock()
		room -= len(batch)
		if room <= 0 {
			batchMu.Unlock()
			truncatedFlag = true
			slot.stopEngine()
			return
		}
		if len(ms) > room {
			ms = ms[:room]
			truncatedFlag = true
			slot.stopEngine()
		}
		batch = append(batch, ms...)
		if len(batch) >= batchSize {
			batchMu.Unlock()
			flush()
		} else {
			if timer == nil {
				timer = time.AfterFunc(batchInterval, flush)
			}
			batchMu.Unlock()
		}
		if len(ms) == 0 {
			truncatedFlag = true
		}
	}

	filesSearched := 0
	engineUsed := engine
	var runErr error
	switch engine {
	case "agent":
		filesSearched, truncated, runErr = m.runAgent(slot, p, pushMatches)
	case "rg", "grep":
		filesSearched, truncated, engineUsed, runErr = m.runCommand(slot, engine, p, pushMatches)
	case "node":
		filesSearched, truncated, runErr = m.runNode(slot, p, pushMatches)
	}
	flush()
	if truncatedFlag || func() bool {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		return slot.matches >= maxTotal
	}() {
		truncated = true
	}
	slot.mu.Lock()
	canceled := slot.canceled
	matchCount := slot.matches
	elapsed := time.Since(slot.started).Milliseconds()
	slot.mu.Unlock()
	if runErr != nil && matchCount == 0 && !canceled {
		m.emit(map[string]any{"runId": runID, "type": "error", "message": runErr.Error(), "engine": engineUsed})
		return
	}
	if runErr != nil {
		truncated = true
	}
	m.emit(map[string]any{
		"runId": runID, "type": "done", "engine": engineUsed, "matchCount": matchCount,
		"filesSearched": filesSearched, "elapsedMs": elapsed, "truncated": truncated, "canceled": canceled,
	})
}

func (m *Manager) runAgent(slot *running, p StartParams, push func([]Match)) (int, bool, error) {
	if m.opts.Agent == nil {
		return 0, false, errors.New("容器搜索需要容器助手")
	}
	raw, err := m.opts.Agent.AgentCall(p.FsSessionID, p.Container, "fs_search", map[string]any{
		"dir": p.Root, "pattern": p.Pattern, "is_regex": p.IsRegex, "ignore_case": p.IgnoreCase,
		"max_results": maxTotal, "max_elapsed_ms": 8000,
	})
	if err != nil {
		return 0, false, err
	}
	if slot.isCanceled() {
		return 0, true, nil
	}
	var res struct {
		Matches       []Match `json:"matches"`
		Truncated     bool    `json:"truncated"`
		FilesSearched int     `json:"files_searched"`
		ElapsedMs     int64   `json:"elapsed_ms"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, false, err
	}
	for i := 0; i < len(res.Matches); i += batchSize {
		end := i + batchSize
		if end > len(res.Matches) {
			end = len(res.Matches)
		}
		push(res.Matches[i:end])
		if slot.isCanceled() {
			break
		}
	}
	return res.FilesSearched, res.Truncated, nil
}

func rgArgs(p StartParams) []string {
	args := []string{"--json", "--max-count", fmt.Sprint(maxPerFile), "--max-filesize", "2M"}
	for _, d := range []string{".git", ".hg", ".svn", "node_modules"} {
		args = append(args, "-g", "!"+d)
	}
	if p.IgnoreCase {
		args = append(args, "-i")
	}
	if !p.IsRegex {
		args = append(args, "-F")
	}
	args = append(args, "--", p.Pattern, p.Root)
	return args
}

func grepArgs(p StartParams, nul bool) []string {
	args := []string{"-rnI", "-m", fmt.Sprint(maxPerFile)}
	if nul {
		args = append(args, "--null")
	}
	if p.IgnoreCase {
		args = append(args, "-i")
	}
	if !p.IsRegex {
		args = append(args, "-F")
	}
	for _, d := range []string{".git", ".hg", ".svn", "node_modules"} {
		args = append(args, "--exclude-dir="+d)
	}
	args = append(args, "-e", p.Pattern, p.Root)
	return args
}

func (m *Manager) runCommand(slot *running, engine string, p StartParams, push func([]Match)) (int, bool, string, error) {
	res, err := m.runCommandOnce(slot, engine, p, push, true)
	if err == nil {
		return res.files, res.truncated, engine, nil
	}
	msg := err.Error()
	if slot.isCanceled() {
		return res.files, true, engine, nil
	}
	if engine == "rg" && (strings.Contains(msg, "127") || strings.Contains(strings.ToLower(msg), "not found")) {
		m.mu.Lock()
		delete(m.engine, p.FsSessionID+"|"+p.Container)
		m.mu.Unlock()
		r2, err2 := m.runCommandOnce(slot, "grep", p, push, true)
		if err2 == nil {
			return r2.files, r2.truncated, "grep", nil
		}
		r3, err3 := m.runCommandOnce(slot, "grep", p, push, false)
		return r3.files, r3.truncated, "grep", err3
	}
	// BusyBox grep may reject --null / --exclude-dir: retry without --null once.
	slot.mu.Lock()
	hadMatches := slot.matches > 0
	slot.mu.Unlock()
	if engine == "grep" && !hadMatches {
		r2, err2 := m.runCommandOnce(slot, "grep", p, push, false)
		if err2 == nil {
			return r2.files, r2.truncated, "grep", nil
		}
		return r2.files, r2.truncated, "grep", err2
	}
	return res.files, true, engine, err
}

type cmdResult struct {
	files     int
	truncated bool
}

func (m *Manager) runCommandOnce(slot *running, engine string, p StartParams, push func([]Match), nul bool) (cmdResult, error) {
	var argv []string
	if engine == "rg" {
		argv = append([]string{"rg"}, rgArgs(p)...)
	} else {
		argv = append([]string{"grep"}, grepArgs(p, nul)...)
	}
	var files = map[string]bool{}
	var filesMu sync.Mutex
	lineCh := make(chan string, 128)
	parseDone := make(chan struct{})
	go func() {
		defer close(parseDone)
		for line := range lineCh {
			var match *Match
			if engine == "rg" {
				match = parseRgLine(line)
			} else {
				match = parseGrepLine(line, nul)
			}
			if match == nil {
				continue
			}
			filesMu.Lock()
			files[match.Path] = true
			filesMu.Unlock()
			push([]Match{*match})
		}
	}()
	code, canceled, stderr, err := m.execStream(slot, p.FsSessionID, argv, lineCh)
	close(lineCh)
	<-parseDone
	filesMu.Lock()
	n := len(files)
	filesMu.Unlock()
	if canceled || slot.isCanceled() {
		return cmdResult{files: n, truncated: true}, nil
	}
	if err != nil && code == 0 {
		return cmdResult{files: n}, err
	}
	if code == 127 {
		return cmdResult{files: n}, fmt.Errorf("%s 不存在（退出码 127）", engine)
	}
	if code > 1 {
		if engine == "grep" && nul {
			slot.mu.Lock()
			mc := slot.matches
			slot.mu.Unlock()
			if mc == 0 {
				return cmdResult{files: n}, errors.New("grep: flags unsupported (busybox?)")
			}
		}
		slot.mu.Lock()
		mc := slot.matches
		slot.mu.Unlock()
		if mc > 0 {
			return cmdResult{files: n, truncated: true}, nil
		}
		first := strings.TrimSpace(strings.SplitN(stderr, "\n", 2)[0])
		if first == "" {
			first = fmt.Sprintf("%s 出错（退出码 %d）", engine, code)
		}
		return cmdResult{files: n}, errors.New(first)
	}
	return cmdResult{files: n}, nil
}

// execStream runs argv on the target (local or SSH) with line streaming and cancellation.
func (m *Manager) execStream(slot *running, sessionID string, argv []string, lines chan<- string) (int, bool, string, error) {
	var out io.Reader
	var errOut io.Reader
	var wait func() error
	var kill func()
	var stderrBuf bytes.Buffer
	var stderrMu sync.Mutex

	isLocal := m.opts.IsLocal != nil && m.opts.IsLocal(sessionID)
	if isLocal {
		if p, err := localenv.LookPath(argv[0]); err == nil {
			argv = append([]string{p}, argv[1:]...)
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		procutil.HideWindow(cmd)
		o, err := cmd.StdoutPipe()
		if err != nil {
			return 0, false, "", err
		}
		e, err := cmd.StderrPipe()
		if err != nil {
			return 0, false, "", err
		}
		if err := cmd.Start(); err != nil {
			return 0, false, "", err
		}
		out, errOut = o, e
		wait = cmd.Wait
		kill = func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
	} else {
		client := m.opts.GetClient(sessionID)
		if client == nil {
			return 0, false, "", errors.New("连接已断开")
		}
		sess, err := client.NewSession()
		if err != nil {
			return 0, false, "", err
		}
		o, err := sess.StdoutPipe()
		if err != nil {
			sess.Close()
			return 0, false, "", err
		}
		e, err := sess.StderrPipe()
		if err != nil {
			sess.Close()
			return 0, false, "", err
		}
		if argv[0] == "rg" {
			if cached := m.cachedRg(sessionID); cached != "" {
				argv = append([]string{cached}, argv[1:]...)
			}
		}
		if err := sess.Start(shellQuoteAll(argv)); err != nil {
			sess.Close()
			return 0, false, "", err
		}
		out, errOut = o, e
		wait = sess.Wait
		kill = func() { _ = sess.Close() }
	}
	slot.setCancel(kill)
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeoutMs*time.Millisecond, func() {
		timedOut.Store(true)
		kill()
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		scanLines(out, func(l string) { lines <- l })
	}()
	go func() {
		defer wg.Done()
		scanLines(errOut, func(l string) {
			stderrMu.Lock()
			if stderrBuf.Len() < 64*1024 {
				stderrBuf.WriteString(l)
				stderrBuf.WriteByte('\n')
			}
			stderrMu.Unlock()
		})
	}()
	werr := wait()
	timer.Stop()
	wg.Wait()
	stderrMu.Lock()
	stderr := stderrBuf.String()
	stderrMu.Unlock()
	code := 0
	if werr != nil {
		var ee *exec.ExitError
		if errors.As(werr, &ee) {
			code = ee.ExitCode()
		} else if isLocal {
			if exitErr, ok := werr.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			} else if _, ok := werr.(*ssh.ExitError); ok {
				var ee2 *ssh.ExitError
				if errors.As(werr, &ee2) {
					code = ee2.ExitStatus()
				}
			} else {
				return 0, slot.isCanceled(), stderr, werr
			}
		} else {
			var ee2 *ssh.ExitError
			if errors.As(werr, &ee2) {
				code = ee2.ExitStatus()
			} else if !slot.isCanceled() {
				return 0, false, stderr, werr
			}
		}
	}
	if slot.isCanceled() {
		return code, true, stderr, nil
	}
	if timedOut.Load() {
		// Timeout is an error, not a user cancel: zero hits emits error; partial
		// hits end with truncated=true, canceled=false.
		return code, false, stderr, errors.New("搜索超时（30 秒），已停止")
	}
	return code, false, stderr, nil
}

func (m *Manager) cachedRg(sessionID string) string {
	m.mu.Lock()
	p := m.rgPath[sessionID]
	m.mu.Unlock()
	if p != "" {
		return p
	}
	client := m.opts.GetClient(sessionID)
	if client == nil {
		return ""
	}
	res, err := sshsvc.RunCapture(client, "command -v rg", 5*time.Second, 1<<20)
	if err != nil {
		return ""
	}
	p = strings.TrimSpace(strings.SplitN(res.Stdout, "\n", 2)[0])
	if p != "" {
		m.mu.Lock()
		m.rgPath[sessionID] = p
		m.mu.Unlock()
	}
	return p
}

func scanLines(r io.Reader, onLine func(string)) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			onLine(line)
		}
		if err != nil {
			return
		}
	}
}

func parseRgLine(line string) *Match {
	if !strings.HasPrefix(line, "{") {
		return nil
	}
	var msg struct {
		Type string `json:"type"`
		Data *struct {
			Path *struct {
				Text  *string `json:"text"`
				Bytes *string `json:"bytes"`
			} `json:"path"`
			Lines *struct {
				Text  *string `json:"text"`
				Bytes *string `json:"bytes"`
			} `json:"lines"`
			LineNumer  int `json:"line_number"`
			Submatches []struct {
				Start int `json:"start"`
			} `json:"submatches"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil || msg.Type != "match" || msg.Data == nil {
		return nil
	}
	decode := func(f *struct {
		Text  *string `json:"text"`
		Bytes *string `json:"bytes"`
	}) string {
		if f == nil {
			return ""
		}
		if f.Text != nil {
			return *f.Text
		}
		if f.Bytes != nil {
			b, _ := base64.StdEncoding.DecodeString(*f.Bytes)
			if utf8.Valid(b) {
				return string(b)
			}
			return strings.ToValidUTF8(string(b), "�")
		}
		return ""
	}
	path := decode(msg.Data.Path)
	if path == "" {
		return nil
	}
	col := 0
	if len(msg.Data.Submatches) > 0 {
		col = msg.Data.Submatches[0].Start
	}
	text := strings.TrimSuffix(decode(msg.Data.Lines), "\n")
	return &Match{Path: path, Line: msg.Data.LineNumer, Col: col, Text: truncatePreview(text)}
}

func parseGrepLine(line string, nul bool) *Match {
	if nul {
		z := strings.IndexByte(line, 0)
		if z <= 0 {
			return nil
		}
		path := line[:z]
		rest := line[z+1:]
		c := strings.IndexByte(rest, ':')
		if c <= 0 {
			return nil
		}
		var ln int
		if _, err := fmt.Sscanf(rest[:c], "%d", &ln); err != nil || ln <= 0 {
			return nil
		}
		return &Match{Path: path, Line: ln, Col: 0, Text: truncatePreview(rest[c+1:])}
	}
	re := regexp.MustCompile(`^(.*?):(\d+):(.*)$`)
	mm := re.FindStringSubmatch(line)
	if mm == nil {
		return nil
	}
	var ln int
	_, _ = fmt.Sscanf(mm[2], "%d", &ln)
	return &Match{Path: mm[1], Line: ln, Col: 0, Text: truncatePreview(mm[3])}
}

// --- pure-Go local walker ---

func (m *Manager) runNode(slot *running, p StartParams, push func([]Match)) (int, bool, error) {
	var matcher func(string) int
	if p.IsRegex {
		expr := p.Pattern
		if p.IgnoreCase {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return 0, false, fmt.Errorf("正则无效：%v", err)
		}
		matcher = func(line string) int {
			loc := re.FindStringIndex(line)
			if loc == nil {
				return -1
			}
			return loc[0]
		}
	} else {
		needle := p.Pattern
		if p.IgnoreCase {
			needle = strings.ToLower(needle)
		}
		matcher = func(line string) int {
			if p.IgnoreCase {
				return strings.Index(strings.ToLower(line), needle)
			}
			return strings.Index(line, needle)
		}
	}
	root := p.Root
	isWsl := m.opts.IsWsl != nil && m.opts.IsWsl(p.FsSessionID)
	if isWsl && m.opts.ToNative != nil {
		root = m.opts.ToNative(p.FsSessionID, root)
	}
	excluded := map[string]bool{".git": true, ".hg": true, ".svn": true, "node_modules": true}
	started := time.Now()
	budgetHit := false
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return nil
		}
		if slot.isCanceled() {
			return filepath.SkipAll
		}
		if time.Since(started) > nodeBudget {
			budgetHit = true
			return filepath.SkipAll
		}
		if d.IsDir() {
			if path != root && excluded[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Size() > nodeMaxFileBytes {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return 0, false, err
	}
	sort.Strings(files)
	filesSearched := 0
	truncated := budgetHit
	var total int
	for _, f := range files {
		if slot.isCanceled() {
			truncated = true
			break
		}
		if time.Since(started) > nodeBudget {
			truncated = true
			break
		}
		if total >= maxTotal {
			truncated = true
			break
		}
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		head := make([]byte, 512)
		n, herr := io.ReadFull(fh, head)
		if herr != nil && !errors.Is(herr, io.EOF) && !errors.Is(herr, io.ErrUnexpectedEOF) {
			_ = fh.Close()
			continue
		}
		if bytes.IndexByte(head[:n], 0) >= 0 {
			_ = fh.Close()
			continue
		}
		rest, rerr := io.ReadAll(io.LimitReader(fh, nodeMaxFileBytes-int64(n)+1))
		_ = fh.Close()
		if rerr != nil {
			continue
		}
		data := make([]byte, 0, n+len(rest))
		data = append(data, head[:n]...)
		data = append(data, rest...)
		if bytes.IndexByte(data[n:], 0) >= 0 {
			continue
		}
		filesSearched++
		perFile := 0
		logicalPath := f
		if isWsl && m.opts.FromNative != nil {
			logicalPath = m.opts.FromNative(p.FsSessionID, f)
		}
		lines := strings.Split(string(data), "\n")
		var matches []Match
		for i, line := range lines {
			line = strings.TrimSuffix(line, "\r")
			col := matcher(line)
			if col < 0 {
				continue
			}
			matches = append(matches, Match{Path: logicalPath, Line: i + 1, Col: col, Text: truncatePreview(line)})
			perFile++
			if perFile >= maxPerFile {
				break
			}
		}
		if len(matches) > 0 {
			room := maxTotal - total
			if len(matches) > room {
				matches = matches[:room]
				truncated = true
			}
			total += len(matches)
			push(matches)
			// let the event loop flush between files
			time.Sleep(time.Millisecond)
		}
	}
	return filesSearched, truncated, nil
}

var _ = strings.ToLower

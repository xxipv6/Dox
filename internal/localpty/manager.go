package localpty

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aymanbagabas/go-pty"
	"github.com/google/uuid"
)

// LocalIDPrefix matches src/shared/sessionId.ts.
const LocalIDPrefix = "local-"

// EmitFunc receives runtime events ("ssh:data", "ssh:status").
type EmitFunc func(channel string, args ...any)

// Manager owns local pty sessions.
type Manager struct {
	detector *Detector
	emit     EmitFunc

	mu       sync.Mutex
	sessions map[string]*session
	closed   bool
}

type session struct {
	id        string
	p         pty.Pty
	cmd       *pty.Cmd
	batcher   *batcher
	closeOnce sync.Once
	wslDistro string
}

// NewManager creates a manager. emit may be nil (tests).
func NewManager(emit EmitFunc) *Manager {
	return NewManagerWithScripts(emit, Scripts{})
}

// NewManagerWithScripts creates a manager that injects shell integration scripts when provided.
func NewManagerWithScripts(emit EmitFunc, scripts Scripts) *Manager {
	return &Manager{detector: NewDetectorWithScripts(scripts), emit: emit, sessions: map[string]*session{}}
}

// ListShells returns detected shells; forceRefresh re-probes WSL.
func (m *Manager) ListShells(forceRefresh bool) []ShellInfo {
	return m.detector.List(forceRefresh)
}

// ActiveSessions returns the ids of live local sessions.
func (m *Manager) ActiveSessions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		out = append(out, id)
	}
	return out
}

// WSLDistro returns the WSL distro for a session id, if any.
func (m *Manager) WSLDistro(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[id]; s != nil {
		return s.wslDistro
	}
	return ""
}

// Connect spawns a local shell and returns its session id ("local-<uuid>").
func (m *Manager) Connect(cols, rows int, shellID, cwd string) (string, error) {
	if cols <= 0 {
		cols = 100
	}
	if rows <= 0 {
		rows = 30
	}
	spec, err := m.detector.resolve(shellID)
	if err != nil {
		return "", err
	}

	args := append([]string(nil), spec.args...)
	var spawnDir string
	if spec.wslDistro != "" {
		linuxCwd := "~"
		if cwd != "" {
			if normalized, err := normalizeWslPosixPath(cwd); err == nil {
				linuxCwd = normalized
			}
		}
		args = append(args, "--cd", linuxCwd)
		if home, err := os.UserHomeDir(); err == nil {
			spawnDir = home
		}
	} else if cwd != "" {
		if st, err := os.Stat(cwd); err == nil && st.IsDir() {
			spawnDir = cwd
		}
	}
	if spawnDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			spawnDir = home
		}
	}

	p, err := pty.New()
	if err != nil {
		return "", fmt.Errorf("pty.New: %w", err)
	}
	if err := p.Resize(cols, rows); err != nil {
		_ = p.Close()
		return "", fmt.Errorf("resize: %w", err)
	}
	cmd := p.Command(spec.command, args...)
	cmd.Env = buildEnv(spec.env)
	if spawnDir != "" {
		cmd.Dir = spawnDir
	}
	if err := cmd.Start(); err != nil {
		_ = p.Close()
		return "", fmt.Errorf("启动 %s 失败: %w", spec.command, err)
	}

	id := LocalIDPrefix + uuid.NewString()
	s := &session{id: id, p: p, cmd: cmd, wslDistro: spec.wslDistro}
	s.batcher = newBatcher(func(data []byte) {
		m.event("ssh:data", id, base64.StdEncoding.EncodeToString(data))
	})

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = cmd.Process.Kill()
		go func() { _ = cmd.Wait() }()
		s.closeOnce.Do(func() { _ = p.Close() })
		return "", fmt.Errorf("本地终端管理器已关闭")
	}
	m.sessions[id] = s
	m.mu.Unlock()

	m.event("ssh:status", map[string]any{"id": id, "status": "connected"})

	go s.readLoop()
	go s.waitLoop(m, id)
	return id, nil
}

func (s *session) readLoop() {
	buf := make([]byte, flushBytes)
	for {
		n, err := s.p.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			s.batcher.push(chunk)
		}
		if err != nil {
			if err != io.EOF {
				// ConPTY returns a windows error on close; ignored as session is ending.
			}
			return
		}
	}
}

func (s *session) waitLoop(m *Manager, id string) {
	waitErr := s.cmd.Wait()
	s.batcher.flush()
	s.batcher.dispose()

	m.mu.Lock()
	if m.sessions[id] == s {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	s.closeOnce.Do(func() { _ = s.p.Close() })

	code := 0
	if s.cmd.ProcessState != nil {
		code = s.cmd.ProcessState.ExitCode()
	} else if waitErr != nil {
		code = 1
	}
	m.event("ssh:status", map[string]any{
		"id":     id,
		"status": "closed",
		"error":  fmt.Sprintf("进程退出（code %d）", code),
	})
}

// Write sends input bytes to a live local session. Unknown ids are ignored like Electron.
func (m *Manager) Write(id string, data []byte) {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil || len(data) == 0 {
		return
	}
	text := string(data)
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "�")
	}
	_, _ = s.p.Write([]byte(text))
}

// Resize changes the pty window size; unknown ids and exited processes are ignored.
func (m *Manager) Resize(id string, cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return
	}
	_ = s.p.Resize(cols, rows)
}

// Close kills one local session; the wait goroutine emits the closed status.
func (m *Manager) Close(id string) {
	m.mu.Lock()
	s := m.sessions[id]
	if s != nil {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if s == nil {
		return
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
}

// CloseAll kills every local session and prevents new ones from starting.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.Close(id)
	}
}

// Reset kills every active local session but keeps the manager usable. Used
// when the renderer page reloads and its old PTYs have no owner anymore.
func (m *Manager) Reset() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.Close(id)
	}
}

func (m *Manager) event(channel string, args ...any) {
	if m.emit != nil {
		m.emit(channel, args...)
	}
}

// normalizeWslPosixPath mirrors LocalPathResolver.normalizeWslPosixPath.
func normalizeWslPosixPath(logicalPath string) (string, error) {
	if !strings.HasPrefix(logicalPath, "/") ||
		strings.ContainsRune(logicalPath, 0) ||
		strings.ContainsRune(logicalPath, '\\') ||
		isDriveLetterPath(logicalPath) {
		return "", fmt.Errorf("不是有效的 WSL POSIX 绝对路径：%q", logicalPath)
	}
	return path.Clean(logicalPath), nil
}

func isDriveLetterPath(p string) bool {
	return len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':'
}

// buildEnv merges os.Environ, the current login-shell environment (Unix) and
// shell-specific overrides. Names are matched case-insensitively so Windows
// never receives duplicate Path/PATH entries.
func buildEnv(extra map[string]string) []string {
	base := mergeEnv(os.Environ(), loginShellEnv())
	// GUI launches (Finder/Dock on macOS) have no TERM, and loginShellEnv may
	// not supply one either. Without it zsh-based sessions print
	// "TERM environment variable not set". Add the default whenever the merged
	// env lacks a non-empty TERM, even when extra already has entries (ZDOTDIR).
	if !hasNonEmptyEnv(base, "TERM") {
		base = mergeEnv(base, map[string]string{"TERM": "xterm-256color"})
	}
	if len(extra) == 0 {
		return base
	}
	return mergeEnv(base, extra)
}

func hasNonEmptyEnv(env []string, name string) bool {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, name) && v != "" {
			return true
		}
	}
	return false
}

func mergeEnv(base []string, overlay map[string]string) []string {
	if len(overlay) == 0 {
		return base
	}
	drop := make(map[string]bool, len(overlay))
	for k := range overlay {
		drop[strings.ToLower(k)] = true
	}
	out := make([]string, 0, len(base)+len(overlay))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && drop[strings.ToLower(k)] {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overlay))
	for k := range overlay {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overlay[k])
	}
	return out
}

// ensure filepath is referenced on all platforms for future path helpers
var _ = filepath.Join

// Package sshsvc implements Dox SSH sessions on golang.org/x/crypto/ssh + pkg/sftp.
// It mirrors SessionManager.ts: stable session ids, jump chains up to 3 hops,
// host-key confirmation via ssh:hostKeyVerify, keepalive, auto reconnect with backoff,
// interactive shells, exec capture and SFTP channels.
package sshsvc

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	maxJumpDepth       = 3
	hostKeyTimeout     = 120 * time.Second
	shellTimeout       = 30 * time.Second
	reconnectBaseMs    = 1000
	reconnectMaxMs     = 30000
	keepaliveInterval  = 10 * time.Second
	keepaliveMaxMisses = 3
	dialTimeout        = 60 * time.Second
)

// Config is a resolved SSH connection (credentials are in-memory only).
type Config struct {
	Host           string
	Port           int
	Username       string
	AuthType       string // "password" | "key"
	Password       string
	PrivateKeyPath string
	Passphrase     string
	JumpHostID     string
}

// Resolver resolves a saved session id to its decrypted Config.
type Resolver func(savedSessionID string) (Config, error)

// EmitFunc publishes renderer events ("ssh:data", "ssh:status", "ssh:hostKeyVerify").
type EmitFunc func(channel string, args ...any)

// KnownHosts mirrors store's fingerprint persistence (raw base64 sha256, no SHA256: prefix).
type KnownHosts interface {
	GetHostFingerprint(host string, port int) (string, bool, error)
	SetHostFingerprint(host string, port int, fingerprint string) error
}

// Manager owns all SSH sessions.
type Manager struct {
	emit       EmitFunc
	resolve    Resolver
	knownHosts KnownHosts

	mu             sync.Mutex
	sessions       map[string]*session
	pendingVerify  map[string]chan string
	pendingCancels map[string]context.CancelFunc
	containers     map[string]*containerSess

	onClosed    func(id string)
	onConnected func(id string)
}

// SetLifecycleHooks registers callbacks fired when a session's transport goes
// away or is re-established (used by the port forward / container tunnel managers).
func (m *Manager) SetLifecycleHooks(onClosed, onConnected func(id string)) {
	m.mu.Lock()
	m.onClosed = onClosed
	m.onConnected = onConnected
	m.mu.Unlock()
}

func (m *Manager) fireClosed(id string) {
	m.mu.Lock()
	fn := m.onClosed
	m.mu.Unlock()
	if fn != nil {
		fn(id)
	}
}

func (m *Manager) fireConnected(id string) {
	m.mu.Lock()
	fn := m.onConnected
	m.mu.Unlock()
	if fn != nil {
		fn(id)
	}
}

type session struct {
	id        string
	client    *ssh.Client
	jumps     []*ssh.Client
	shell     *ssh.Session
	stdin     io.WriteCloser
	transport bool
	orphaned  bool
	savedID   string
	config    *Config
	termCols  int
	termRows  int
	disposed  bool
	stopped   bool
	attempt   int
	timer     *time.Timer
	lastError string
	sftp      *sftp.Client
	gen       int
	closedGen int
	ka        *keepaliveHandle
}

type keepaliveHandle struct {
	stop chan struct{}
	once sync.Once
}

// NewManager creates an SSH session manager.
func NewManager(emit EmitFunc, resolve Resolver, knownHosts KnownHosts) *Manager {
	return &Manager{
		emit:           emit,
		resolve:        resolve,
		knownHosts:     knownHosts,
		sessions:       map[string]*session{},
		pendingVerify:  map[string]chan string{},
		pendingCancels: map[string]context.CancelFunc{},
		containers:     map[string]*containerSess{},
	}
}

// FatalError marks local configuration errors that must not be retried.
type FatalError struct{ msg string }

func (e *FatalError) Error() string { return e.msg }

func fatal(msg string) error { return &FatalError{msg: msg} }

// TrackConnect registers a cancellable connection attempt and returns an untrack func.
func (m *Manager) trackConnect(cancel context.CancelFunc) (string, func()) {
	id := uuid.NewString()
	m.mu.Lock()
	m.pendingCancels[id] = cancel
	m.mu.Unlock()
	return id, func() {
		m.mu.Lock()
		delete(m.pendingCancels, id)
		m.mu.Unlock()
	}
}

// CancelConnects aborts all in-flight connection attempts (connectCancel).
func (m *Manager) CancelConnects() int {
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.pendingCancels))
	for _, c := range m.pendingCancels {
		cancels = append(cancels, c)
	}
	m.pendingCancels = map[string]context.CancelFunc{}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	return len(cancels)
}

// ConnectSaved resolves a saved session and opens a shell.
func (m *Manager) ConnectSaved(savedSessionID string, cols, rows int) (string, error) {
	if m.resolve == nil {
		return "", errors.New("当前环境无法解析已保存的会话")
	}
	cfg, err := m.resolve(savedSessionID)
	if err != nil {
		return "", err
	}
	return m.ConnectWithConfig(cfg, cols, rows, savedSessionID)
}

// ConnectSavedTransport opens a background transport (no shell) for a saved session.
func (m *Manager) ConnectSavedTransport(savedSessionID string) (string, error) {
	if m.resolve == nil {
		return "", errors.New("当前环境无法解析已保存的会话")
	}
	cfg, err := m.resolve(savedSessionID)
	if err != nil {
		return "", err
	}
	return m.ConnectTransport(cfg, savedSessionID)
}

// Connect opens an interactive shell using an explicit config.
func (m *Manager) Connect(cfg Config, cols, rows int) (string, error) {
	return m.ConnectWithConfig(cfg, cols, rows, "")
}

func normaliseTerm(cols, rows int) (int, int) {
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	return cols, rows
}

// ConnectWithConfig connects and opens a shell. savedSessionID is non-empty for saved sessions.
func (m *Manager) ConnectWithConfig(cfg Config, cols, rows int, savedSessionID string) (string, error) {
	cols, rows = normaliseTerm(cols, rows)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, untrack := m.trackConnect(cancel)
	defer untrack()

	client, jumps, shell, stdin, stdout, stderr, err := m.openShell(ctx, cfg, cols, rows)
	if err != nil {
		closeClients(jumps, client)
		return "", err
	}
	id := uuid.NewString()
	s := &session{
		id: id, client: client, jumps: jumps, shell: shell, stdin: stdin,
		savedID: savedSessionID, termCols: cols, termRows: rows,
	}
	if savedSessionID == "" {
		c := cfg
		s.config = &c
	}
	m.mu.Lock()
	s.gen = 1
	m.sessions[id] = s
	m.mu.Unlock()
	m.wireShell(s, client, shell, stdout, stderr, 1)
	m.emitStatus(MapStatus{ID: id, Status: "connected"})
	go m.prewarmSFTP(id)
	return id, nil
}

// ConnectTransport opens a background connection without a shell.
func (m *Manager) ConnectTransport(cfg Config, savedSessionID string) (string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, untrack := m.trackConnect(cancel)
	defer untrack()

	client, jumps, err := m.openClient(ctx, cfg)
	if err != nil {
		closeClients(jumps, client)
		return "", err
	}
	id := uuid.NewString()
	s := &session{
		id: id, client: client, jumps: jumps, transport: true,
		savedID: savedSessionID, termCols: 80, termRows: 24,
	}
	if savedSessionID == "" {
		c := cfg
		s.config = &c
	}
	m.mu.Lock()
	s.gen = 1
	m.sessions[id] = s
	m.mu.Unlock()
	m.wireTransport(s, client, 1)
	m.emitStatus(MapStatus{ID: id, Status: "connected"})
	go m.prewarmSFTP(id)
	return id, nil
}

func closeClients(jumps []*ssh.Client, client *ssh.Client) {
	if client != nil {
		_ = client.Close()
	}
	for _, j := range jumps {
		if j != nil {
			_ = j.Close()
		}
	}
}

// MapStatus is the JSON shape of SessionStatusEvent.
type MapStatus struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	Attempt     int    `json:"attempt,omitempty"`
	DelayMs     int    `json:"delayMs,omitempty"`
	Reconnected bool   `json:"reconnected,omitempty"`
}

func (m *Manager) emitStatus(st MapStatus) {
	if m.emit != nil {
		m.emit("ssh:status", st)
	}
}

// Write sends terminal input to the remote shell.
func (m *Manager) Write(id string, data []byte) {
	// Look up the shell writer via stdin writer saved on session.
	m.mu.Lock()
	s := m.sessions[id]
	var stdin io.WriteCloser
	if s != nil {
		stdin = s.stdin
	} else if cs := m.containers[id]; cs != nil {
		stdin = cs.stdin
	}
	m.mu.Unlock()
	if stdin == nil || len(data) == 0 {
		return
	}
	_, _ = stdin.Write(data)
}

// Resize updates the remote PTY size and remembers it for reconnects.
func (m *Manager) Resize(id string, cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil {
		cs := m.containers[id]
		m.mu.Unlock()
		if cs != nil {
			_ = cs.sess.WindowChange(rows, cols)
		}
		return
	}
	s.termCols, s.termRows = cols, rows
	shell := s.shell
	m.mu.Unlock()
	if shell != nil {
		_ = shell.WindowChange(rows, cols)
	}
}

// Disconnect closes a session intentionally (no reconnect). If the host
// session still carries remote container exec channels it becomes an orphan
// transport instead, so container tabs keep running (Dev Containers style).
func (m *Manager) Disconnect(id string) {
	m.disconnect(id, false)
}

func (m *Manager) disconnect(id string, force bool) {
	m.mu.Lock()
	if cs := m.containers[id]; cs != nil {
		delete(m.containers, id)
		parent := cs.parent
		m.mu.Unlock()
		cs.closeOne.Do(func() {
			if cs.stdin != nil {
				_ = cs.stdin.Close()
			}
			_ = cs.sess.Close()
		})
		cs.closedOnce.Do(func() {
			m.emitStatus(MapStatus{ID: id, Status: "closed"})
		})
		m.releaseOrphanIfDrained(parent)
		return
	}
	s := m.sessions[id]
	if s == nil {
		m.mu.Unlock()
		return
	}
	if !force && !s.orphaned && m.hasContainersLocked(id) {
		s.orphaned = true
		s.transport = true
		shell, stdin := s.shell, s.stdin
		s.shell, s.stdin = nil, nil
		m.mu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		if shell != nil {
			_ = shell.Close()
		}
		return
	}
	delete(m.sessions, id)
	s.disposed = true
	m.stopTimerLocked(s)
	stopKA(s)
	client, shell, stdin, jumps, sftpClient := s.client, s.shell, s.stdin, s.jumps, s.sftp
	s.client, s.shell, s.stdin, s.jumps, s.sftp = nil, nil, nil, nil, nil
	m.mu.Unlock()
	if sftpClient != nil {
		_ = sftpClient.Close()
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	if shell != nil {
		_ = shell.Close()
	}
	closeClients(jumps, client)
	m.fireClosed(id)
}

func (m *Manager) hasContainersLocked(parentID string) bool {
	for _, cs := range m.containers {
		if cs.parent == parentID {
			return true
		}
	}
	return false
}

func (m *Manager) releaseOrphanIfDrained(parentID string) {
	m.mu.Lock()
	if m.hasContainersLocked(parentID) {
		m.mu.Unlock()
		return
	}
	s := m.sessions[parentID]
	if s == nil || !s.orphaned {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	m.disconnect(parentID, true)
}

// StopContainersBySession closes every remote container exec channel riding on
// parentID, emitting closed for each. Used when the parent connection is gone.
func (m *Manager) StopContainersBySession(parentID string) {
	m.mu.Lock()
	var list []*containerSess
	for id, cs := range m.containers {
		if cs.parent == parentID {
			delete(m.containers, id)
			list = append(list, cs)
		}
	}
	m.mu.Unlock()
	for _, cs := range list {
		cs.closeOne.Do(func() {
			if cs.stdin != nil {
				_ = cs.stdin.Close()
			}
			_ = cs.sess.Close()
		})
		cs.closedOnce.Do(func() {
			m.emitStatus(MapStatus{ID: cs.id, Status: "closed"})
		})
	}
}

// DisconnectAll closes every session (app shutdown), including container channels.
func (m *Manager) DisconnectAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	cids := make([]string, 0, len(m.containers))
	for id := range m.containers {
		cids = append(cids, id)
	}
	m.mu.Unlock()
	for _, id := range cids {
		m.disconnect(id, true)
	}
	for _, id := range ids {
		m.disconnect(id, true)
	}
	m.CancelConnects()
}

// ReconnectControl implements the renderer's stop / now buttons.
func (m *Manager) ReconnectControl(id, action string) {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil || s.disposed {
		m.mu.Unlock()
		return
	}
	if action == "stop" {
		m.stopTimerLocked(s)
		s.stopped = true
		m.mu.Unlock()
		m.emitStatus(MapStatus{ID: id, Status: "closed", Error: "已停止重连"})
		return
	}
	m.stopTimerLocked(s)
	s.stopped = false
	s.attempt = 0
	if !hasCredentials(s) {
		s.stopped = true
		m.mu.Unlock()
		m.emitStatus(MapStatus{ID: id, Status: "error", Error: "该会话未保存凭证，无法自动重连"})
		return
	}
	m.mu.Unlock()
	m.scheduleReconnect(s, "手动重试")
}

func hasCredentials(s *session) bool { return s.savedID != "" || s.config != nil }

func (m *Manager) credentialsFor(s *session) (Config, error) {
	if s.savedID != "" {
		if m.resolve == nil {
			return Config{}, fatal("当前环境无法解析已保存的会话")
		}
		return m.resolve(s.savedID)
	}
	if s.config != nil {
		return *s.config, nil
	}
	return Config{}, fatal("该会话未保存凭证，无法自动重连")
}

// Client returns the live ssh client for a session (nil when disconnected).
func (m *Manager) Client(id string) *ssh.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[id]; s != nil {
		return s.client
	}
	return nil
}

// Target returns the connection endpoint for P2P transfers (nil for jump sessions).
func (m *Manager) Target(id string) *struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
} {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return nil
	}
	cfg, err := m.credentialsFor(s)
	if err != nil || cfg.JumpHostID != "" {
		return nil
	}
	return &struct {
		Host     string `json:"host"`
		Port     int    `json:"port"`
		Username string `json:"username"`
	}{Host: cfg.Host, Port: cfg.Port, Username: cfg.Username}
}

// SFTP returns (or lazily opens) the SFTP channel for a session.
func (m *Manager) SFTP(id string) (*sftp.Client, error) {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil || s.client == nil {
		m.mu.Unlock()
		return nil, errors.New("会话不存在或已断开")
	}
	if s.sftp != nil {
		c := s.sftp
		m.mu.Unlock()
		return c, nil
	}
	client, gen := s.client, s.gen
	m.mu.Unlock()

	sc, err := sftp.NewClient(client, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true), sftp.MaxPacket(1<<15))
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	cur := m.sessions[id]
	if cur == nil || cur.client != client || cur.gen != gen {
		m.mu.Unlock()
		_ = sc.Close()
		return nil, errors.New("会话已重新连接，请重试")
	}
	if cur.sftp != nil {
		existing := cur.sftp
		m.mu.Unlock()
		_ = sc.Close()
		return existing, nil
	}
	cur.sftp = sc
	m.mu.Unlock()
	return sc, nil
}

func (m *Manager) prewarmSFTP(id string) {
	if _, err := m.SFTP(id); err != nil {
		return
	}
}

func (m *Manager) wireShell(s *session, client *ssh.Client, shell *ssh.Session, stdout, stderr io.Reader, gen int) {
	batcher := newBatcher(func(data []byte) {
		if m.emit != nil {
			m.emit("ssh:data", s.id, base64.StdEncoding.EncodeToString(data))
		}
	})
	if stdout != nil {
		go pumpReader(stdout, batcher)
	}
	if stderr != nil {
		go pumpReader(stderr, batcher)
	}

	// keepalive + client close watcher
	m.startKeepalive(s, client, gen)
	go func() {
		err := client.Wait()
		m.mu.Lock()
		cur := m.sessions[s.id]
		if cur != nil && cur.client == client && gen == cur.gen {
			if err != nil {
				cur.lastError = err.Error()
			}
		}
		m.mu.Unlock()
		m.handleClosed(s.id, client, gen, false, false)
	}()

	go func() {
		waitErr := shell.Wait()
		exited := false
		if waitErr == nil {
			exited = true
		} else {
			var exitErr *ssh.ExitError
			if errors.As(waitErr, &exitErr) {
				exited = true
			}
		}
		batcher.flush()
		batcher.dispose()
		m.handleClosed(s.id, client, gen, true, exited)
	}()
}

func (m *Manager) wireTransport(s *session, client *ssh.Client, gen int) {
	m.startKeepalive(s, client, gen)
	go func() {
		err := client.Wait()
		m.mu.Lock()
		cur := m.sessions[s.id]
		if cur != nil && cur.client == client && gen == cur.gen {
			if err != nil {
				cur.lastError = err.Error()
			}
		}
		m.mu.Unlock()
		m.handleClosed(s.id, client, gen, false, false)
	}()
}

func (m *Manager) startKeepalive(s *session, client *ssh.Client, gen int) {
	h := &keepaliveHandle{stop: make(chan struct{})}
	m.mu.Lock()
	old := s.ka
	s.ka = h
	m.mu.Unlock()
	if old != nil {
		old.once.Do(func() { close(old.stop) })
	}
	go func() {
		ticker := time.NewTicker(keepaliveInterval)
		defer ticker.Stop()
		misses := 0
		for {
			select {
			case <-h.stop:
				return
			case <-ticker.C:
				done := make(chan error, 1)
				go func() {
					_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
					done <- err
				}()
				select {
				case err := <-done:
					if err != nil {
						misses++
					} else {
						misses = 0
					}
				case <-time.After(keepaliveInterval):
					misses++
				case <-h.stop:
					return
				}
				if misses >= keepaliveMaxMisses {
					_ = client.Close()
					return
				}
			}
		}
	}()
}

func stopKA(s *session) {
	if s.ka != nil {
		h := s.ka
		s.ka = nil
		h.once.Do(func() { close(h.stop) })
	}
}

func (m *Manager) stopTimerLocked(s *session) {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

// handleClosed is the single收口 for shell and client close events.
func (m *Manager) handleClosed(id string, source *ssh.Client, gen int, fromShell bool, shellExited bool) {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil {
		m.mu.Unlock()
		return
	}
	if s.gen != gen || (s.client != nil && source != nil && s.client != source) {
		m.mu.Unlock()
		return
	}
	if s.orphaned && fromShell {
		// Host shell was intentionally ended to keep the transport alive for
		// container exec channels.
		m.mu.Unlock()
		return
	}
	if s.closedGen == gen {
		// client.Wait often fires after shell.Wait already handled this generation.
		m.mu.Unlock()
		return
	}
	s.closedGen = gen
	s.client = nil
	s.shell = nil
	s.stdin = nil
	sftpClient := s.sftp
	s.sftp = nil
	jumps := s.jumps
	s.jumps = nil
	stopKA(s)

	if shellExited {
		delete(m.sessions, id)
		m.mu.Unlock()
		if sftpClient != nil {
			_ = sftpClient.Close()
		}
		closeClients(jumps, source)
		m.emitStatus(MapStatus{ID: id, Status: "closed"})
		m.fireClosed(id)
		return
	}
	reason := s.lastError
	if reason == "" {
		reason = "网络中断"
	}
	stopped := s.stopped || !hasCredentials(s)
	m.mu.Unlock()

	if sftpClient != nil {
		_ = sftpClient.Close()
	}
	closeClients(jumps, source)
	m.fireClosed(id)
	if stopped {
		m.emitStatus(MapStatus{ID: id, Status: "closed", Error: reason})
		return
	}
	m.scheduleReconnect(s, reason)
}

func backoffMs(attempt int) int {
	if attempt < 1 {
		attempt = 1
	}
	exp := attempt - 1
	if exp > 10 {
		exp = 10
	}
	delay := reconnectBaseMs << exp
	if delay > reconnectMaxMs {
		delay = reconnectMaxMs
	}
	return delay
}

func (m *Manager) scheduleReconnect(s *session, reason string) {
	m.mu.Lock()
	cur := m.sessions[s.id]
	if cur != s || s.disposed || s.stopped || s.timer != nil || !hasCredentials(s) {
		m.mu.Unlock()
		return
	}
	s.attempt++
	attempt := s.attempt
	delay := backoffMs(attempt)
	s.timer = time.AfterFunc(time.Duration(delay)*time.Millisecond, func() {
		m.mu.Lock()
		if cur := m.sessions[s.id]; cur == s {
			s.timer = nil
		}
		m.mu.Unlock()
		m.attemptReconnect(s)
	})
	m.mu.Unlock()
	m.emitStatus(MapStatus{ID: s.id, Status: "reconnecting", Error: reason, Attempt: attempt, DelayMs: delay})
}

func (m *Manager) attemptReconnect(s *session) {
	m.mu.Lock()
	if s.disposed || s.stopped || m.sessions[s.id] != s {
		m.mu.Unlock()
		return
	}
	cfg, err := m.credentialsFor(s)
	transport := s.transport
	cols, rows := s.termCols, s.termRows
	m.mu.Unlock()
	if err != nil {
		m.giveUp(s, err.Error())
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, untrack := m.trackConnect(cancel)
	defer untrack()

	var client *ssh.Client
	var jumps []*ssh.Client
	var shell *ssh.Session
	var stdin io.WriteCloser
	var stdout, stderr io.Reader
	if transport {
		client, jumps, err = m.openClient(ctx, cfg)
	} else {
		client, jumps, shell, stdin, stdout, stderr, err = m.openShell(ctx, cfg, cols, rows)
	}
	if err != nil {
		kind := classifyFailure(err)
		if kind != "retryable" {
			m.giveUp(s, navigationError(kind, err))
			return
		}
		m.scheduleReconnect(s, err.Error())
		return
	}

	m.mu.Lock()
	if s.disposed || m.sessions[s.id] != s {
		m.mu.Unlock()
		closeClients(jumps, client)
		return
	}
	s.gen++
	gen := s.gen
	s.client, s.jumps, s.shell, s.stdin = client, jumps, shell, stdin
	s.sftp = nil
	s.attempt = 0
	s.lastError = ""
	s.closedGen = 0
	m.mu.Unlock()

	if transport {
		m.wireTransport(s, client, gen)
	} else {
		m.wireShell(s, client, shell, stdout, stderr, gen)
	}
	m.emitStatus(MapStatus{ID: s.id, Status: "connected", Reconnected: true})
	m.fireConnected(s.id)
	go m.prewarmSFTP(s.id)
}

func (m *Manager) giveUp(s *session, message string) {
	m.mu.Lock()
	if m.sessions[s.id] == s {
		m.stopTimerLocked(s)
		s.stopped = true
	}
	m.mu.Unlock()
	m.emitStatus(MapStatus{ID: s.id, Status: "error", Error: message})
}

// ---- connection establishment ----

func (m *Manager) openClient(ctx context.Context, cfg Config) (*ssh.Client, []*ssh.Client, error) {
	return m.dialClient(ctx, cfg, 0)
}

func (m *Manager) openShell(ctx context.Context, cfg Config, cols, rows int) (*ssh.Client, []*ssh.Client, *ssh.Session, io.WriteCloser, io.Reader, io.Reader, error) {
	client, jumps, err := m.openClient(ctx, cfg)
	if err != nil {
		return nil, jumps, nil, nil, nil, nil, err
	}
	type result struct {
		shell  *ssh.Session
		stdin  io.WriteCloser
		stdout io.Reader
		stderr io.Reader
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		sess, err := client.NewSession()
		if err != nil {
			ch <- result{err: err}
			return
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			_ = sess.Close()
			ch <- result{err: err}
			return
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			_ = sess.Close()
			ch <- result{err: err}
			return
		}
		stderr, err := sess.StderrPipe()
		if err != nil {
			_ = stdin.Close()
			_ = sess.Close()
			ch <- result{err: err}
			return
		}
		if err := sess.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{}); err != nil {
			_ = stdin.Close()
			_ = sess.Close()
			ch <- result{err: fmt.Errorf("请求伪终端失败: %w", err)}
			return
		}
		if err := sess.Shell(); err != nil {
			_ = stdin.Close()
			_ = sess.Close()
			ch <- result{err: fmt.Errorf("打开 shell 失败: %w", err)}
			return
		}
		ch <- result{sess, stdin, stdout, stderr, nil}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			closeClients(jumps, client)
			return nil, nil, nil, nil, nil, nil, res.err
		}
		return client, jumps, res.shell, res.stdin, res.stdout, res.stderr, nil
	case <-ctx.Done():
		closeClients(jumps, client)
		return nil, nil, nil, nil, nil, nil, errors.New("已取消连接")
	case <-time.After(shellTimeout):
		closeClients(jumps, client)
		return nil, nil, nil, nil, nil, nil, errors.New("连接超时：SSH 已建立但未能在 30 秒内打开 shell 通道")
	}
}

func (m *Manager) dialClient(ctx context.Context, cfg Config, depth int) (*ssh.Client, []*ssh.Client, error) {
	if ctx.Err() != nil {
		return nil, nil, errors.New("已取消连接")
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	cc, err := m.clientConfig(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	// Overall ready timeout covers dial, jump hops and the SSH handshake/auth
	// (ssh.ClientConfig.Timeout alone does not bound NewClientConn).
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	var conn net.Conn
	var jumps []*ssh.Client
	if cfg.JumpHostID != "" {
		if depth >= maxJumpDepth {
			return nil, nil, fatal(fmt.Sprintf("跳板机层级超过 %d 层，已中止", maxJumpDepth))
		}
		if m.resolve == nil {
			return nil, nil, fatal("当前环境不支持跳板机")
		}
		jumpCfg, err := m.resolve(cfg.JumpHostID)
		if err != nil {
			return nil, nil, fatal(err.Error())
		}
		jumpClient, upstream, err := m.dialClient(dialCtx, jumpCfg, depth+1)
		if err != nil {
			return nil, nil, err
		}
		jumps = append([]*ssh.Client{jumpClient}, upstream...)
		stream, err := jumpClient.DialContext(dialCtx, "tcp", addr)
		if err != nil {
			closeClients(jumps, nil)
			if dialCtx.Err() != nil {
				return nil, nil, errors.New("连接超时或已取消")
			}
			return nil, nil, err
		}
		conn = stream
	} else {
		dialer := &net.Dialer{Timeout: dialTimeout}
		c, err := dialer.DialContext(dialCtx, "tcp", addr)
		if err != nil {
			return nil, nil, err
		}
		conn = c
	}

	// Cancel/timeout closes the socket, which makes ssh.NewClientConn return promptly.
	stopCancel := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-dialCtx.Done():
			_ = conn.Close()
		case <-stopCancel:
		}
	}()
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cc)
	close(stopCancel)
	<-watchDone
	if err != nil {
		_ = conn.Close()
		closeClients(jumps, nil)
		if ctx.Err() != nil {
			return nil, nil, errors.New("已取消连接")
		}
		if dialCtx.Err() != nil {
			return nil, nil, errors.New("连接超时：SSH 握手未在 60 秒内完成")
		}
		return nil, nil, err
	}
	return ssh.NewClient(c, chans, reqs), jumps, nil
}

func (m *Manager) clientConfig(ctx context.Context, cfg Config) (*ssh.ClientConfig, error) {
	cc := &ssh.ClientConfig{
		User:            cfg.Username,
		HostKeyCallback: m.hostKeyCallback(ctx, cfg.Host, cfg.Port),
		Timeout:         dialTimeout,
	}
	switch cfg.AuthType {
	case "key":
		if cfg.PrivateKeyPath == "" {
			return nil, fatal("该会话未配置私钥路径")
		}
		data, err := os.ReadFile(cfg.PrivateKeyPath)
		if err != nil {
			return nil, fatal("无法读取私钥文件：" + cfg.PrivateKeyPath)
		}
		var signer ssh.Signer
		if cfg.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(cfg.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(data)
			if err != nil && strings.Contains(strings.ToLower(err.Error()), "passphrase") {
				return nil, fatal("私钥已加密，请填写私钥口令")
			}
		}
		if err != nil {
			return nil, fatal("解析私钥失败：" + err.Error())
		}
		cc.Auth = append(cc.Auth, ssh.PublicKeys(signer))
	default:
		pw := cfg.Password
		if pw != "" {
			cc.Auth = append(cc.Auth, ssh.Password(pw))
		}
		cc.Auth = append(cc.Auth, ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range answers {
				answers[i] = pw
			}
			return answers, nil
		}))
	}
	if len(cc.Auth) == 0 {
		return nil, fatal("缺少认证凭据")
	}
	return cc, nil
}

func (m *Manager) hostKeyCallback(ctx context.Context, host string, port int) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		raw := strings.TrimPrefix(fp, "SHA256:")
		if m.knownHosts == nil {
			return nil
		}
		stored, ok, err := m.knownHosts.GetHostFingerprint(host, port)
		if err == nil && ok && stored == raw {
			return nil
		}
		status := "new"
		storedFP := ""
		if ok && stored != "" {
			status = "changed"
			storedFP = "SHA256:" + stored
		}
		reqID := uuid.NewString()
		decisionCh := make(chan string, 1)
		m.mu.Lock()
		m.pendingVerify[reqID] = decisionCh
		m.mu.Unlock()
		payload := map[string]any{
			"requestId": reqID, "host": host, "port": port,
			"fingerprint": fp, "status": status,
		}
		if storedFP != "" {
			payload["storedFingerprint"] = storedFP
		}
		if m.emit != nil {
			m.emit("ssh:hostKeyVerify", payload)
		}
		timer := time.NewTimer(hostKeyTimeout)
		defer timer.Stop()
		select {
		case decision := <-decisionCh:
			if decision == "reject" {
				return errors.New("host key verification failed: rejected by user")
			}
			if decision == "trust" {
				_ = m.knownHosts.SetHostFingerprint(host, port, raw)
			}
			return nil
		case <-ctx.Done():
			m.mu.Lock()
			delete(m.pendingVerify, reqID)
			m.mu.Unlock()
			return errors.New("已取消连接")
		case <-timer.C:
			m.mu.Lock()
			delete(m.pendingVerify, reqID)
			m.mu.Unlock()
			return errors.New("host key verification timed out")
		}
	}
}

// AnswerHostKey resolves a pending host-key dialog decision.
func (m *Manager) AnswerHostKey(requestID, decision string) {
	m.mu.Lock()
	ch := m.pendingVerify[requestID]
	delete(m.pendingVerify, requestID)
	m.mu.Unlock()
	if ch != nil {
		select {
		case ch <- decision:
		default:
		}
	}
}

func classifyFailure(err error) string {
	if err == nil {
		return "retryable"
	}
	var fe *FatalError
	if errors.As(err, &fe) {
		return "fatal"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "unable to authenticate") ||
		strings.Contains(msg, "all configured authentication methods failed") ||
		strings.Contains(msg, "authentication failure") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "no supported methods remain") {
		return "auth"
	}
	if strings.Contains(msg, "host key verification failed") || strings.Contains(msg, "host key rejected") || strings.Contains(msg, "host key verification timed out") {
		return "hostkey"
	}
	return "retryable"
}

func navigationError(kind string, err error) string {
	switch kind {
	case "auth":
		return "认证失败，已停止重连（重复尝试错误密码会导致账户被锁定）"
	case "hostkey":
		return "主机密钥未被信任，已停止重连"
	case "fatal":
		if err != nil {
			return err.Error()
		}
		return "重连配置有误，已停止"
	}
	return err.Error()
}

var _ = io.EOF
var _ = rand.Read

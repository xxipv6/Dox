// Package agent drives the optional remote dox-agent over an SSH exec channel
// (or a local `docker exec -i` child process) using its NDJSON request/event
// protocol. It also handles opt-in install/status/uninstall of the agent binary.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/xxipv6/Dox/internal/procutil"
	"github.com/xxipv6/Dox/internal/sshsvc"
)

const (
	RemoteBinRel = ".dox/dox-agent"
	CtrBin       = "/tmp/dox-agent"
	LocalTarget  = "local"
)

type Status struct {
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
	OSArch    string `json:"osArch,omitempty"`
}

type Options struct {
	Emit         func(channel string, args ...any)
	GetClient    func(sessionID string) *ssh.Client
	Assets       map[string][]byte // GOARCH -> linux agent binary
	BundledVer   string
	LocalRuntime func() string // absolute docker/podman path on this machine
	ContainerBin func(sessionID string) string
	GetSFTP      func(sessionID string) (*sftp.Client, error)
	// StartChannel overrides the SSH/docker transport (tests / injected agent).
	StartChannel func(sessionID, container string) (io.WriteCloser, io.Reader, func(), error)
}

type response struct {
	result json.RawMessage
	err    error
}

type connectingChannel struct {
	done chan struct{}
	ch   *channel
	err  error
}

type channel struct {
	m         *Manager
	key       string
	sessionID string
	container string
	stdin     io.WriteCloser
	closeFn   func()
	writeMu   sync.Mutex
	pendMu    sync.Mutex
	pending   map[int]chan response
	nextID    int
	closed    bool
	closeOnce sync.Once
	closedCh  chan struct{}
}

type Manager struct {
	opts Options

	mu          sync.Mutex
	channels    map[string]*channel
	cache       map[string]Status
	portsOwn    map[string]int
	statsOwn    map[string]int
	fsDirs      map[string][]string
	fsActive    map[string]bool
	holders     map[string]int
	tombstone   map[string]bool
	uninstalled map[string]bool
	connecting  map[string]*connectingChannel
	sessionGen  map[string]int

	tunnelHandlers  map[string]func(map[string]any)
	archiveHandlers map[string]func(map[string]any)
	tunnelIntents   map[string]map[string]string

	// startHook overrides startChannel in tests (nil in production).
	startHook func(sessionID, container string) (*channel, error)
}

func NewManager(opts Options) *Manager {
	return &Manager{
		opts:            opts,
		channels:        map[string]*channel{},
		cache:           map[string]Status{},
		portsOwn:        map[string]int{},
		statsOwn:        map[string]int{},
		fsDirs:          map[string][]string{},
		fsActive:        map[string]bool{},
		holders:         map[string]int{},
		tombstone:       map[string]bool{},
		uninstalled:     map[string]bool{},
		connecting:      map[string]*connectingChannel{},
		sessionGen:      map[string]int{},
		tunnelHandlers:  map[string]func(map[string]any){},
		archiveHandlers: map[string]func(map[string]any){},
		tunnelIntents:   map[string]map[string]string{},
	}
}

// SetTunnelHandler registers/unregisters the consumer of agent tunnel frames
// for a target (container port forwarding). The handler receives the frame
// fields or {"closed": true} when the serve channel dies.
func (m *Manager) SetTunnelHandler(sessionID, container string, cb func(ev map[string]any)) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	if cb == nil {
		delete(m.tunnelHandlers, key)
	} else {
		m.tunnelHandlers[key] = cb
	}
	m.mu.Unlock()
}

// AddTunnelIntent keeps the serve channel alive while container forward rules
// are active.
// SetArchiveHandler registers the consumer of agent archive event frames
// (directory archive streaming). It receives the event map or {"closed": true}
// when the serve channel dies.
func (m *Manager) SetArchiveHandler(sessionID, container string, cb func(ev map[string]any)) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	if cb == nil {
		delete(m.archiveHandlers, key)
	} else {
		m.archiveHandlers[key] = cb
	}
	m.mu.Unlock()
}

func (m *Manager) AddTunnelIntent(sessionID, container, ruleID, listenAddr string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	if m.tunnelIntents[key] == nil {
		m.tunnelIntents[key] = map[string]string{}
	}
	m.tunnelIntents[key][ruleID] = listenAddr
	m.mu.Unlock()
}

// RemoveTunnelIntent drops the tunnel intent and closes the channel once no
// other subscription remains for the target.
func (m *Manager) RemoveTunnelIntent(sessionID, container, ruleID string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	if set := m.tunnelIntents[key]; set != nil {
		delete(set, ruleID)
		if len(set) == 0 {
			delete(m.tunnelIntents, key)
		}
	}
	m.mu.Unlock()
	m.maybeClose(key)
}

func keyOf(sessionID, container string) string { return sessionID + "\x00" + container }

func (m *Manager) containerArg(container string) any {
	if container == "" {
		return nil
	}
	return container
}

func (m *Manager) emitEvent(evName string, sessionID, container string, payload map[string]any) {
	if m.opts.Emit == nil {
		return
	}
	m.opts.Emit(evName, sessionID, m.containerArg(container), payload)
}

func (m *Manager) clientFor(sessionID string) *ssh.Client {
	if m.opts.GetClient == nil {
		return nil
	}
	return m.opts.GetClient(sessionID)
}

// call sends one NDJSON request on the (re)used serve channel for the target.
func (m *Manager) Call(sessionID, container, method string, params any) (json.RawMessage, error) {
	ch, err := m.ensureChannel(sessionID, container)
	if err != nil {
		return nil, err
	}
	return ch.call(method, params)
}

func (m *Manager) ensureChannel(sessionID, container string) (*channel, error) {
	key := keyOf(sessionID, container)
	for {
		m.mu.Lock()
		if ch, ok := m.channels[key]; ok {
			select {
			case <-ch.closedCh:
				delete(m.channels, key)
			default:
				m.mu.Unlock()
				return ch, nil
			}
		}
		if m.tombstone[key] {
			m.mu.Unlock()
			return nil, errors.New("助手正在卸载")
		}
		if m.uninstalled[key] {
			m.mu.Unlock()
			return nil, errors.New("助手已卸载，请先重新安装")
		}
		if p := m.connecting[key]; p != nil {
			done := p.done
			m.mu.Unlock()
			<-done
			continue
		}
		p := &connectingChannel{done: make(chan struct{})}
		m.connecting[key] = p
		gen := m.sessionGen[sessionID]
		m.mu.Unlock()

		start := m.startChannel
		if m.startHook != nil {
			start = m.startHook
		}
		ch, err := start(sessionID, container)
		m.mu.Lock()
		delete(m.connecting, key)
		p.ch, p.err = ch, err
		close(p.done)
		if err == nil && m.sessionGen[sessionID] != gen {
			m.mu.Unlock()
			ch.close()
			return nil, errors.New("会话已断开")
		}
		if err == nil {
			if m.tombstone[key] || m.uninstalled[key] {
				m.mu.Unlock()
				ch.close()
				if m.tombstone[key] {
					return nil, errors.New("助手正在卸载")
				}
				return nil, errors.New("助手已卸载，请先重新安装")
			}
			if existing, ok := m.channels[key]; ok {
				select {
				case <-existing.closedCh:
					delete(m.channels, key)
				default:
					m.mu.Unlock()
					ch.close()
					return existing, nil
				}
			}
			m.channels[key] = ch
		}
		m.mu.Unlock()
		return ch, err
	}
}

func (m *Manager) startChannel(sessionID, container string) (*channel, error) {
	var stdin io.WriteCloser
	var stdout io.Reader
	var closeFn func()

	if m.opts.StartChannel != nil {
		var err error
		stdin, stdout, closeFn, err = m.opts.StartChannel(sessionID, container)
		if err != nil {
			return nil, err
		}
	} else if container == "" {
		if sessionID == LocalTarget {
			return nil, errors.New("本机宿主不支持 dox-agent")
		}
		client := m.clientFor(sessionID)
		if client == nil {
			return nil, errors.New("会话已断开")
		}
		sess, err := client.NewSession()
		if err != nil {
			return nil, err
		}
		in, err := sess.StdinPipe()
		if err != nil {
			sess.Close()
			return nil, err
		}
		out, err := sess.StdoutPipe()
		if err != nil {
			sess.Close()
			return nil, err
		}
		sess.Stderr = io.Discard
		if err := sess.Start("~/.dox/dox-agent serve"); err != nil {
			sess.Close()
			return nil, fmt.Errorf("启动远端助手失败: %w", err)
		}
		stdin = in
		stdout = out
		closeFn = func() { _ = sess.Close() }
	} else {
		if !validContainerName(container) {
			return nil, fmt.Errorf("容器名不合法：%q", container)
		}
		if sessionID == LocalTarget {
			bin := ""
			if m.opts.LocalRuntime != nil {
				bin = m.opts.LocalRuntime()
			}
			if bin == "" {
				return nil, errors.New("本机未找到 docker 或 podman")
			}
			cmd := exec.Command(bin, "exec", "-i", container, CtrBin, "serve")
			procutil.HideWindow(cmd)
			in, err := cmd.StdinPipe()
			if err != nil {
				return nil, err
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				return nil, err
			}
			cmd.Stderr = io.Discard
			if err := cmd.Start(); err != nil {
				return nil, fmt.Errorf("启动容器助手失败: %w", err)
			}
			stdin = in
			stdout = out
			closeFn = func() {
				_ = in.Close()
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				_ = cmd.Wait()
			}
		} else {
			client := m.clientFor(sessionID)
			if client == nil {
				return nil, errors.New("会话已断开")
			}
			bin := ""
			if m.opts.ContainerBin != nil {
				bin = m.opts.ContainerBin(sessionID)
			}
			if bin == "" {
				return nil, errors.New("容器通道未就绪：请先刷新容器列表")
			}
			sess, err := client.NewSession()
			if err != nil {
				return nil, err
			}
			in, err := sess.StdinPipe()
			if err != nil {
				sess.Close()
				return nil, err
			}
			out, err := sess.StdoutPipe()
			if err != nil {
				sess.Close()
				return nil, err
			}
			sess.Stderr = io.Discard
			cmdline := bin + " exec -i " + container + " " + CtrBin + " serve"
			if err := sess.Start(cmdline); err != nil {
				sess.Close()
				return nil, fmt.Errorf("启动容器助手失败: %w", err)
			}
			stdin = in
			stdout = out
			closeFn = func() {
				_ = in.Close()
				_ = sess.Close()
			}
		}
	}

	ch := &channel{
		m:         m,
		key:       keyOf(sessionID, container),
		sessionID: sessionID,
		container: container,
		stdin:     stdin,
		closeFn:   closeFn,
		pending:   map[int]chan response{},
		closedCh:  make(chan struct{}),
	}
	go ch.readLoop(stdout)
	if _, err := ch.call("hello", map[string]any{}); err != nil {
		ch.close()
		return nil, fmt.Errorf("助手握手失败: %w", err)
	}
	return ch, nil
}

func validContainerName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i, c := range name {
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'
		if !ok {
			return false
		}
		if i == 0 && !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func shellQuoteAgent(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseUninstallReceipt(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var r struct {
			OK bool `json:"ok"`
		}
		if json.Unmarshal([]byte(line), &r) == nil && r.OK {
			return true
		}
	}
	return false
}

func unknownUninstall(err error, out string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error() + " " + out)
	return strings.Contains(msg, "unknown subcommand: uninstall")
}

func errorDetail(err error, outputs ...string) string {
	for _, o := range outputs {
		o = strings.TrimSpace(o)
		if o != "" {
			if i := strings.IndexByte(o, '\n'); i >= 0 {
				o = o[:i]
			}
			return o
		}
	}
	if err != nil {
		return err.Error()
	}
	return "未知错误"
}

func (c *channel) readLoop(r io.Reader) {
	defer c.close()
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			c.handleLine(trimmed)
		}
		if err != nil {
			return
		}
	}
}

func (c *channel) handleLine(line []byte) {
	var env struct {
		Event  string          `json:"event"`
		Data   json.RawMessage `json:"data"`
		ID     *int            `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return
	}
	if env.Event != "" {
		c.handleEvent(env.Event, env.Data)
		return
	}
	if env.ID == nil {
		return
	}
	c.pendMu.Lock()
	waiter := c.pending[*env.ID]
	delete(c.pending, *env.ID)
	c.pendMu.Unlock()
	if waiter == nil {
		return
	}
	if env.Error != "" {
		waiter <- response{err: errors.New(env.Error)}
		return
	}
	waiter <- response{result: env.Result}
}

func (c *channel) handleEvent(name string, data json.RawMessage) {
	m := c.m
	switch name {
	case "ports", "ports_error":
		payload := map[string]any{"event": name}
		if len(data) > 0 {
			var fields map[string]any
			if json.Unmarshal(data, &fields) == nil {
				for k, v := range fields {
					payload[k] = v
				}
			}
		}
		m.emitEvent("agent:ports", c.sessionID, c.container, payload)
	case "stats", "stats_error":
		payload := map[string]any{"event": name}
		if len(data) > 0 {
			var fields map[string]any
			if json.Unmarshal(data, &fields) == nil {
				for k, v := range fields {
					payload[k] = v
				}
			}
		}
		m.emitEvent("agent:stats", c.sessionID, c.container, payload)
	case "fs":
		payload := map[string]any{"event": "fs"}
		if len(data) > 0 {
			var fields map[string]any
			if json.Unmarshal(data, &fields) == nil {
				payload["dirs"] = fields["dirs"]
			}
		}
		m.emitEvent("agent:fsEvent", c.sessionID, c.container, payload)
	case "tunnel":
		var ev map[string]any
		if len(data) > 0 && json.Unmarshal(data, &ev) == nil {
			m.mu.Lock()
			h := m.tunnelHandlers[c.key]
			m.mu.Unlock()
			if h != nil {
				h(ev)
			}
		}
	case "archive":
		var ev map[string]any
		if len(data) > 0 && json.Unmarshal(data, &ev) == nil {
			m.mu.Lock()
			h := m.archiveHandlers[c.key]
			m.mu.Unlock()
			if h != nil {
				h(ev)
			}
		}
	}
}

func (c *channel) call(method string, params any) (json.RawMessage, error) {
	c.pendMu.Lock()
	if c.closed {
		c.pendMu.Unlock()
		return nil, errors.New("助手通道已关闭")
	}
	c.nextID++
	id := c.nextID
	waiter := make(chan response, 1)
	c.pending[id] = waiter
	c.pendMu.Unlock()

	req := map[string]any{"id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	buf, err := json.Marshal(req)
	if err != nil {
		c.removePending(id)
		return nil, err
	}
	buf = append(buf, '\n')
	c.writeMu.Lock()
	_, werr := c.stdin.Write(buf)
	c.writeMu.Unlock()
	if werr != nil {
		c.removePending(id)
		return nil, werr
	}
	res := <-waiter
	if res.err != nil {
		return nil, res.err
	}
	return res.result, nil
}

func (c *channel) removePending(id int) {
	c.pendMu.Lock()
	delete(c.pending, id)
	c.pendMu.Unlock()
}

func (c *channel) close() {
	c.closeOnce.Do(func() {
		c.pendMu.Lock()
		c.closed = true
		for id, w := range c.pending {
			delete(c.pending, id)
			w <- response{err: errors.New("助手通道已关闭")}
		}
		c.pendMu.Unlock()
		// Best-effort graceful stop before tearing down the transport.
		go func() {
			time.Sleep(10 * time.Millisecond)
			if c.closeFn != nil {
				c.closeFn()
			}
		}()
		close(c.closedCh)
		m := c.m
		m.mu.Lock()
		owned := m.channels[c.key] == c
		if owned {
			delete(m.channels, c.key)
		}
		tunnelHandler := m.tunnelHandlers[c.key]
		archiveHandler := m.archiveHandlers[c.key]
		m.mu.Unlock()
		// A stale channel that lost ownership of the key must not tear down the
		// tunnel handler or emit agent_closed for the replacement channel.
		if !owned {
			return
		}
		if tunnelHandler != nil {
			tunnelHandler(map[string]any{"closed": true})
		}
		if archiveHandler != nil {
			archiveHandler(map[string]any{"closed": true})
		}
		for _, ev := range []string{"agent:ports", "agent:stats", "agent:fsEvent"} {
			m.emitEvent(ev, c.sessionID, c.container, map[string]any{"event": "agent_closed"})
		}
	})
}

// StopChannel stops the serve channel for a target (used after install/uninstall).
func (m *Manager) StopChannel(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	ch := m.channels[key]
	m.mu.Unlock()
	if ch != nil {
		// close() removes the channel only while it is still the map owner and
		// emits agent_closed once; concurrent callers become no-ops.
		ch.close()
	}
}

// ---- subscriptions ----

func (m *Manager) hasIntentLocked(key string) bool {
	return m.portsOwn[key] > 0 || m.statsOwn[key] > 0 || m.holders[key] > 0 || len(m.tunnelIntents[key]) > 0 || m.fsActive[key]
}

func (m *Manager) maybeClose(key string) {
	m.mu.Lock()
	if m.hasIntentLocked(key) {
		m.mu.Unlock()
		return
	}
	ch := m.channels[key]
	delete(m.channels, key)
	m.mu.Unlock()
	if ch != nil {
		ch.close()
	}
}

// WatchPorts is idempotent per target: a retry after a dead channel only
// re-subscribes on the new channel instead of leaking an extra owner count.
func (m *Manager) WatchPorts(sessionID, container string) error {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	first := m.portsOwn[key] == 0
	if first {
		m.portsOwn[key] = 1
	}
	m.mu.Unlock()
	if _, err := m.Call(sessionID, container, "watch_ports", map[string]any{"interval_ms": 3000}); err != nil {
		if first {
			m.mu.Lock()
			if m.portsOwn[key] == 1 {
				delete(m.portsOwn, key)
			}
			m.mu.Unlock()
			m.maybeClose(key)
		}
		return err
	}
	m.mu.Lock()
	active := m.portsOwn[key] > 0
	m.mu.Unlock()
	if !active {
		m.maybeClose(key)
	}
	return nil
}

func (m *Manager) UnwatchPorts(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	delete(m.portsOwn, key)
	m.mu.Unlock()
	m.maybeClose(key)
}

func (m *Manager) WatchStats(sessionID, container string) error {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	first := m.statsOwn[key] == 0
	if first {
		m.statsOwn[key] = 1
	}
	m.mu.Unlock()
	if _, err := m.Call(sessionID, container, "watch_stats", map[string]any{"interval_ms": 3000}); err != nil {
		if first {
			m.mu.Lock()
			if m.statsOwn[key] == 1 {
				delete(m.statsOwn, key)
			}
			m.mu.Unlock()
			m.maybeClose(key)
		}
		return err
	}
	m.mu.Lock()
	active := m.statsOwn[key] > 0
	m.mu.Unlock()
	if !active {
		m.maybeClose(key)
	}
	return nil
}

func (m *Manager) UnwatchStats(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	delete(m.statsOwn, key)
	m.mu.Unlock()
	m.maybeClose(key)
}

func (m *Manager) WatchFs(sessionID, container string, dirs []string) error {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	was := m.fsActive[key]
	m.fsActive[key] = len(dirs) > 0
	m.fsDirs[key] = append([]string(nil), dirs...)
	m.mu.Unlock()
	if _, err := m.Call(sessionID, container, "fs_watch", map[string]any{"dirs": dirs}); err != nil {
		m.mu.Lock()
		m.fsActive[key] = was
		m.mu.Unlock()
		if !was {
			m.maybeClose(key)
		}
		return err
	}
	m.mu.Lock()
	stillActive := m.fsActive[key]
	ch := m.channels[key]
	m.mu.Unlock()
	if !stillActive && ch != nil {
		select {
		case <-ch.closedCh:
		default:
			_, _ = ch.call("fs_watch", map[string]any{"dirs": []string{}})
		}
	}
	if len(dirs) == 0 || !stillActive {
		m.maybeClose(key)
	}
	return nil
}

func (m *Manager) UnwatchFs(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	delete(m.fsDirs, key)
	was := m.fsActive[key]
	delete(m.fsActive, key)
	ch := m.channels[key]
	m.mu.Unlock()
	if was && ch != nil {
		select {
		case <-ch.closedCh:
		default:
			_, _ = ch.call("fs_watch", map[string]any{"dirs": []string{}})
		}
	}
	m.maybeClose(key)
}

func (m *Manager) Hold(sessionID, container string) error {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	first := m.holders[key] == 0
	if first {
		m.holders[key] = 1
	}
	m.mu.Unlock()
	if _, err := m.ensureChannel(sessionID, container); err != nil {
		if first {
			m.mu.Lock()
			if m.holders[key] == 1 {
				delete(m.holders, key)
			}
			m.mu.Unlock()
			m.maybeClose(key)
		}
		return err
	}
	m.mu.Lock()
	active := m.holders[key] > 0
	m.mu.Unlock()
	if !active {
		m.maybeClose(key)
	}
	return nil
}

func (m *Manager) Release(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	delete(m.holders, key)
	m.mu.Unlock()
	m.maybeClose(key)
}

// Invalidate closes every serve channel for sessionID and marks in-flight
// channel starts as stale. Subscription intents are kept so Rebuild can
// restore watches after the SSH session reconnects.
func (m *Manager) Invalidate(sessionID string) {
	prefix := sessionID + "\x00"
	m.mu.Lock()
	m.sessionGen[sessionID]++
	var chs []*channel
	for key, ch := range m.channels {
		if strings.HasPrefix(key, prefix) {
			chs = append(chs, ch)
		}
	}
	for key := range m.cache {
		if strings.HasPrefix(key, prefix) {
			delete(m.cache, key)
		}
	}
	m.mu.Unlock()
	for _, ch := range chs {
		ch.close()
	}
}

// Rebuild reconnects serve channels for sessionID and re-sends active watch
// subscriptions (ports, stats, fs) after an SSH reconnect.
func (m *Manager) Rebuild(sessionID string) {
	prefix := sessionID + "\x00"
	type targetIntent struct {
		container string
		ports     bool
		stats     bool
		fs        bool
		dirs      []string
		hold      bool
	}
	items := map[string]*targetIntent{}
	get := func(key string) *targetIntent {
		container := strings.TrimPrefix(key, prefix)
		it := items[container]
		if it == nil {
			it = &targetIntent{container: container}
			items[container] = it
		}
		return it
	}
	m.mu.Lock()
	for key := range m.portsOwn {
		if strings.HasPrefix(key, prefix) {
			get(key).ports = true
		}
	}
	for key := range m.statsOwn {
		if strings.HasPrefix(key, prefix) {
			get(key).stats = true
		}
	}
	for key := range m.holders {
		if strings.HasPrefix(key, prefix) {
			get(key).hold = true
		}
	}
	for key, active := range m.fsActive {
		if active && strings.HasPrefix(key, prefix) {
			it := get(key)
			it.fs = true
			it.dirs = append([]string(nil), m.fsDirs[key]...)
		}
	}
	for key := range m.tunnelIntents {
		if strings.HasPrefix(key, prefix) {
			get(key)
		}
	}
	m.mu.Unlock()

	for _, it := range items {
		ch, err := m.ensureChannel(sessionID, it.container)
		if err != nil {
			m.emitEvent("agent:ports", sessionID, it.container, map[string]any{"event": "agent_closed"})
			m.emitEvent("agent:stats", sessionID, it.container, map[string]any{"event": "agent_closed"})
			m.emitEvent("agent:fsEvent", sessionID, it.container, map[string]any{"event": "agent_closed"})
			continue
		}
		failed := false
		if it.ports {
			if _, err := ch.call("watch_ports", map[string]any{"interval_ms": 3000}); err != nil {
				failed = true
			}
		}
		if it.stats {
			if _, err := ch.call("watch_stats", map[string]any{"interval_ms": 3000}); err != nil {
				failed = true
			}
		}
		if it.fs {
			if _, err := ch.call("fs_watch", map[string]any{"dirs": it.dirs}); err != nil {
				failed = true
			}
		}
		if failed {
			m.emitEvent("agent:ports", sessionID, it.container, map[string]any{"event": "agent_closed"})
			m.emitEvent("agent:stats", sessionID, it.container, map[string]any{"event": "agent_closed"})
			m.emitEvent("agent:fsEvent", sessionID, it.container, map[string]any{"event": "agent_closed"})
		}
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	chs := make([]*channel, 0, len(m.channels))
	for _, ch := range m.channels {
		chs = append(chs, ch)
	}
	m.channels = map[string]*channel{}
	m.mu.Unlock()
	for _, ch := range chs {
		ch.close()
	}
}

// ---- status / install / uninstall ----

func archFromUname(s string) string {
	switch strings.TrimSpace(s) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	}
	return ""
}

func parseVersionJSON(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "NOAGENT" {
			continue
		}
		var v struct {
			Version string `json:"version"`
		}
		if json.Unmarshal([]byte(line), &v) == nil && v.Version != "" {
			return v.Version, true
		}
	}
	return "", false
}

func (m *Manager) containerRuntimeBinary(sessionID string) string {
	if sessionID == LocalTarget {
		if m.opts.LocalRuntime != nil {
			return m.opts.LocalRuntime()
		}
		return ""
	}
	if m.opts.ContainerBin != nil {
		return m.opts.ContainerBin(sessionID)
	}
	return ""
}

func (m *Manager) runLocalCaptureTimeout(timeout time.Duration, bin string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	procutil.HideWindow(cmd)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return out.String(), errb.String(), fmt.Errorf("本地命令超时（%s）", timeout)
	}
	return out.String(), errb.String(), err
}

func (m *Manager) runLocalCapture(bin string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	procutil.HideWindow(cmd)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return out.String(), errb.String(), fmt.Errorf("本地命令超时（15s）")
	}
	return out.String(), errb.String(), err
}

func (m *Manager) Status(sessionID, container string, fresh bool) Status {
	if container != "" && !validContainerName(container) {
		return Status{Installed: false}
	}
	key := keyOf(sessionID, container)
	if !fresh {
		m.mu.Lock()
		st, ok := m.cache[key]
		m.mu.Unlock()
		if ok {
			return st
		}
	}
	probe := func() (Status, error) {
		if container != "" {
			bin := m.containerRuntimeBinary(sessionID)
			if bin == "" {
				return Status{}, errors.New("未找到容器运行时")
			}
			var out string
			if sessionID == LocalTarget {
				o, _, err := m.runLocalCapture(bin, "exec", container, CtrBin, "version")
				if err != nil {
					return Status{}, err
				}
				out = o
			} else {
				client := m.clientFor(sessionID)
				if client == nil {
					return Status{}, errors.New("会话已断开")
				}
				cmd := shellQuoteAgent(bin) + " exec " + shellQuoteAgent(container) + " " + shellQuoteAgent(CtrBin) + " version 2>/dev/null || echo NOAGENT"
				res, err := sshsvc.RunCapture(client, cmd, 10*time.Second, 1<<20)
				if err != nil {
					return Status{}, err
				}
				out = res.Stdout
			}
			ver, ok := parseVersionJSON(out)
			if !ok {
				return Status{Installed: false}, nil
			}
			osArch := ""
			if infoOut, err := m.runtimeInfo(sessionID); err == nil {
				osArch = infoOut
			}
			return Status{Installed: true, Version: ver, OSArch: osArch}, nil
		}
		client := m.clientFor(sessionID)
		if client == nil {
			return Status{}, errors.New("会话已断开")
		}
		res, err := sshsvc.RunCapture(client, `/bin/sh -c '~/.dox/dox-agent version 2>/dev/null || echo NOAGENT'`, 10*time.Second, 1<<20)
		if err != nil {
			return Status{}, err
		}
		ver, ok := parseVersionJSON(res.Stdout)
		if !ok {
			return Status{Installed: false}, nil
		}
		osArch := ""
		if u, err := sshsvc.RunCapture(client, "uname -sm", 5*time.Second, 1<<20); err == nil {
			osArch = strings.TrimSpace(u.Stdout)
		}
		return Status{Installed: true, Version: ver, OSArch: osArch}, nil
	}
	st, err := probe()
	if err != nil {
		m.mu.Lock()
		delete(m.cache, key)
		m.mu.Unlock()
		return Status{Installed: false}
	}
	m.mu.Lock()
	m.cache[key] = st
	m.mu.Unlock()
	return st
}

func (m *Manager) runtimeInfo(sessionID string) (string, error) {
	if sessionID == LocalTarget {
		bin := m.containerRuntimeBinary(sessionID)
		if bin == "" {
			return "", errors.New("no runtime")
		}
		out, errb, err := m.runLocalCaptureTimeout(15*time.Second, bin, "info")
		if err != nil {
			return "", fmt.Errorf("%s", errorDetail(err, errb))
		}
		platform := parseInfoPlatform(out)
		if platform == "" {
			return "", errors.New("无法解析容器运行时的平台信息")
		}
		return platform, nil
	}
	client := m.clientFor(sessionID)
	if client == nil {
		return "", errors.New("会话已断开")
	}
	bin := m.containerRuntimeBinary(sessionID)
	if bin == "" {
		return "", errors.New("no runtime")
	}
	res, err := sshsvc.RunCapture(client, shellQuoteAgent(bin)+" info", 10*time.Second, 1<<20)
	if err != nil {
		return "", err
	}
	platform := parseInfoPlatform(res.Stdout)
	if platform == "" {
		return "", errors.New("无法解析容器运行时的平台信息")
	}
	return platform, nil
}

func parseInfoPlatform(out string) string {
	osName, arch := "", ""
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "OSType:") {
			osName = strings.TrimSpace(strings.TrimPrefix(l, "OSType:"))
		} else if strings.HasPrefix(l, "Architecture:") {
			arch = strings.TrimSpace(strings.TrimPrefix(l, "Architecture:"))
		}
	}
	if osName == "" || arch == "" {
		return ""
	}
	return osName + " " + arch
}

func (m *Manager) Install(sessionID, container string) (Status, error) {
	key := keyOf(sessionID, container)
	if container != "" && !validContainerName(container) {
		return Status{}, fmt.Errorf("容器名不合法：%q", container)
	}
	if container == "" && sessionID == LocalTarget {
		return Status{}, errors.New("本机宿主不支持 dox-agent")
	}
	var platformOS, arch string
	if container != "" {
		info, err := m.runtimeInfo(sessionID)
		if err != nil {
			return Status{}, fmt.Errorf("探测目标平台失败: %w", err)
		}
		fields := strings.Fields(info)
		if len(fields) < 2 {
			return Status{}, fmt.Errorf("无法解析目标平台信息：%s", info)
		}
		platformOS = strings.ToLower(fields[0])
		arch = archFromUname(fields[1])
		if arch == "" {
			arch = fields[1]
		}
	} else {
		client := m.clientFor(sessionID)
		if client == nil {
			return Status{}, errors.New("会话已断开")
		}
		res, err := sshsvc.RunCapture(client, "uname -sm", 5*time.Second, 1<<20)
		if err != nil {
			return Status{}, err
		}
		fields := strings.Fields(res.Stdout)
		if len(fields) < 2 {
			return Status{}, fmt.Errorf("无法解析远端平台信息：%s", strings.TrimSpace(res.Stdout))
		}
		platformOS = strings.ToLower(fields[0])
		arch = archFromUname(fields[1])
		if arch == "" {
			arch = fields[1]
		}
	}
	if platformOS != "linux" {
		return Status{}, fmt.Errorf("目标平台 %s 不支持：dox-agent 目前仅支持 Linux", platformOS)
	}
	binData, ok := m.opts.Assets[arch]
	if !ok || len(binData) == 0 {
		return Status{}, fmt.Errorf("没有随包携带 linux-%s 的 dox-agent", arch)
	}

	if container == "" {
		client := m.clientFor(sessionID)
		if client == nil {
			return Status{}, errors.New("会话已断开")
		}
		if _, err := sshsvc.RunCapture(client, `/bin/sh -c 'mkdir -p "$HOME/.dox"'`, 5*time.Second, 1<<20); err != nil {
			return Status{}, err
		}
		if m.opts.GetSFTP == nil {
			return Status{}, errors.New("SFTP 不可用")
		}
		sc, err := m.opts.GetSFTP(sessionID)
		if err != nil {
			return Status{}, err
		}
		tmpPath := path.Join(remoteHome(client), ".dox/dox-agent.tmp")
		f, err := sc.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return Status{}, err
		}
		if _, err := f.Write(binData); err != nil {
			_ = f.Close()
			return Status{}, err
		}
		if err := f.Close(); err != nil {
			return Status{}, err
		}
		script := "chmod 755 -- " + shellQuoteAgent(tmpPath) + " && mv -- " + shellQuoteAgent(tmpPath) + " \"$HOME/.dox/dox-agent\""
		cmd := "/bin/sh -c " + shellQuoteAgent(script)
		if _, err := sshsvc.RunCapture(client, cmd, 10*time.Second, 1<<20); err != nil {
			return Status{}, err
		}
	} else if sessionID == LocalTarget {
		bin := m.containerRuntimeBinary(sessionID)
		if bin == "" {
			return Status{}, errors.New("本机未找到容器运行时")
		}
		tmp, err := os.CreateTemp("", "dox-agent-*.bin")
		if err != nil {
			return Status{}, err
		}
		tmpPath := tmp.Name()
		defer os.Remove(tmpPath)
		if _, err := tmp.Write(binData); err != nil {
			_ = tmp.Close()
			return Status{}, err
		}
		// Default CreateTemp mode is 0600, and docker cp preserves it into
		// distroless images where chmod cannot be fixed afterwards.
		if err := tmp.Chmod(0o755); err != nil {
			_ = tmp.Close()
			return Status{}, err
		}
		if err := tmp.Close(); err != nil {
			return Status{}, err
		}
		if _, errb, err := m.runLocalCapture(bin, "cp", tmpPath, container+":"+CtrBin); err != nil {
			return Status{}, fmt.Errorf("写入容器失败: %s", strings.TrimSpace(errb))
		}
		if _, _, err := m.runLocalCapture(bin, "exec", container, "chmod", "755", CtrBin); err != nil {
			// distroless has no chmod; docker cp preserves mode 0644, so try exec bit via --chmod below if available
			_, _, _ = m.runLocalCapture(bin, "exec", container, CtrBin, "version")
		}
	} else {
		client := m.clientFor(sessionID)
		if client == nil {
			return Status{}, errors.New("会话已断开")
		}
		bin := m.containerRuntimeBinary(sessionID)
		if bin == "" {
			return Status{}, errors.New("未找到容器运行时")
		}
		if m.opts.GetSFTP == nil {
			return Status{}, errors.New("SFTP 不可用")
		}
		sc, err := m.opts.GetSFTP(sessionID)
		if err != nil {
			return Status{}, err
		}
		tmpPath := fmt.Sprintf("/tmp/dox-agent-%d.bin", time.Now().UnixNano())
		f, err := sc.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return Status{}, err
		}
		if _, err := f.Write(binData); err != nil {
			_ = f.Close()
			return Status{}, err
		}
		if err := f.Close(); err != nil {
			return Status{}, err
		}
		script := "chmod 755 -- " + shellQuoteAgent(tmpPath) + " && " + shellQuoteAgent(bin) +
			" cp -- " + shellQuoteAgent(tmpPath) + " " + shellQuoteAgent(container+":"+CtrBin) +
			"; rc=$?; rm -f -- " + shellQuoteAgent(tmpPath) + "; exit $rc"
		cmd := "/bin/sh -c " + shellQuoteAgent(script)
		if _, err := sshsvc.RunCapture(client, cmd, 60*time.Second, 1<<20); err != nil {
			return Status{}, err
		}
	}
	m.StopChannel(sessionID, container)
	m.mu.Lock()
	delete(m.cache, key)
	delete(m.uninstalled, key)
	m.mu.Unlock()
	st := m.Status(sessionID, container, true)
	if !st.Installed {
		return Status{}, errors.New("安装后校验失败：目标上无法运行 dox-agent version")
	}
	return st, nil
}

func (m *Manager) closeForUninstall(sessionID, container string) {
	key := keyOf(sessionID, container)
	for {
		m.mu.Lock()
		p := m.connecting[key]
		m.mu.Unlock()
		if p == nil {
			break
		}
		<-p.done
	}
	m.StopChannel(sessionID, container)
	m.mu.Lock()
	delete(m.portsOwn, key)
	delete(m.statsOwn, key)
	delete(m.fsDirs, key)
	delete(m.fsActive, key)
	delete(m.holders, key)
	delete(m.tunnelHandlers, key)
	delete(m.archiveHandlers, key)
	delete(m.tunnelIntents, key)
	delete(m.cache, key)
	m.mu.Unlock()
}

func (m *Manager) Uninstall(sessionID, container string) (Status, error) {
	if container != "" && !validContainerName(container) {
		return Status{Installed: false}, fmt.Errorf("容器名不合法：%q", container)
	}
	if container == "" && sessionID == LocalTarget {
		return Status{Installed: false}, errors.New("本机宿主不支持 dox-agent")
	}
	key := keyOf(sessionID, container)
	m.mu.Lock()
	m.tombstone[key] = true
	m.mu.Unlock()
	m.closeForUninstall(sessionID, container)
	succeeded := false
	defer func() {
		m.mu.Lock()
		delete(m.tombstone, key)
		delete(m.cache, key)
		if succeeded {
			m.uninstalled[key] = true
		}
		m.mu.Unlock()
	}()

	wrapErr := func(err error) error {
		return fmt.Errorf("卸载助手失败: %s", errorDetail(err))
	}

	if container == "" {
		client := m.clientFor(sessionID)
		if client == nil {
			return Status{Installed: false}, errors.New("会话已断开")
		}
		script := "\"$HOME/.dox/dox-agent\" uninstall"
		res, err := sshsvc.RunCapture(client, "/bin/sh -c "+shellQuoteAgent(script), 15*time.Second, 1<<20)
		if err != nil {
			if !unknownUninstall(err, res.Stderr+res.Stdout) {
				return Status{Installed: false}, fmt.Errorf("卸载助手失败: %s", errorDetail(err, res.Stderr, res.Stdout))
			}
		} else if !parseUninstallReceipt(res.Stdout) {
			return Status{Installed: false}, fmt.Errorf("卸载助手失败: 未收到卸载确认 (%s)", errorDetail(nil, res.Stdout, res.Stderr))
		}
		if _, err := sshsvc.RunCapture(client, `/bin/sh -c 'rm -rf -- "$HOME/.dox"'`, 15*time.Second, 1<<20); err != nil {
			return Status{Installed: false}, wrapErr(err)
		}
		succeeded = true
		return Status{Installed: false}, nil
	}

	bin := m.containerRuntimeBinary(sessionID)
	if bin == "" {
		return Status{Installed: false}, errors.New("本机未找到容器运行时")
	}
	if sessionID == LocalTarget {
		out, errb, err := m.runLocalCapture(bin, "exec", container, CtrBin, "uninstall")
		if err == nil {
			if !parseUninstallReceipt(out) {
				return Status{Installed: false}, fmt.Errorf("卸载助手失败: 未收到卸载确认 (%s)", errorDetail(nil, out, errb))
			}
		} else if unknownUninstall(err, out+" "+errb) {
			_, errb2, err2 := m.runLocalCapture(bin, "exec", container, "rm", "-f", "--", CtrBin)
			if err2 != nil {
				return Status{Installed: false}, wrapErr(fmt.Errorf("%s", errorDetail(err2, errb2)))
			}
		} else {
			return Status{Installed: false}, fmt.Errorf("卸载助手失败: %s", errorDetail(err, errb, out))
		}
		succeeded = true
		return Status{Installed: false}, nil
	}

	client := m.clientFor(sessionID)
	if client == nil {
		return Status{Installed: false}, errors.New("会话已断开")
	}
	run := func(inner string) (sshsvc.ExecResult, error) {
		cmd := "/bin/sh -c " + shellQuoteAgent(inner)
		return sshsvc.RunCapture(client, cmd, 20*time.Second, 1<<20)
	}
	execPrefix := shellQuoteAgent(bin) + " exec " + shellQuoteAgent(container) + " "
	res, err := run(execPrefix + shellQuoteAgent(CtrBin) + " uninstall")
	if err == nil {
		if !parseUninstallReceipt(res.Stdout) {
			return Status{Installed: false}, fmt.Errorf("卸载助手失败: 未收到卸载确认 (%s)", errorDetail(nil, res.Stdout, res.Stderr))
		}
	} else if unknownUninstall(err, res.Stderr+res.Stdout) {
		fallback, ferr := run(execPrefix + "rm -f -- " + shellQuoteAgent(CtrBin))
		if ferr != nil {
			return Status{Installed: false}, wrapErr(fmt.Errorf("%s", errorDetail(ferr, fallback.Stderr, fallback.Stdout)))
		}
	} else {
		return Status{Installed: false}, fmt.Errorf("卸载助手失败: %s", errorDetail(err, res.Stderr, res.Stdout))
	}
	succeeded = true
	return Status{Installed: false}, nil
}

func remoteHome(client *ssh.Client) string {
	res, err := sshsvc.RunCapture(client, `/bin/sh -c 'echo "$HOME"'`, 5*time.Second, 64*1024)
	if err != nil {
		return "/root"
	}
	h := strings.TrimSpace(res.Stdout)
	if h == "" {
		return "/root"
	}
	return h
}

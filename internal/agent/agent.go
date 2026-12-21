// Package agent drives the optional remote dox-agent over an SSH exec channel
// (or a local `docker exec -i` child process) using its NDJSON request/event
// protocol. It also handles opt-in install/status/uninstall of the agent binary.
package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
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
}

type response struct {
	result json.RawMessage
	err    error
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

	mu        sync.Mutex
	channels  map[string]*channel
	cache     map[string]Status
	portsOwn  map[string]int
	statsOwn  map[string]int
	fsDirs    map[string][]string
	fsActive  map[string]bool
	holders   map[string]int
	tombstone map[string]bool
}

func NewManager(opts Options) *Manager {
	return &Manager{
		opts:      opts,
		channels:  map[string]*channel{},
		cache:     map[string]Status{},
		portsOwn:  map[string]int{},
		statsOwn:  map[string]int{},
		fsDirs:    map[string][]string{},
		fsActive:  map[string]bool{},
		holders:   map[string]int{},
		tombstone: map[string]bool{},
	}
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
	m.mu.Unlock()

	ch, err := m.startChannel(sessionID, container)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if existing, ok := m.channels[key]; ok {
		select {
		case <-existing.closedCh:
		default:
			m.mu.Unlock()
			ch.close()
			return existing, nil
		}
	}
	m.channels[key] = ch
	m.mu.Unlock()
	return ch, nil
}

func (m *Manager) startChannel(sessionID, container string) (*channel, error) {
	var stdin io.WriteCloser
	var stdout io.Reader
	var closeFn func()

	if container == "" {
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
		if m.channels[c.key] == c {
			delete(m.channels, c.key)
		}
		m.mu.Unlock()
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
	delete(m.channels, key)
	m.mu.Unlock()
	if ch != nil {
		ch.close()
	}
}

// ---- subscriptions ----

func (m *Manager) maybeClose(key string) {
	m.mu.Lock()
	total := m.portsOwn[key] + m.statsOwn[key] + m.holders[key]
	if m.fsActive[key] {
		total++
	}
	if total > 0 {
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

func (m *Manager) WatchPorts(sessionID, container string) error {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	m.portsOwn[key]++
	m.mu.Unlock()
	if _, err := m.Call(sessionID, container, "watch_ports", map[string]any{"interval_ms": 3000}); err != nil {
		m.mu.Lock()
		if m.portsOwn[key] > 0 {
			m.portsOwn[key]--
		}
		zero := m.portsOwn[key] == 0 && m.statsOwn[key] == 0 && m.holders[key] == 0 && !m.fsActive[key]
		m.mu.Unlock()
		if zero {
			m.maybeClose(key)
		}
		return err
	}
	return nil
}

func (m *Manager) UnwatchPorts(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	if m.portsOwn[key] > 0 {
		m.portsOwn[key]--
	}
	m.mu.Unlock()
	m.maybeClose(key)
}

func (m *Manager) WatchStats(sessionID, container string) error {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	m.statsOwn[key]++
	m.mu.Unlock()
	if _, err := m.Call(sessionID, container, "watch_stats", map[string]any{"interval_ms": 3000}); err != nil {
		m.mu.Lock()
		if m.statsOwn[key] > 0 {
			m.statsOwn[key]--
		}
		zero := m.portsOwn[key] == 0 && m.statsOwn[key] == 0 && m.holders[key] == 0 && !m.fsActive[key]
		m.mu.Unlock()
		if zero {
			m.maybeClose(key)
		}
		return err
	}
	return nil
}

func (m *Manager) UnwatchStats(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	if m.statsOwn[key] > 0 {
		m.statsOwn[key]--
	}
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
		m.maybeClose(key)
		return err
	}
	if len(dirs) == 0 {
		m.maybeClose(key)
	}
	return nil
}

func (m *Manager) UnwatchFs(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	delete(m.fsDirs, key)
	was := m.fsActive[key]
	m.fsActive[key] = false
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
	m.holders[key]++
	m.mu.Unlock()
	if _, err := m.ensureChannel(sessionID, container); err != nil {
		m.mu.Lock()
		if m.holders[key] > 0 {
			m.holders[key]--
		}
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *Manager) Release(sessionID, container string) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	if m.holders[key] > 0 {
		m.holders[key]--
	}
	m.mu.Unlock()
	m.maybeClose(key)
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

func (m *Manager) runLocalCapture(bin string, args ...string) (string, string, error) {
	cmd := exec.Command(bin, args...)
	procutil.HideWindow(cmd)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

func (m *Manager) Status(sessionID, container string, fresh bool) Status {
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
				cmd := bin + " exec " + container + " " + CtrBin + " version 2>/dev/null || echo NOAGENT"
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
		out, _, err := m.runLocalCapture(bin, "info")
		if err != nil {
			return "", err
		}
		return parseInfoPlatform(out), nil
	}
	client := m.clientFor(sessionID)
	if client == nil {
		return "", errors.New("会话已断开")
	}
	bin := m.containerRuntimeBinary(sessionID)
	if bin == "" {
		return "", errors.New("no runtime")
	}
	res, err := sshsvc.RunCapture(client, bin+" info", 10*time.Second, 1<<20)
	if err != nil {
		return "", err
	}
	return parseInfoPlatform(res.Stdout), nil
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
	if osName == "" {
		osName = "linux"
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	return osName + " " + arch
}

func (m *Manager) Install(sessionID, container string) (Status, error) {
	key := keyOf(sessionID, container)
	var arch string
	if container != "" {
		info, err := m.runtimeInfo(sessionID)
		if err != nil {
			return Status{}, fmt.Errorf("探测目标平台失败: %w", err)
		}
		fields := strings.Fields(info)
		if len(fields) > 1 {
			arch = archFromUname(fields[1])
		}
	} else {
		client := m.clientFor(sessionID)
		if client == nil {
			return Status{}, errors.New("会话已断开")
		}
		res, err := sshsvc.RunCapture(client, "uname -m", 5*time.Second, 1<<20)
		if err != nil {
			return Status{}, err
		}
		arch = archFromUname(res.Stdout)
	}
	if arch == "" {
		arch = runtime.GOARCH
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
		cmd := fmt.Sprintf(`/bin/sh -c 'chmod 755 %s && mv %s ~/.dox/dox-agent'`, tmpPath, tmpPath)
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
		cmd := fmt.Sprintf(`/bin/sh -c 'chmod 755 %s && %s cp %s %s:%s; rc=$?; rm -f %s; exit $rc'`, tmpPath, bin, tmpPath, container, CtrBin, tmpPath)
		if _, err := sshsvc.RunCapture(client, cmd, 60*time.Second, 1<<20); err != nil {
			return Status{}, err
		}
	}
	m.StopChannel(sessionID, container)
	m.mu.Lock()
	delete(m.cache, key)
	m.mu.Unlock()
	st := m.Status(sessionID, container, true)
	if !st.Installed {
		return Status{}, errors.New("安装后校验失败：目标上无法运行 dox-agent version")
	}
	return st, nil
}

func (m *Manager) Uninstall(sessionID, container string) (Status, error) {
	key := keyOf(sessionID, container)
	m.mu.Lock()
	m.tombstone[key] = true
	m.mu.Unlock()
	m.StopChannel(sessionID, container)
	defer func() {
		m.mu.Lock()
		delete(m.tombstone, key)
		delete(m.cache, key)
		m.mu.Unlock()
	}()
	if container == "" {
		client := m.clientFor(sessionID)
		if client != nil {
			_, _ = sshsvc.RunCapture(client, `/bin/sh -c '~/.dox/dox-agent stop >/dev/null 2>&1 || true; rm -f ~/.dox/dox-agent ~/.dox/dox-agent.tmp'`, 10*time.Second, 1<<20)
		}
	} else if sessionID == LocalTarget {
		bin := m.containerRuntimeBinary(sessionID)
		if bin == "" {
			return Status{Installed: false}, errors.New("本机未找到容器运行时")
		}
		_, _, _ = m.runLocalCapture(bin, "exec", container, CtrBin, "uninstall")
		_, _, _ = m.runLocalCapture(bin, "exec", container, "rm", "-f", CtrBin)
	} else {
		client := m.clientFor(sessionID)
		if client != nil {
			bin := m.containerRuntimeBinary(sessionID)
			if bin != "" {
				_, _ = sshsvc.RunCapture(client, fmt.Sprintf(`/bin/sh -c '%s exec %s %s uninstall 2>/dev/null || true; %s exec %s rm -f %s 2>/dev/null || true'`, bin, container, CtrBin, bin, container, CtrBin), 10*time.Second, 1<<20)
			}
		}
	}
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

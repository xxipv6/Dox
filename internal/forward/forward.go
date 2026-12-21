// Package forward implements ssh -L / -R / -D style port forwarding over the
// managed SSH clients, mirroring Dox's ForwardManager semantics.
package forward

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

type Rule struct {
	ID              string `json:"id"`
	SessionID       string `json:"sessionId"`
	Type            string `json:"type"`
	ListenHost      string `json:"listenHost"`
	ListenPort      int    `json:"listenPort"`
	TargetHost      string `json:"targetHost"`
	TargetPort      int    `json:"targetPort"`
	Container       string `json:"container,omitempty"`
	OriginContainer string `json:"originContainer,omitempty"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
}

type Input struct {
	SessionID       string `json:"sessionId"`
	Type            string `json:"type"`
	ListenPort      int    `json:"listenPort"`
	TargetHost      string `json:"targetHost"`
	TargetPort      int    `json:"targetPort"`
	ListenHost      string `json:"listenHost"`
	Container       string `json:"container"`
	OriginContainer string `json:"originContainer"`
}

type Options struct {
	GetClient func(sessionID string) *ssh.Client
	Emit      func([]Rule)
	// Tunnel enables container forwarding through the container agent's
	// tunnel_* protocol (when set, takes precedence over the legacy hooks).
	Tunnel TunnelBackend
	// StartContainer handles rules with Container != "" when set.
	StartContainer func(rule *Rule) error
	StopContainer  func(rule *Rule) error
}

type internalRule struct {
	Rule
	mu        sync.Mutex
	listener  net.Listener
	conns     map[net.Conn]struct{}
	stopped   chan struct{}
	stopOnce  sync.Once
	container bool
}

type Manager struct {
	opts    Options
	tunnels *containerTunnels
	mu      sync.Mutex
	rules   map[string]*internalRule
	order   []string
}

func NewManager(opts Options) *Manager {
	m := &Manager{opts: opts, rules: map[string]*internalRule{}}
	if opts.Tunnel != nil {
		m.tunnels = newContainerTunnels(opts.Tunnel)
	}
	return m
}

func (r *internalRule) public() Rule {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := r.Rule
	cp.ID = r.ID
	return cp
}

func (m *Manager) List() []Rule {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Rule, 0, len(m.order))
	for _, id := range m.order {
		if r, ok := m.rules[id]; ok {
			out = append(out, r.public())
		}
	}
	if out == nil {
		out = []Rule{}
	}
	return out
}

func (m *Manager) emit() {
	if m.opts.Emit != nil {
		m.opts.Emit(m.List())
	}
}

func (m *Manager) setStatus(r *internalRule, status, errMsg string) {
	r.mu.Lock()
	r.Status = status
	r.Error = errMsg
	r.mu.Unlock()
}

func validContainerTarget(name string) bool {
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

func (m *Manager) Add(in Input) (Rule, error) {
	if in.Container != "" && !validContainerTarget(in.Container) {
		return Rule{}, fmt.Errorf("容器名不合法：%q", in.Container)
	}
	if in.OriginContainer != "" && !validContainerTarget(in.OriginContainer) {
		return Rule{}, fmt.Errorf("容器名不合法：%q", in.OriginContainer)
	}
	if in.Container != "" && in.Type == "socks" {
		return Rule{}, errors.New("容器转发不支持 SOCKS5")
	}
	if in.Type != "local" && in.Type != "remote" && in.Type != "socks" {
		return Rule{}, fmt.Errorf("未知转发类型: %s", in.Type)
	}
	if in.ListenPort <= 0 || in.ListenPort >= 65536 {
		return Rule{}, fmt.Errorf("监听端口无效: %d", in.ListenPort)
	}
	if in.Type != "socks" && (in.TargetHost == "" || in.TargetPort <= 0 || in.TargetPort >= 65536) {
		return Rule{}, errors.New("目标地址或端口无效")
	}
	var client *ssh.Client
	if in.Container == "" {
		if m.opts.GetClient == nil {
			return Rule{}, errors.New("会话不存在或已断开")
		}
		client = m.opts.GetClient(in.SessionID)
		if client == nil {
			return Rule{}, errors.New("会话不存在或已断开")
		}
	} else if m.tunnels == nil && m.opts.StartContainer == nil {
		return Rule{}, errors.New("容器转发依赖容器通道，暂不可用")
	}
	listenHost := in.ListenHost
	if listenHost == "" {
		listenHost = "127.0.0.1"
	}
	r := &internalRule{Rule: Rule{
		ID:              uuid.NewString(),
		SessionID:       in.SessionID,
		Type:            in.Type,
		ListenHost:      listenHost,
		ListenPort:      in.ListenPort,
		TargetHost:      in.TargetHost,
		TargetPort:      in.TargetPort,
		Container:       in.Container,
		OriginContainer: in.OriginContainer,
		Status:          "stopped",
	}}
	m.mu.Lock()
	m.rules[r.ID] = r
	m.order = append(m.order, r.ID)
	m.mu.Unlock()

	var err error
	if r.Container != "" {
		if m.tunnels != nil {
			err = m.tunnels.start(r.Rule)
		} else if m.opts.StartContainer == nil {
			err = errors.New("容器转发依赖容器通道，暂不可用")
		} else {
			err = m.opts.StartContainer(&r.Rule)
		}
	} else {
		switch r.Type {
		case "local":
			err = m.startLocal(r, client)
		case "socks":
			err = m.startSocks(r)
		default:
			err = m.startRemote(r, client)
		}
	}
	if err != nil {
		m.setStatus(r, "error", err.Error())
	} else {
		m.setStatus(r, "active", "")
	}
	m.emit()
	return r.public(), nil
}

func (m *Manager) Remove(id string) {
	m.mu.Lock()
	r := m.rules[id]
	if r == nil {
		m.mu.Unlock()
		return
	}
	delete(m.rules, id)
	for i, oid := range m.order {
		if oid == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	m.stop(r)
	m.emit()
}

func (m *Manager) RemoveByContainer(sessionID, container string) {
	m.mu.Lock()
	var mine []*internalRule
	var keep []string
	for _, id := range m.order {
		r := m.rules[id]
		if r == nil {
			continue
		}
		owner := r.Container
		if owner == "" {
			owner = r.OriginContainer
		}
		if r.SessionID == sessionID && owner == container {
			mine = append(mine, r)
			delete(m.rules, id)
		} else {
			keep = append(keep, id)
		}
	}
	m.order = keep
	m.mu.Unlock()
	for _, r := range mine {
		m.stop(r)
	}
	if len(mine) > 0 {
		m.emit()
	}
}

func (m *Manager) StopBySession(sessionID string) {
	m.mu.Lock()
	var targets []*internalRule
	for _, r := range m.rules {
		if r.Type == "socks" {
			continue
		}
		r.mu.Lock()
		if r.SessionID == sessionID && r.Status == "active" {
			r.mu.Unlock()
			targets = append(targets, r)
			continue
		}
		r.mu.Unlock()
	}
	m.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	for _, r := range targets {
		m.stop(r)
		m.setStatus(r, "stopped", "")
	}
	m.emit()
}

func (m *Manager) RestartBySession(sessionID string) {
	if m.opts.GetClient == nil {
		return
	}
	client := m.opts.GetClient(sessionID)
	if client == nil {
		return
	}
	m.mu.Lock()
	var pending []*internalRule
	for _, r := range m.rules {
		if r.SessionID == sessionID {
			r.mu.Lock()
			st := r.Status
			r.mu.Unlock()
			if st != "active" {
				pending = append(pending, r)
			}
		}
	}
	m.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	for _, r := range pending {
		var err error
		if r.Container != "" {
			if m.tunnels != nil {
				err = m.tunnels.start(r.Rule)
			} else if m.opts.StartContainer == nil {
				err = errors.New("容器转发依赖容器通道，暂不可用")
			} else {
				err = m.opts.StartContainer(&r.Rule)
			}
		} else {
			switch r.Type {
			case "local":
				err = m.startLocal(r, client)
			case "remote":
				err = m.startRemote(r, client)
			case "socks":
				// SOCKS resolves the client per connection; nothing to restart.
			}
		}
		if err != nil {
			m.setStatus(r, "error", err.Error())
		} else {
			m.setStatus(r, "active", "")
		}
	}
	m.emit()
}

func (m *Manager) Close() {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	for _, id := range ids {
		m.Remove(id)
	}
}

func (m *Manager) stop(r *internalRule) {
	if r.Container != "" {
		if m.tunnels != nil {
			m.tunnels.stop(r.Rule)
		} else if m.opts.StopContainer != nil {
			_ = m.opts.StopContainer(&r.Rule)
		}
		return
	}
	r.mu.Lock()
	l := r.listener
	conns := r.conns
	r.listener = nil
	r.conns = nil
	r.mu.Unlock()
	if l != nil {
		_ = l.Close()
	}
	for c := range conns {
		_ = c.Close()
	}
	_ = conns
	// Closing all listeners/channels above is enough for net.Listen; remote
	// listeners are closed via listener.Close() as well.
	time.Sleep(10 * time.Millisecond)
}

func (m *Manager) startLocal(r *internalRule, client *ssh.Client) error {
	addr := net.JoinHostPort(r.ListenHost, strconv.Itoa(r.ListenPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.listener = ln
	r.conns = map[net.Conn]struct{}{}
	r.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			if r.conns != nil {
				r.conns[conn] = struct{}{}
			}
			r.mu.Unlock()
			go func() {
				defer func() {
					_ = conn.Close()
					r.mu.Lock()
					delete(r.conns, conn)
					r.mu.Unlock()
				}()
				cur := m.currentClient(r.SessionID, client)
				if cur == nil {
					return
				}
				remote, err := cur.Dial("tcp", net.JoinHostPort(r.TargetHost, strconv.Itoa(r.TargetPort)))
				if err != nil {
					return
				}
				defer remote.Close()
				pipeBoth(conn, remote)
			}()
		}
	}()
	return nil
}

func (m *Manager) currentClient(sessionID string, fallback *ssh.Client) *ssh.Client {
	if m.opts.GetClient != nil {
		if c := m.opts.GetClient(sessionID); c != nil {
			return c
		}
	}
	return fallback
}

func (m *Manager) startSocks(r *internalRule) error {
	addr := net.JoinHostPort(r.ListenHost, strconv.Itoa(r.ListenPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.listener = ln
	r.conns = map[net.Conn]struct{}{}
	r.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			if r.conns != nil {
				r.conns[conn] = struct{}{}
			}
			r.mu.Unlock()
			go func() {
				defer func() {
					_ = conn.Close()
					r.mu.Lock()
					delete(r.conns, conn)
					r.mu.Unlock()
				}()
				m.handleSocks(conn, r)
			}()
		}
	}()
	return nil
}

func (m *Manager) handleSocks(conn net.Conn, r *internalRule) {
	br := make([]byte, 2)
	if _, err := io.ReadFull(conn, br); err != nil || br[0] != 5 {
		return
	}
	nMethods := int(br[1])
	methods := make([]byte, nMethods)
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil || req[0] != 5 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		addr := make([]byte, 4)
		if _, err := io.ReadFull(conn, addr); err != nil {
			return
		}
		host = net.IP(addr).String()
	case 3:
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenBuf); err != nil {
			return
		}
		dom := make([]byte, int(lenBuf[0]))
		if _, err := io.ReadFull(conn, dom); err != nil {
			return
		}
		host = string(dom)
	case 4:
		addr := make([]byte, 16)
		if _, err := io.ReadFull(conn, addr); err != nil {
			return
		}
		host = net.IP(addr).String()
	default:
		_, _ = conn.Write([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBuf); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(portBuf))
	reject := func(code byte) {
		_, _ = conn.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	}
	if req[1] != 1 {
		reject(7)
		return
	}
	var client *ssh.Client
	if m.opts.GetClient != nil {
		client = m.opts.GetClient(r.SessionID)
	}
	if client == nil {
		reject(1)
		return
	}
	remote, err := client.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		reject(5)
		return
	}
	defer remote.Close()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	pipeBoth(conn, remote)
}

func (m *Manager) startRemote(r *internalRule, client *ssh.Client) error {
	addr := net.JoinHostPort(r.ListenHost, strconv.Itoa(r.ListenPort))
	ln, err := client.Listen("tcp", addr)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.listener = ln
	r.conns = map[net.Conn]struct{}{}
	r.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			if r.conns != nil {
				r.conns[conn] = struct{}{}
			}
			r.mu.Unlock()
			go func() {
				defer func() {
					_ = conn.Close()
					r.mu.Lock()
					delete(r.conns, conn)
					r.mu.Unlock()
				}()
				target, err := net.DialTimeout("tcp", net.JoinHostPort(r.TargetHost, strconv.Itoa(r.TargetPort)), 10*time.Second)
				if err != nil {
					return
				}
				defer target.Close()
				pipeBoth(conn, target)
			}()
		}
	}()
	return nil
}

func pipeBoth(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}

// ParseInputJSON is a convenience for tests.
func ParseInputJSON(raw map[string]any) Input {
	getStr := func(k string) string {
		if v, ok := raw[k].(string); ok {
			return v
		}
		return ""
	}
	getInt := func(k string) int {
		if v, ok := raw[k].(float64); ok {
			return int(v)
		}
		return 0
	}
	return Input{
		SessionID: getStr("sessionId"), Type: getStr("type"),
		ListenHost: getStr("listenHost"), ListenPort: getInt("listenPort"),
		TargetHost: getStr("targetHost"), TargetPort: getInt("targetPort"),
		Container: getStr("container"), OriginContainer: getStr("originContainer"),
	}
}

var _ = strings.TrimSpace

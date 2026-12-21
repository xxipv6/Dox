package forward

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTunnelBackend struct {
	mu        sync.Mutex
	installed bool
	version   string
	handler   func(map[string]any)
	intents   map[string]string
	targets   map[string]net.Conn // "ruleID:connID" -> fake agent target socket
	replies   chan string
	calls     []string
}

func newFakeTunnelBackend() *fakeTunnelBackend {
	return &fakeTunnelBackend{
		installed: true,
		version:   "0.9.6",
		intents:   map[string]string{},
		targets:   map[string]net.Conn{},
		replies:   make(chan string, 16),
	}
}

func (f *fakeTunnelBackend) emit(ev map[string]any) {
	f.mu.Lock()
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		h(ev)
	}
}

func (f *fakeTunnelBackend) TunnelStatus(sessionID, container string) (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.installed, f.version
}

func (f *fakeTunnelBackend) SetTunnelHandler(sessionID, container string, cb func(ev map[string]any)) {
	f.mu.Lock()
	f.handler = cb
	f.mu.Unlock()
}

func (f *fakeTunnelBackend) AddTunnelIntent(sessionID, container, ruleID, listenAddr string) {
	f.mu.Lock()
	f.intents[ruleID+"@"+sessionID+"::"+container] = listenAddr
	f.mu.Unlock()
}

func (f *fakeTunnelBackend) RemoveTunnelIntent(sessionID, container, ruleID string) {
	f.mu.Lock()
	delete(f.intents, ruleID+"@"+sessionID+"::"+container)
	f.mu.Unlock()
}

func (f *fakeTunnelBackend) TunnelCall(sessionID, container, method string, params any) (json.RawMessage, error) {
	f.mu.Lock()
	f.calls = append(f.calls, method)
	f.mu.Unlock()
	p, _ := params.(map[string]any)
	switch method {
	case "tunnel_connect":
		id, _ := p["id"].(string)
		conn := toUint64(p["conn"])
		targetAddr, _ := p["target_addr"].(string)
		key := id + ":" + strconv.FormatUint(conn, 10)
		tc, err := net.DialTimeout("tcp", targetAddr, 3*time.Second)
		if err != nil {
			f.emit(map[string]any{"id": id, "conn": conn, "op": "close", "err": err.Error()})
			return json.RawMessage(`{"ok":true}`), nil
		}
		f.mu.Lock()
		f.targets[key] = tc
		f.mu.Unlock()
		f.emit(map[string]any{"id": id, "conn": conn, "op": "open"})
		go f.pumpReplies(tc, id, conn)
		return json.RawMessage(`{"ok":true}`), nil
	case "tunnel_start":
		id, _ := p["id"].(string)
		if f.replies != nil {
			// 模拟容器内来了一个连接：open 帧，随后送入数据，最后 close
			conn := uint64(1)
			f.emit(map[string]any{"id": id, "conn": conn, "op": "open"})
			f.emit(map[string]any{"id": id, "conn": conn, "op": "data", "data": base64.StdEncoding.EncodeToString([]byte("ping-r"))})
		}
		return json.RawMessage(`{"listening":true}`), nil
	case "tunnel_data":
		id, _ := p["id"].(string)
		conn := toUint64(p["conn"])
		raw, _ := base64.StdEncoding.DecodeString(p["data"].(string))
		f.mu.Lock()
		tc := f.targets[id+":"+strconv.FormatUint(conn, 10)]
		f.mu.Unlock()
		if tc != nil {
			_, _ = tc.Write(raw)
		} else {
			select {
			case f.replies <- string(raw):
			default:
			}
		}
		return json.RawMessage(`{"ok":true}`), nil
	case "tunnel_close":
		id, _ := p["id"].(string)
		if rawConn, ok := p["conn"]; ok && rawConn != nil {
			conn := toUint64(rawConn)
			key := id + ":" + strconv.FormatUint(conn, 10)
			f.mu.Lock()
			tc := f.targets[key]
			delete(f.targets, key)
			f.mu.Unlock()
			if tc != nil {
				_ = tc.Close()
			}
		} else {
			f.mu.Lock()
			for key, tc := range f.targets {
				if strings.HasPrefix(key, id+":") {
					_ = tc.Close()
					delete(f.targets, key)
				}
			}
			f.mu.Unlock()
		}
		return json.RawMessage(`{"ok":true}`), nil
	}
	return json.RawMessage(`{}`), nil
}

func (f *fakeTunnelBackend) pumpReplies(tc net.Conn, id string, conn uint64) {
	buf := make([]byte, 32*1024)
	for {
		n, err := tc.Read(buf)
		if n > 0 {
			f.emit(map[string]any{
				"id": id, "conn": conn, "op": "data",
				"data": base64.StdEncoding.EncodeToString(buf[:n]),
			})
		}
		if err != nil {
			if err == io.EOF {
				f.emit(map[string]any{"id": id, "conn": conn, "op": "close"})
			}
			return
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func startEchoServer(t *testing.T) (int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						_, _ = c.Write(append([]byte("echo:"), buf[:n]...))
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

func waitRuleActive(t *testing.T, m *Manager, id string) Rule {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range m.List() {
			if r.ID == id && r.Status == "active" {
				return r
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("rule %s not active: %+v", id, m.List())
	return Rule{}
}

func TestContainerTunnelLocalAndRemote(t *testing.T) {
	targetPort, stopEcho := startEchoServer(t)
	defer stopEcho()
	fake := newFakeTunnelBackend()
	m := NewManager(Options{Tunnel: fake})
	defer m.Close()

	// -L: local listener -> fake agent tunnel_connect -> target echo
	lPort := freePort(t)
	ruleL, err := m.Add(Input{
		SessionID: "s1", Type: "local", ListenHost: "127.0.0.1", ListenPort: lPort,
		TargetHost: "127.0.0.1", TargetPort: targetPort, Container: "ctr",
	})
	if err != nil {
		t.Fatalf("Add local: %v", err)
	}
	waitRuleActive(t, m, ruleL.ID)
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(lPort)), 3*time.Second)
	if err != nil {
		t.Fatalf("dial local forward: %v", err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read via -L: %v", err)
	}
	if got := string(buf[:n]); got != "echo:ping" {
		t.Fatalf("-L response = %q", got)
	}
	// 半关本地写侧：agent close 帧 -> flush -> 连接关闭
	_ = conn.Close()

	// -R: fake emits open/data from "container"; manager dials target; replies go back as tunnel_data
	rPort := freePort(t)
	ruleR, err := m.Add(Input{
		SessionID: "s1", Type: "remote", ListenHost: "127.0.0.1", ListenPort: rPort,
		TargetHost: "127.0.0.1", TargetPort: targetPort, Container: "ctr",
	})
	if err != nil {
		t.Fatalf("Add remote: %v", err)
	}
	waitRuleActive(t, m, ruleR.ID)
	select {
	case reply := <-fake.replies:
		if reply != "echo:ping-r" {
			t.Fatalf("-R reply = %q", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no -R reply routed back to agent")
	}

	// stop/removal should close local listener and call tunnel_close + drop intent
	m.Remove(ruleL.ID)
	m.Remove(ruleR.ID)
	if _, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(lPort)), 200*time.Millisecond); err == nil {
		t.Fatal("local listener still accepting after Remove")
	}
	fake.mu.Lock()
	intents := len(fake.intents)
	hasClose := 0
	for _, c := range fake.calls {
		if c == "tunnel_close" {
			hasClose++
		}
	}
	fake.mu.Unlock()
	if intents != 0 || hasClose == 0 {
		t.Fatalf("cleanup incomplete: intents=%d tunnel_close=%d", intents, hasClose)
	}
}

func TestContainerTunnelRequiresAgentVersion(t *testing.T) {
	fake := newFakeTunnelBackend()
	fake.installed = false
	m := NewManager(Options{Tunnel: fake})
	rule, err := m.Add(Input{
		SessionID: "s1", Type: "local", ListenHost: "127.0.0.1", ListenPort: freePort(t),
		TargetHost: "127.0.0.1", TargetPort: 1, Container: "ctr",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rule.Status != "error" || !strings.Contains(rule.Error, "助手") {
		t.Fatalf("missing-agent rule = %+v", rule)
	}
	fake.installed = true
	fake.version = "0.8.0"
	rule, err = m.Add(Input{
		SessionID: "s1", Type: "local", ListenHost: "127.0.0.1", ListenPort: freePort(t),
		TargetHost: "127.0.0.1", TargetPort: 1, Container: "ctr",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rule.Status != "error" || !strings.Contains(rule.Error, "过旧") {
		t.Fatalf("old-agent rule = %+v", rule)
	}
}

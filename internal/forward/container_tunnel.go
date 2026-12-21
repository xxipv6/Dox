package forward

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TunnelBackend is the subset of the remote-agent manager needed by container
// port forwarding (mirrors Electron's ContainerTunnelManager dependency on
// AgentManager). Implemented in package main on top of internal/agent.
type TunnelBackend interface {
	TunnelStatus(sessionID, container string) (installed bool, version string)
	TunnelCall(sessionID, container, method string, params any) (json.RawMessage, error)
	SetTunnelHandler(sessionID, container string, cb func(ev map[string]any))
	AddTunnelIntent(sessionID, container, ruleID, listenAddr string)
	RemoveTunnelIntent(sessionID, container, ruleID string)
}

const (
	tunnelMinAgentVersion = "0.8.1"
	tunnelWriteQueueCap   = 512 // ~16MB at 32KB chunks; overflow drops the connection
	tunnelDialTimeout     = 10 * time.Second
	tunnelGraceCloseDelay = 10 * time.Second
)

func agentVersionOlder(a, b string) bool {
	parse := func(s string) [3]int {
		var out [3]int
		parts := strings.Split(strings.TrimSpace(s), ".")
		for i := 0; i < 3 && i < len(parts); i++ {
			n, _ := strconv.Atoi(parts[i])
			out[i] = n
		}
		return out
	}
	pa, pb := parse(a), parse(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

type tunnelTarget struct {
	sessionID  string
	container  string
	targetHost string
	targetPort int
	listenHost string
	listenPort int
}

type tunnelWriteJob struct {
	data       []byte
	closeAfter bool
}

type tunnelConn struct {
	ct      *containerTunnels
	key     string
	ruleID  string
	connID  uint64
	target  tunnelTarget
	writeCh chan tunnelWriteJob
	done    chan struct{}
	once    sync.Once
	endOnce sync.Once
	mu      sync.Mutex
	sock    net.Conn
	ended   bool
	created bool // true when the local app side initiated (tunnel_connect)
}

type containerTunnels struct {
	backend TunnelBackend

	mu         sync.Mutex
	conns      map[string]*tunnelConn
	targets    map[string]tunnelTarget
	byAgentKey map[string]map[string]bool
	servers    map[string]net.Listener
	nextConn   uint64
}

func newContainerTunnels(backend TunnelBackend) *containerTunnels {
	return &containerTunnels{
		backend:    backend,
		conns:      map[string]*tunnelConn{},
		targets:    map[string]tunnelTarget{},
		byAgentKey: map[string]map[string]bool{},
		servers:    map[string]net.Listener{},
	}
}

func agentKeyOf(sessionID, container string) string {
	return sessionID + "::" + container
}

func (ct *containerTunnels) start(rule Rule) error {
	if rule.Container == "" {
		return errors.New("容器转发缺少容器名")
	}
	installed, version := ct.backend.TunnelStatus(rule.SessionID, rule.Container)
	if !installed || version == "" {
		return errors.New("容器里没有助手：侧栏「远程助手」先「安装到容器」")
	}
	if agentVersionOlder(version, tunnelMinAgentVersion) {
		return fmt.Errorf("容器助手 v%s 过旧，转发需要 v%s（升级后再试）", version, tunnelMinAgentVersion)
	}
	akey := agentKeyOf(rule.SessionID, rule.Container)
	target := tunnelTarget{
		sessionID:  rule.SessionID,
		container:  rule.Container,
		targetHost: rule.TargetHost,
		targetPort: rule.TargetPort,
		listenHost: rule.ListenHost,
		listenPort: rule.ListenPort,
	}

	ct.mu.Lock()
	ct.targets[rule.ID] = target
	set := ct.byAgentKey[akey]
	if set == nil {
		set = map[string]bool{}
		ct.byAgentKey[akey] = set
	}
	set[rule.ID] = true
	ct.mu.Unlock()

	ct.backend.SetTunnelHandler(rule.SessionID, rule.Container, func(ev map[string]any) {
		ct.onTunnelEvent(akey, ev)
	})
	ct.backend.AddTunnelIntent(rule.SessionID, rule.Container, rule.ID, fmt.Sprintf("%s:%d", rule.ListenHost, rule.ListenPort))

	if rule.Type == "local" {
		if err := ct.startLocalServer(rule, target); err != nil {
			ct.stop(rule)
			return err
		}
		return nil
	}

	// 容器 -R：容器内监听（幂等口径：先关同名隧道再开）
	_, _ = ct.backend.TunnelCall(target.sessionID, target.container, "tunnel_close", map[string]any{"id": rule.ID})
	addr := net.JoinHostPort(rule.ListenHost, strconv.Itoa(rule.ListenPort))
	if _, err := ct.backend.TunnelCall(target.sessionID, target.container, "tunnel_start", map[string]any{
		"id":          rule.ID,
		"listen_addr": addr,
	}); err != nil {
		ct.stop(rule)
		return err
	}
	return nil
}

func (ct *containerTunnels) startLocalServer(rule Rule, target tunnelTarget) error {
	addr := net.JoinHostPort(rule.ListenHost, strconv.Itoa(rule.ListenPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	ct.mu.Lock()
	ct.servers[rule.ID] = ln
	ct.mu.Unlock()
	go func() {
		for {
			sock, err := ln.Accept()
			if err != nil {
				return
			}
			ct.onLocalConn(rule.ID, target, sock)
		}
	}()
	return nil
}

func (ct *containerTunnels) onLocalConn(ruleID string, target tunnelTarget, sock net.Conn) {
	ct.mu.Lock()
	ct.nextConn++
	connID := ct.nextConn
	ct.mu.Unlock()
	key := fmt.Sprintf("%s:%d", ruleID, connID)
	c := &tunnelConn{
		ct:      ct,
		key:     key,
		ruleID:  ruleID,
		connID:  connID,
		target:  target,
		writeCh: make(chan tunnelWriteJob, tunnelWriteQueueCap),
		done:    make(chan struct{}),
		sock:    sock,
		created: true,
	}
	ct.mu.Lock()
	ct.conns[key] = c
	ct.mu.Unlock()
	// 先发 tunnel_connect 再开始泵本地 socket：保证 data 帧不会抢在拨号
	// 请求之前到达容器助手而丢失（本地 TCP 缓冲会暂存这段时间的写入）。
	go func() {
		_, err := ct.backend.TunnelCall(target.sessionID, target.container, "tunnel_connect", map[string]any{
			"id":          ruleID,
			"conn":        connID,
			"target_addr": net.JoinHostPort(target.targetHost, strconv.Itoa(target.targetPort)),
		})
		if err != nil {
			c.close(true)
			return
		}
		c.startPumps()
	}()
}

func (c *tunnelConn) startPumps() {
	c.mu.Lock()
	sock := c.sock
	c.mu.Unlock()
	if sock == nil {
		return
	}
	// local socket -> agent tunnel_data（同步 RPC 保留顺序并形成自然背压）
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := sock.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				_, cerr := c.ct.backend.TunnelCall(c.target.sessionID, c.target.container, "tunnel_data", map[string]any{
					"id":   c.ruleID,
					"conn": c.connID,
					"data": base64.StdEncoding.EncodeToString(chunk),
				})
				if cerr != nil {
					c.close(true)
					return
				}
			}
			if err != nil {
				c.close(true)
				return
			}
		}
	}()
	// agent tunnel_data -> local socket（有界队列；满则断流保全局）
	go func() {
		for {
			select {
			case <-c.done:
				return
			case job := <-c.writeCh:
				if len(job.data) > 0 {
					if _, err := writeAll(sock, job.data); err != nil {
						c.close(true)
						return
					}
				}
				if job.closeAfter {
					if cw, ok := sock.(interface{ CloseWrite() error }); ok {
						_ = cw.CloseWrite()
					}
					timer := time.AfterFunc(tunnelGraceCloseDelay, func() { c.close(true) })
					_ = timer
					return
				}
			}
		}
	}()
}

func writeAll(w io.Writer, data []byte) (int, error) {
	total := 0
	for len(data) > 0 {
		n, err := w.Write(data)
		total += n
		if err != nil {
			return total, err
		}
		data = data[n:]
	}
	return total, nil
}

// enqueue buffers data from the agent for the local socket without blocking the
// agent read loop. Queue overflow means the local side is not reading, so the
// connection is dropped to bound memory.
func (c *tunnelConn) enqueue(data []byte) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	select {
	case <-c.done:
	case c.writeCh <- tunnelWriteJob{data: data}:
	default:
		c.close(true)
	}
}

// end flushes queued data and half-closes the local socket so short-lived
// open/data/close sequences from the container are not truncated.
func (c *tunnelConn) end() {
	c.endOnce.Do(func() {
		c.mu.Lock()
		c.ended = true
		c.mu.Unlock()
		select {
		case <-c.done:
		case c.writeCh <- tunnelWriteJob{closeAfter: true}:
		default:
			c.close(true)
		}
	})
}

func (c *tunnelConn) close(notify bool) {
	c.once.Do(func() {
		close(c.done)
		c.mu.Lock()
		sock := c.sock
		c.mu.Unlock()
		if sock != nil {
			_ = sock.Close()
		}
		ct := c.ct
		ct.mu.Lock()
		if ct.conns[c.key] == c {
			delete(ct.conns, c.key)
		}
		ct.mu.Unlock()
		if notify {
			params := map[string]any{"id": c.ruleID, "conn": c.connID}
			go func() {
				_, _ = ct.backend.TunnelCall(c.target.sessionID, c.target.container, "tunnel_close", params)
			}()
		}
	})
}

func (ct *containerTunnels) stop(rule Rule) {
	ct.mu.Lock()
	target, had := ct.targets[rule.ID]
	delete(ct.targets, rule.ID)
	akey := agentKeyOf(target.sessionID, target.container)
	clearHandler := false
	if had {
		if set := ct.byAgentKey[akey]; set != nil {
			delete(set, rule.ID)
			if len(set) == 0 {
				delete(ct.byAgentKey, akey)
				clearHandler = true
			}
		}
	}
	ln := ct.servers[rule.ID]
	delete(ct.servers, rule.ID)
	ct.mu.Unlock()

	if clearHandler {
		ct.backend.SetTunnelHandler(target.sessionID, target.container, nil)
	}
	if had {
		if ln != nil {
			_ = ln.Close()
		}
		_, _ = ct.backend.TunnelCall(target.sessionID, target.container, "tunnel_close", map[string]any{"id": rule.ID})
		ct.backend.RemoveTunnelIntent(target.sessionID, target.container, rule.ID)
	}
	ct.destroyRuleConns(rule.ID, false)
}

func (ct *containerTunnels) destroyRuleConns(ruleID string, notify bool) {
	prefix := ruleID + ":"
	ct.mu.Lock()
	var list []*tunnelConn
	for key, c := range ct.conns {
		if strings.HasPrefix(key, prefix) {
			list = append(list, c)
		}
	}
	ct.mu.Unlock()
	for _, c := range list {
		c.close(notify)
	}
}

func (ct *containerTunnels) onTunnelEvent(akey string, ev map[string]any) {
	if closed, _ := ev["closed"].(bool); closed {
		ct.mu.Lock()
		ids := make([]string, 0)
		for id := range ct.byAgentKey[akey] {
			ids = append(ids, id)
		}
		ct.mu.Unlock()
		for _, id := range ids {
			ct.destroyRuleConns(id, false)
		}
		return
	}
	id, _ := ev["id"].(string)
	if id == "" {
		return
	}
	ct.mu.Lock()
	target, ok := ct.targets[id]
	ct.mu.Unlock()
	if !ok {
		return
	}
	connNum := toUint64(ev["conn"])
	key := fmt.Sprintf("%s:%d", id, connNum)
	op, _ := ev["op"].(string)

	switch op {
	case "open":
		// -L 模式的 open 帧是容器内拨号成功的确认：socket 早已在表里
		if connNum == 0 {
			return
		}
		ct.mu.Lock()
		_, exists := ct.conns[key]
		ct.mu.Unlock()
		if exists {
			return
		}
		// -R 模式：容器里来了新连接 → 本机拨目标；先占位缓冲早到的 data 帧
		c := &tunnelConn{
			ct:      ct,
			key:     key,
			ruleID:  id,
			connID:  connNum,
			target:  target,
			writeCh: make(chan tunnelWriteJob, tunnelWriteQueueCap),
			done:    make(chan struct{}),
		}
		ct.mu.Lock()
		ct.conns[key] = c
		ct.mu.Unlock()
		go func() {
			sock, err := net.DialTimeout("tcp", net.JoinHostPort(target.targetHost, strconv.Itoa(target.targetPort)), tunnelDialTimeout)
			if err != nil {
				c.close(true)
				return
			}
			c.mu.Lock()
			select {
			case <-c.done:
				c.mu.Unlock()
				_ = sock.Close()
				return
			default:
			}
			c.sock = sock
			c.mu.Unlock()
			c.startPumps()
		}()
	case "data":
		dataB64, _ := ev["data"].(string)
		if dataB64 == "" {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(dataB64)
		if err != nil || len(raw) == 0 {
			return
		}
		ct.mu.Lock()
		c := ct.conns[key]
		ct.mu.Unlock()
		if c != nil {
			c.enqueue(raw)
		}
	case "close":
		ct.mu.Lock()
		c := ct.conns[key]
		ct.mu.Unlock()
		if c != nil {
			c.end()
		}
	}
}

func toUint64(v any) uint64 {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return uint64(x)
		}
	case json.Number:
		n, _ := strconv.ParseUint(string(x), 10, 64)
		return n
	case int:
		if x > 0 {
			return uint64(x)
		}
	case int64:
		if x > 0 {
			return uint64(x)
		}
	case uint64:
		return x
	case string:
		n, _ := strconv.ParseUint(x, 10, 64)
		return n
	}
	return 0
}

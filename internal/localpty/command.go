package localpty

import (
	"encoding/base64"
	"fmt"

	"github.com/aymanbagabas/go-pty"
	"github.com/google/uuid"
)

// StartCommand spawns an arbitrary argv in a local pty and returns a
// "container-<uuid>" session id. Used for `docker exec -it` into local containers.
func (m *Manager) StartCommand(argv []string, cols, rows int) (string, error) {
	if len(argv) == 0 {
		return "", fmt.Errorf("缺少要执行的命令")
	}
	if cols <= 0 {
		cols = 100
	}
	if rows <= 0 {
		rows = 30
	}
	p, err := pty.New()
	if err != nil {
		return "", fmt.Errorf("pty.New: %w", err)
	}
	if err := p.Resize(cols, rows); err != nil {
		_ = p.Close()
		return "", fmt.Errorf("resize: %w", err)
	}
	cmd := p.Command(argv[0], argv[1:]...)
	cmd.Env = buildEnv(nil)
	if err := cmd.Start(); err != nil {
		_ = p.Close()
		return "", fmt.Errorf("启动 %s 失败: %w", argv[0], err)
	}
	id := "container-" + uuid.NewString()
	s := &session{id: id, p: p, cmd: cmd}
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

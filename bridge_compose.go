package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/xxipv6/Dox/internal/container"
	"github.com/xxipv6/Dox/internal/procutil"
	"github.com/xxipv6/Dox/internal/sshsvc"
)

var composePathRe = regexp.MustCompile(`^/[^\x00\n\r]+$`)

type composeSlot struct {
	mu       sync.Mutex
	canceled bool
	cancelFn func()
}

func (s *composeSlot) setCancel(fn func()) {
	s.mu.Lock()
	s.cancelFn = fn
	was := s.canceled
	s.mu.Unlock()
	if was && fn != nil {
		fn()
	}
}

func (s *composeSlot) cancel() {
	s.mu.Lock()
	s.canceled = true
	fn := s.cancelFn
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *composeSlot) isCanceled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.canceled
}

type composeManager struct {
	mu    sync.Mutex
	slots map[string]*composeSlot
}

func newComposeManager() *composeManager {
	return &composeManager{slots: map[string]*composeSlot{}}
}

func (c *composeManager) Close() {
	c.mu.Lock()
	var list []*composeSlot
	for _, s := range c.slots {
		list = append(list, s)
	}
	c.mu.Unlock()
	for _, s := range list {
		s.cancel()
	}
}

func (b *DoxBridge) emitComposeData(runID, text string) {
	if text == "" {
		return
	}
	b.emit("compose:event", map[string]any{"id": runID, "type": "data", "text": text})
}

func (b *DoxBridge) emitComposeExit(runID string, code int, canceled bool) {
	b.emit("compose:event", map[string]any{"id": runID, "type": "exit", "code": code, "canceled": canceled})
}

func (b *DoxBridge) composeRun(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	filePath, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	verb, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	containerName := optString(args, 3)
	if !composePathRe.MatchString(filePath) {
		return "", fmt.Errorf("compose 文件路径不合法：%q", filePath)
	}
	var verbArgs []string
	switch verb {
	case "up":
		verbArgs = []string{"up", "-d"}
	case "restart":
		verbArgs = []string{"restart"}
	case "down":
		verbArgs = []string{"down"}
	default:
		return "", fmt.Errorf("不支持的 compose 动作：%s", verb)
	}
	runID := uuidString()
	slot := &composeSlot{}
	b.cm.mu.Lock()
	b.cm.slots[runID] = slot
	b.cm.mu.Unlock()
	go func() {
		defer func() {
			b.cm.mu.Lock()
			delete(b.cm.slots, runID)
			b.cm.mu.Unlock()
		}()
		code, canceled := b.driveCompose(slot, runID, sessionID, containerName, filePath, verbArgs)
		b.emitComposeExit(runID, code, canceled || slot.isCanceled())
	}()
	return jsonString(runID)
}

func (b *DoxBridge) composeCancel(args []json.RawMessage) (string, error) {
	runID, _ := argString(args, 0)
	b.cm.mu.Lock()
	slot := b.cm.slots[runID]
	b.cm.mu.Unlock()
	if slot != nil {
		slot.cancel()
	}
	return "null", nil
}

func (b *DoxBridge) driveCompose(slot *composeSlot, runID, sessionID, containerName, filePath string, verbArgs []string) (int, bool) {
	if containerName != "" {
		code, err := b.composeInContainer(slot, runID, sessionID, containerName, filePath, verbArgs)
		if err != nil && !slot.isCanceled() {
			b.emitComposeData(runID, "\n"+err.Error()+"\n")
			return 1, false
		}
		return code, slot.isCanceled()
	}
	args := strings.Join(verbArgs, " ")
	script := `PATH="$PATH:/usr/local/sbin:/usr/local/bin:/snap/bin"; ` +
		`if docker compose version >/dev/null 2>&1; then docker compose -f ` + shQuote(filePath) + ` ` + args + `; ` +
		`elif command -v docker-compose >/dev/null 2>&1; then docker-compose -f ` + shQuote(filePath) + ` ` + args + `; ` +
		`else echo "这台机器上没有 docker compose（v2 插件与 docker-compose 都没有）" >&2; exit 127; fi`
	if container.IsLocal(sessionID) {
		// Local host fallback: only meaningful on POSIX shells; try sh.
		return b.streamLocalCmd(slot, runID, "sh", []string{"-c", script}, 10*time.Minute)
	}
	client := b.ssh.Client(sessionID)
	if client == nil {
		return 1, false
	}
	return b.streamSSHCmd(slot, runID, client, "/bin/sh -c "+shQuote(script), 10*time.Minute)
}

func (b *DoxBridge) composeInContainer(slot *composeSlot, runID, sessionID, containerName, filePath string, verbArgs []string) (int, error) {
	outer, err := b.runtimeBin(sessionID)
	if err != nil {
		return 1, err
	}
	detectArgv := []string{outer, "exec", containerName, "docker", "compose", "version"}
	detectCmd := shellJoinArgv(detectArgv)
	hasV2 := false
	if container.IsLocal(sessionID) {
		cmd := exec.Command(detectArgv[0], detectArgv[1:]...)
		procutil.HideWindow(cmd)
		hasV2 = cmd.Run() == nil
	} else {
		client := b.ssh.Client(sessionID)
		if client == nil {
			return 1, errors.New("父会话已断开，请先恢复 SSH 连接")
		}
		if _, err := sshsvc.RunCapture(client, detectCmd, 10*time.Second, 1<<20); err == nil {
			hasV2 = true
		}
	}
	inner := []string{"docker-compose"}
	if hasV2 {
		inner = []string{"docker", "compose"}
	}
	b.emitComposeData(runID, fmt.Sprintf("（容器 %s 内执行：%s %s）\n", containerName, strings.Join(inner, " "), strings.Join(append([]string{"-f", filePath}, verbArgs...), " ")))
	argv := append([]string{outer, "exec", containerName}, inner...)
	argv = append(argv, "-f", filePath)
	argv = append(argv, verbArgs...)
	if container.IsLocal(sessionID) {
		code, _ := b.streamLocalCmd(slot, runID, argv[0], argv[1:], 10*time.Minute)
		return code, nil
	}
	client := b.ssh.Client(sessionID)
	if client == nil {
		return 1, errors.New("父会话已断开，请先恢复 SSH 连接")
	}
	code, _ := b.streamSSHCmd(slot, runID, client, shellJoinArgv(argv), 10*time.Minute)
	return code, nil
}

func shellJoinArgv(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = shQuote(a)
	}
	return strings.Join(parts, " ")
}

type composeBatcher struct {
	mu    sync.Mutex
	buf   strings.Builder
	timer *time.Timer
	emit  func(string)
}

func newComposeBatcher(emit func(string)) *composeBatcher {
	return &composeBatcher{emit: emit}
}

func (c *composeBatcher) push(text string) {
	if text == "" {
		return
	}
	c.mu.Lock()
	c.buf.WriteString(text)
	if c.timer == nil {
		c.timer = time.AfterFunc(30*time.Millisecond, c.flush)
	}
	c.mu.Unlock()
}

func (c *composeBatcher) flush() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	text := c.buf.String()
	c.buf.Reset()
	c.mu.Unlock()
	if text != "" {
		c.emit(text)
	}
}

func pumpCombined(r io.Reader, push func(string)) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			push(string(buf[:n]))
		}
		if err != nil {
			return
		}
	}
}

func (b *DoxBridge) streamSSHCmd(slot *composeSlot, runID string, client *ssh.Client, command string, timeout time.Duration) (int, bool) {
	sess, err := client.NewSession()
	if err != nil {
		b.emitComposeData(runID, "\n"+err.Error()+"\n")
		return 1, false
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		b.emitComposeData(runID, "\n"+err.Error()+"\n")
		return 1, false
	}
	stderr, err := sess.StderrPipe()
	if err != nil {
		sess.Close()
		b.emitComposeData(runID, "\n"+err.Error()+"\n")
		return 1, false
	}
	if err := sess.Start(command); err != nil {
		sess.Close()
		b.emitComposeData(runID, "\n"+err.Error()+"\n")
		return 1, false
	}
	slot.setCancel(func() { _ = sess.Close() })
	batcher := newComposeBatcher(func(text string) { b.emitComposeData(runID, text) })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pumpCombined(stdout, batcher.push) }()
	go func() { defer wg.Done(); pumpCombined(stderr, batcher.push) }()
	timer := time.AfterFunc(timeout, func() { _ = sess.Close() })
	waitErr := sess.Wait()
	timer.Stop()
	wg.Wait()
	batcher.flush()
	if slot.isCanceled() {
		return 0, true
	}
	if waitErr != nil {
		var ee *ssh.ExitError
		if errors.As(waitErr, &ee) {
			return ee.ExitStatus(), false
		}
		return 1, false
	}
	return 0, false
}

func (b *DoxBridge) streamLocalCmd(slot *composeSlot, runID, name string, args []string, timeout time.Duration) (int, bool) {
	cmd := exec.Command(name, args...)
	procutil.HideWindow(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		b.emitComposeData(runID, "\n"+err.Error()+"\n")
		return 1, false
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		b.emitComposeData(runID, "\n"+err.Error()+"\n")
		return 1, false
	}
	if err := cmd.Start(); err != nil {
		b.emitComposeData(runID, "\n"+err.Error()+"\n")
		return 1, false
	}
	slot.setCancel(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	batcher := newComposeBatcher(func(text string) { b.emitComposeData(runID, text) })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pumpCombined(stdout, batcher.push) }()
	go func() { defer wg.Done(); pumpCombined(stderr, batcher.push) }()
	timer := time.AfterFunc(timeout, func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	waitErr := cmd.Wait()
	timer.Stop()
	wg.Wait()
	batcher.flush()
	if slot.isCanceled() {
		return 0, true
	}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			return ee.ExitCode(), false
		}
		return 1, false
	}
	return 0, false
}

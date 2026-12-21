package sshsvc

import (
	"encoding/base64"
	"fmt"
	"io"
	"sync"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

type containerSess struct {
	id         string
	parent     string
	sess       *ssh.Session
	stdin      io.WriteCloser
	cols       int
	rows       int
	closeOne   sync.Once
	closedOnce sync.Once
}

// StartContainerExec opens a PTY exec channel on parentID and runs command.
// It returns a "container-<uuid>" session id that shares input/resize/disconnect.
func (m *Manager) StartContainerExec(parentID, command string, cols, rows int) (string, error) {
	if cols <= 0 {
		cols = 100
	}
	if rows <= 0 {
		rows = 30
	}
	m.mu.Lock()
	s := m.sessions[parentID]
	var client *ssh.Client
	if s != nil {
		client = s.client
	}
	m.mu.Unlock()
	if client == nil {
		return "", fmt.Errorf("会话不存在或已断开")
	}
	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		return "", err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		return "", err
	}
	stderr, err := sess.StderrPipe()
	if err != nil {
		sess.Close()
		return "", err
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{ssh.ECHO: 1}); err != nil {
		sess.Close()
		return "", err
	}
	if err := sess.Start(command); err != nil {
		sess.Close()
		return "", err
	}
	id := "container-" + uuid.NewString()
	cs := &containerSess{id: id, parent: parentID, sess: sess, stdin: stdin, cols: cols, rows: rows}
	batcher := newBatcher(func(data []byte) {
		if m.emit != nil {
			m.emit("ssh:data", id, base64.StdEncoding.EncodeToString(data))
		}
	})
	go pumpReader(stdout, batcher)
	if stderr != nil {
		go pumpReader(stderr, batcher)
	}
	m.mu.Lock()
	if m.containers == nil {
		m.containers = map[string]*containerSess{}
	}
	cur := m.sessions[parentID]
	if cur == nil || cur.client != client {
		m.mu.Unlock()
		_ = sess.Close()
		return "", fmt.Errorf("父会话已断开")
	}
	m.containers[id] = cs
	m.mu.Unlock()
	m.emitStatus(MapStatus{ID: id, Status: "connected"})
	go func() {
		waitErr := sess.Wait()
		batcher.flush()
		batcher.dispose()
		m.mu.Lock()
		owned := m.containers[id] == cs
		if owned {
			delete(m.containers, id)
		}
		m.mu.Unlock()
		m.releaseOrphanIfDrained(cs.parent)
		cs.closeOne.Do(func() { _ = sess.Close() })
		if owned {
			code := 0
			if ee, ok := waitErr.(*ssh.ExitError); ok {
				code = ee.ExitStatus()
			} else if waitErr != nil {
				if _, missing := waitErr.(*ssh.ExitMissingError); !missing {
					code = 1
				}
			}
			cs.closedOnce.Do(func() {
				m.emitStatus(MapStatus{ID: id, Status: "closed", Error: fmt.Sprintf("进程退出（code %d）", code)})
			})
		}
	}()
	return id, nil
}

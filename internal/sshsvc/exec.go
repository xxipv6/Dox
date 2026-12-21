package sshsvc

import (
	"bytes"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// ExecResult mirrors ExecCaptureResult.
type ExecResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Code      int    `json:"code"`
	Truncated bool   `json:"truncated"`
}

// ExitError carries captured outputs for a non-zero exit (utility for callers).
type ExitError struct {
	Result ExecResult
	Msg    string
}

func (e *ExitError) Error() string { return e.Msg }

// RunCapture runs a command on client and collects stdout/stderr separately.
// Non-zero exits return both outputs and an ExitError (outputs preserved).
func RunCapture(client *ssh.Client, command string, timeout time.Duration, maxBytes int64) (ExecResult, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if maxBytes <= 0 {
		maxBytes = 1024 * 1024
	}
	if client == nil {
		return ExecResult{}, errors.New("会话不存在或已断开")
	}
	sess, err := client.NewSession()
	if err != nil {
		return ExecResult{}, err
	}
	defer sess.Close()

	limit := &limitedBuffer{max: maxBytes}
	stdout := limit
	stderr := &limitedBuffer{max: maxBytes}
	sess.Stdout = stdout
	sess.Stderr = stderr

	if err := sess.Start(command); err != nil {
		return ExecResult{}, err
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	select {
	case werr := <-done:
		res := ExecResult{
			Stdout:    stdout.String(),
			Stderr:    stderr.String(),
			Truncated: stdout.truncated || stderr.truncated,
		}
		var exitErr *ssh.ExitError
		if errors.As(werr, &exitErr) {
			res.Code = exitErr.ExitStatus()
			msg := firstLine(res.Stderr)
			if msg == "" {
				msg = firstLine(res.Stdout)
			}
			if msg == "" {
				msg = "远端命令失败"
			}
			return res, &ExitError{Result: res, Msg: msg}
		}
		if werr != nil {
			return res, werr
		}
		return res, nil
	case <-time.After(timeout):
		_ = sess.Close()
		return ExecResult{}, &ExitError{Result: ExecResult{Code: -1}, Msg: "远端命令超时（" + timeout.String() + "）"}
	}
}

// RunCaptureOutput returns stdout on success; on non-zero exit returns an error
// whose message prefers the first stderr line (used by container probing).
func RunCaptureOutput(client *ssh.Client, command string, timeout time.Duration) (string, error) {
	res, err := RunCapture(client, command, timeout, 1024*1024)
	if err != nil {
		return res.Stdout, err
	}
	return res.Stdout, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

type limitedBuffer struct {
	buf       bytes.Buffer
	max       int64
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	remaining := l.max - int64(l.buf.Len())
	if remaining <= 0 {
		l.truncated = true
		return len(p), nil
	}
	if int64(len(p)) > remaining {
		l.buf.Write(p[:remaining])
		l.truncated = true
		return len(p), nil
	}
	l.buf.Write(p)
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

// ProcListenCommand is the no-agent /proc/net/tcp listener probe command.
func ProcListenCommand() string {
	return `/bin/sh -c 'cat /proc/net/tcp /proc/net/tcp6 2>/dev/null'`
}

// ParseProcNetTcp parses /proc/net/tcp{,6} and returns sorted unique LISTEN ports.
func ParseProcNetTcp(stdout string) []int {
	set := map[int]bool{}
	for _, line := range strings.Split(stdout, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 4 {
			continue
		}
		// first column must be "N:"
		sl := fields[0]
		if !strings.HasSuffix(sl, ":") {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimSuffix(sl, ":")); err != nil {
			continue
		}
		if fields[3] != "0A" {
			continue
		}
		_, hexPort, ok := strings.Cut(fields[1], ":")
		if !ok {
			continue
		}
		port64, err := strconv.ParseInt(hexPort, 16, 32)
		if err != nil || port64 < 1 || port64 > 65535 {
			continue
		}
		set[int(port64)] = true
	}
	out := make([]int, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

// RemoteListeners queries /proc/net/tcp on the session host.
func (m *Manager) RemoteListeners(id string) map[string]any {
	client := m.Client(id)
	if client == nil {
		return map[string]any{"ports": []int{}, "supported": false}
	}
	res, err := RunCapture(client, ProcListenCommand(), 8*time.Second, 1024*1024)
	if err != nil {
		return map[string]any{"ports": []int{}, "supported": false}
	}
	return map[string]any{"ports": ParseProcNetTcp(res.Stdout), "supported": true}
}

// ExecStream starts a long-running command on client and returns its session
// with stdout/stderr pipes for callers that stream output (agent, compose, search, containers).
func ExecStream(client *ssh.Client, command string) (*ssh.Session, io.Reader, io.Reader, io.WriteCloser, error) {
	if client == nil {
		return nil, nil, nil, nil, errors.New("会话不存在或已断开")
	}
	sess, err := client.NewSession()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, nil, nil, nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, nil, nil, nil, err
	}
	stderr, err := sess.StderrPipe()
	if err != nil {
		_ = sess.Close()
		return nil, nil, nil, nil, err
	}
	if err := sess.Start(command); err != nil {
		_ = sess.Close()
		return nil, nil, nil, nil, err
	}
	return sess, stdout, stderr, stdin, nil
}

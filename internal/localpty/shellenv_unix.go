//go:build !windows

package localpty

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

const (
	shellEnvCacheTTL    = 10 * time.Second
	shellEnvTimeout     = 5 * time.Second
	shellEnvMaxBytes    = 8 << 20
	shellEnvMaxFailures = 2
)

var errShellEnvTooLarge = errors.New("login shell environment too large")

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		return 0, errShellEnvTooLarge
	}
	return b.buf.Write(p)
}

var (
	shellEnvMu       sync.Mutex
	shellEnvCached   map[string]string
	shellEnvCachedAt time.Time
	shellEnvFailures int
)

// loginShellEnv resolves the current login+interactive shell environment
// (mirrors Electron's resolveShellEnv). GUI apps inherit launchd's sparse
// environment and miss Homebrew/pyenv PATH setup from ~/.zprofile; merging a
// fresh login-shell environment restores it for spawned terminals, including
// changes made while Dox is already running.
func loginShellEnv() map[string]string {
	shellEnvMu.Lock()
	defer shellEnvMu.Unlock()
	now := time.Now()
	if shellEnvCached != nil && now.Sub(shellEnvCachedAt) < shellEnvCacheTTL {
		return shellEnvCached
	}
	if shellEnvFailures >= shellEnvMaxFailures {
		return nil
	}
	env := fetchLoginShellEnv()
	if env == nil {
		shellEnvFailures++
		return nil
	}
	shellEnvCached = env
	shellEnvCachedAt = now
	shellEnvFailures = 0
	return env
}

func fetchLoginShellEnv() map[string]string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		if runtime.GOOS == "darwin" {
			shell = "/bin/zsh"
		} else {
			shell = "/bin/sh"
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), shellEnvTimeout)
	defer cancel()
	var stdout limitedBuffer
	stdout.limit = shellEnvMaxBytes
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c", "printf '%s\\n' "+shellEnvMarker+"; env -0")
	cmd.Stdin = nil
	cmd.Stdout = &stdout
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return nil
	}
	return parseEnvOutput(stdout.buf.String())
}

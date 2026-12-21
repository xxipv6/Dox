// Package localenv resolves local executables using the user's login-shell
// PATH. macOS GUI apps launched from Finder/Dock inherit launchd's minimal PATH
// and otherwise miss Homebrew /usr/local/bin tools.
package localenv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	pathOnce   sync.Once
	cachedPath string
)

// Path returns the augmented local PATH (process PATH + login shell PATH).
func Path() string {
	pathOnce.Do(func() { cachedPath = resolvePath() })
	return cachedPath
}

func resolvePath() string {
	cur := os.Getenv("PATH")
	if runtime.GOOS == "windows" {
		return cur
	}
	var parts []string
	seen := map[string]bool{}
	add := func(list string) {
		for _, dir := range filepath.SplitList(list) {
			dir = strings.TrimSpace(dir)
			if dir == "" || seen[dir] {
				continue
			}
			seen[dir] = true
			parts = append(parts, dir)
		}
	}
	add(cur)
	add(loginShellPath())
	add("/usr/local/bin:/opt/homebrew/bin:/opt/local/bin:/usr/bin:/bin")
	return strings.Join(parts, string(os.PathListSeparator))
}

func loginShellPath() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		if runtime.GOOS == "darwin" {
			shell = "/bin/zsh"
		} else {
			shell = "/bin/sh"
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-ilc", `printf '%s' "$PATH"`)
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// LookPath locates an executable like exec.LookPath, but searches the
// augmented login-shell PATH on Unix.
func LookPath(name string) (string, error) {
	if runtime.GOOS == "windows" || filepath.IsAbs(name) || strings.ContainsRune(name, os.PathSeparator) {
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(Path()) {
		cand := filepath.Join(dir, name)
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", exec.ErrNotFound
}

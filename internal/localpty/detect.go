// Package localpty provides local shell detection and PTY sessions for the Wails desktop build.
// It mirrors Dox's Electron LocalPtyManager semantics: ids use the "local-" prefix,
// output is batched (4ms / 64KB) and delivered as base64 `ssh:data` events,
// lifecycle is reported on `ssh:status`.
package localpty

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/xxipv6/Dox/internal/procutil"
)

// WslInfo mirrors WslDistroInfo.
type WslInfo struct {
	Distro    string `json:"distro"`
	IsDefault bool   `json:"isDefault,omitempty"`
	State     string `json:"state"`
}

// ShellInfo mirrors LocalShellInfo plus unexported spawn details.
type ShellInfo struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Integrated  bool     `json:"integrated"`
	Integration string   `json:"integration,omitempty"`
	WSL         *WslInfo `json:"wsl,omitempty"`

	command   string
	args      []string
	env       map[string]string
	wslDistro string
}

const wslTimeout = 8 * time.Second

// runWsl returns the raw stdout of wsl.exe. Tests replace it.
var runWsl = func(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wslTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "wsl.exe", args...)
	procutil.HideWindow(cmd)
	return cmd.Output()
}

// Scripts holds paths to shell integration scripts written to userData/shell-integration.
// Zero value disables integration (shells report integrated=false).
type Scripts struct {
	PS1     string
	Sh      string
	Zdotdir string
	Fish    string
}

// Detector caches detected shells and serializes WSL probing.
type Detector struct {
	mu       sync.Mutex
	base     []ShellInfo
	baseOnce sync.Once
	wsl      []ShellInfo
	probed   bool
	active   chan struct{}
	scripts  Scripts
}

// NewDetector returns a fresh detector without integration scripts.
func NewDetector() *Detector { return &Detector{} }

// NewDetectorWithScripts returns a detector using the given integration script paths.
func NewDetectorWithScripts(scripts Scripts) *Detector { return &Detector{scripts: scripts} }

// List returns available shells. Non-forced calls wait for the first WSL probe,
// matching Electron's listDetectedShells(); force re-runs the probe.
func (d *Detector) List(force bool) []ShellInfo {
	base := d.baseShells()
	if runtime.GOOS != "windows" {
		return append([]ShellInfo(nil), base...)
	}
	if force {
		d.refreshWSL()
	} else {
		d.mu.Lock()
		done := d.active
		probed := d.probed
		d.mu.Unlock()
		if !probed && done == nil {
			d.startProbe()
			d.mu.Lock()
			done = d.active
			d.mu.Unlock()
		}
		if done != nil {
			<-done
		}
	}
	d.mu.Lock()
	wsl := append([]ShellInfo(nil), d.wsl...)
	d.mu.Unlock()
	return append(append([]ShellInfo(nil), base...), wsl...)
}

func (d *Detector) baseShells() []ShellInfo {
	d.baseOnce.Do(func() {
		d.base = probeBase(d.scripts)
	})
	return d.base
}

func (d *Detector) startProbe() {
	done := make(chan struct{})
	d.mu.Lock()
	if d.active != nil || d.probed {
		d.mu.Unlock()
		return
	}
	d.active = done
	d.mu.Unlock()
	go func() {
		defer close(done)
		entries := probeWSL()
		d.mu.Lock()
		if entries != nil {
			d.wsl = entries
		}
		d.probed = true
		d.active = nil
		d.mu.Unlock()
	}()
}

func (d *Detector) refreshWSL() {
	for {
		d.mu.Lock()
		active := d.active
		if active == nil {
			d.active = make(chan struct{})
			done := d.active
			d.mu.Unlock()
			defer func() { close(done) }()
			entries := probeWSL()
			d.mu.Lock()
			if entries != nil {
				d.wsl = entries
			}
			d.probed = true
			d.active = nil
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		<-active
	}
}

// resolveFind picks spawn details for shellID, falling back to the first shell like Electron.
func resolveShell(list []ShellInfo, shellID string) (ShellInfo, bool) {
	if strings.HasPrefix(shellID, "wsl:") && len(shellID) > 4 {
		distro := shellID[4:]
		return ShellInfo{
			ID: shellID, Name: "WSL · " + distro, Integration: "none", wslDistro: distro,
			command: "wsl.exe", args: []string{"-d", distro},
		}, true
	}
	for _, s := range list {
		if s.ID == shellID && s.command != "" {
			return s, true
		}
	}
	for _, s := range list {
		if s.command != "" {
			return s, true
		}
	}
	return ShellInfo{}, false
}

// resolve spawn details for an id (WSL distros are resolvable directly from the id).
func (d *Detector) resolve(shellID string) (ShellInfo, error) {
	if strings.HasPrefix(shellID, "wsl:") && len(shellID) > 4 {
		s, _ := resolveShell(nil, shellID)
		return s, nil
	}
	s, ok := resolveShell(d.baseShells(), shellID)
	if !ok {
		return ShellInfo{}, errNoShell
	}
	return s, nil
}

var errNoShell = &shellError{"本机未找到可用的本地 shell"}

type shellError struct{ msg string }

func (e *shellError) Error() string { return e.msg }

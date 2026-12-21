//go:build windows

package localpty

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/xxipv6/Dox/internal/procutil"
)

func onPath(exe string) string {
	cmd := exec.Command("where.exe", exe)
	procutil.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			return v
		}
	}
	return ""
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func firstExisting(candidates ...func() string) string {
	for _, get := range candidates {
		if v := get(); fileExists(v) {
			return v
		}
	}
	return ""
}

func psIntegrationArgs(ps1 string) (args []string, integrated bool, integration string, env map[string]string) {
	if ps1 == "" {
		return []string{"-NoLogo"}, false, "none", nil
	}
	quoted := strings.ReplaceAll(ps1, "'", "''")
	return []string{"-NoLogo", "-NoExit", "-ExecutionPolicy", "Bypass", "-Command", ". '" + quoted + "'"}, true, "powershell", nil
}

func probeBase(scripts Scripts) []ShellInfo {
	list := []ShellInfo{}
	programFiles := os.Getenv("ProgramFiles")
	if programFiles == "" {
		programFiles = `C:\Program Files`
	}

	// cmd is first = default: PROMPT reports cwd via OSC 7 ($P).
	if cmd := os.Getenv("COMSPEC"); cmd != "" {
		list = append(list, ShellInfo{
			ID: "cmd", Name: "命令提示符 (cmd)", Integrated: false, Integration: "cmd",
			command: cmd, args: []string{},
			env: map[string]string{"PROMPT": "$E]7;file:///$P$E\\$P$G"},
		})
	}

	if pwsh := firstExisting(
		func() string { return filepath.Join(programFiles, "PowerShell", "7", "pwsh.exe") },
		func() string { return onPath("pwsh.exe") },
	); pwsh != "" {
		args, integrated, integration, env := psIntegrationArgs(scripts.PS1)
		list = append(list, ShellInfo{
			ID: "pwsh", Name: "PowerShell 7", Integrated: integrated, Integration: integration,
			command: pwsh, args: args, env: env,
		})
	}

	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\WINDOWS`
	}
	if winPs := firstExisting(
		func() string {
			return filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		},
		func() string { return onPath("powershell.exe") },
	); winPs != "" {
		args, integrated, integration, env := psIntegrationArgs(scripts.PS1)
		list = append(list, ShellInfo{
			ID: "powershell", Name: "Windows PowerShell", Integrated: integrated, Integration: integration,
			command: winPs, args: args, env: env,
		})
	}

	if gitBash := firstExisting(
		func() string { return filepath.Join(programFiles, "Git", "bin", "bash.exe") },
		func() string { return filepath.Join(programFiles, "Git", "usr", "bin", "bash.exe") },
		func() string { return onPath("bash.exe") },
	); gitBash != "" {
		args := []string{"-i"}
		integrated, integration := false, "none"
		if scripts.Sh != "" {
			args = []string{"--rcfile", scripts.Sh, "-i"}
			integrated, integration = true, "bash"
		}
		list = append(list, ShellInfo{
			ID: "gitbash", Name: "Git Bash", Integrated: integrated, Integration: integration,
			command: gitBash, args: args,
		})
	}

	return list
}

func probeWSL() []ShellInfo {
	entries, ok := probeWSLDistros()
	if !ok {
		return nil
	}
	out := make([]ShellInfo, 0, len(entries))
	for i := range entries {
		infoCopy := entries[i]
		out = append(out, ShellInfo{
			ID:          "wsl:" + infoCopy.Distro,
			Name:        "WSL · " + infoCopy.Distro,
			Integration: "none",
			WSL:         &infoCopy,
			wslDistro:   infoCopy.Distro,
			command:     "wsl.exe",
			args:        []string{"-d", infoCopy.Distro},
		})
	}
	return out
}

func probeWSLDistros() ([]WslInfo, bool) {
	verbose, errV := runWsl("-l", "-v")
	if errV == nil {
		if parsed, err := parseWslVerbose(verbose); err == nil {
			return parsed, true
		}
	}
	quiet, errQ := runWsl("-l", "-q")
	if errQ != nil {
		return nil, false
	}
	names, err := parseWslQuiet(quiet)
	if err != nil {
		return nil, false
	}
	out := make([]WslInfo, 0, len(names))
	for _, d := range names {
		out = append(out, WslInfo{Distro: d, State: "unknown"})
	}
	return out, true
}

// decodeWSLOutput handles both wsl.exe pipe output (UTF-16LE) and UTF-8 text.
func decodeWSLOutput(b []byte) string {
	if len(b) >= 2 && ((b[0] == 0xff && b[1] == 0xfe) || b[1] == 0) {
		if b[0] == 0xff && b[1] == 0xfe {
			b = b[2:]
		}
		u := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			r := uint16(b[i]) | uint16(b[i+1])<<8
			if r == 0xfeff || r == 0 {
				continue
			}
			u = append(u, r)
		}
		return normalizeNewlines(string(utf16.Decode(u)))
	}
	text := strings.TrimPrefix(string(b), "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\x00", "")
	return normalizeNewlines(text)
}

func normalizeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func splitColumns(s string) []string {
	var cols []string
	start := -1
	spaces := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			if start >= 0 {
				spaces++
				if spaces >= 2 {
					cols = append(cols, strings.TrimSpace(s[start:i]))
					start = -1
					spaces = 0
				}
			}
		} else {
			if start < 0 {
				start = i
			}
			spaces = 0
		}
	}
	if start >= 0 {
		cols = append(cols, strings.TrimSpace(s[start:]))
	}
	return cols
}

func wslState(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "running":
		return "running"
	case "stopped":
		return "stopped"
	default:
		return "unknown"
	}
}

func parseWslVerbose(b []byte) ([]WslInfo, error) {
	text := decodeWSLOutput(b)
	lines := []string{}
	for _, l := range strings.Split(text, "\n") {
		if v := strings.TrimSpace(l); v != "" {
			lines = append(lines, v)
		}
	}
	if len(lines) == 0 {
		return []WslInfo{}, nil
	}
	out := make([]WslInfo, 0, len(lines)-1)
	for _, line := range lines[1:] {
		isDefault := strings.HasPrefix(line, "*")
		body := line
		if isDefault {
			body = strings.TrimSpace(line[1:])
		}
		cols := splitColumns(body)
		if len(cols) != 3 || cols[0] == "" || !allDigits(cols[2]) {
			return nil, errBadWslLine
		}
		out = append(out, WslInfo{Distro: cols[0], IsDefault: isDefault, State: wslState(cols[1])})
	}
	return out, nil
}

func parseWslQuiet(b []byte) ([]string, error) {
	text := decodeWSLOutput(b)
	out := []string{}
	for _, l := range strings.Split(text, "\n") {
		if v := strings.TrimSpace(l); v != "" {
			out = append(out, v)
		}
	}
	return out, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

var errBadWslLine = &shellError{"无法解析 WSL verbose 行"}

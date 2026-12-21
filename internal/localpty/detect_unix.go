//go:build !windows

package localpty

import (
	"os"
	"path/filepath"
	"strings"
)

func probeBase(scripts Scripts) []ShellInfo {
	list := []ShellInfo{}
	seen := map[string]bool{}
	add := func(command string, isDefault bool) {
		if command == "" || seen[command] {
			return
		}
		if st, err := os.Stat(command); err != nil || st.IsDir() {
			return
		}
		seen[command] = true
		base := filepath.Base(command)
		name := base
		if isDefault {
			name = base + "（默认）"
		}
		info := ShellInfo{ID: command, Name: name, Integration: "none", command: command, args: []string{"-i"}}
		switch base {
		case "bash":
			if scripts.Sh != "" {
				info.Integrated = true
				info.Integration = "bash"
				info.args = []string{"--rcfile", scripts.Sh, "-i"}
			}
		case "zsh":
			if scripts.Zdotdir != "" {
				info.Integrated = true
				info.Integration = "zsh"
				info.env = map[string]string{"ZDOTDIR": scripts.Zdotdir}
			}
		case "fish":
			if scripts.Fish != "" {
				info.Integrated = true
				info.Integration = "fish"
				info.args = []string{"-i", "-C", "source " + fishQuote(scripts.Fish)}
			}
		}
		list = append(list, info)
	}
	add(os.Getenv("SHELL"), true)
	for _, exe := range []string{"zsh", "bash", "fish"} {
		dirs := strings.Split(os.Getenv("PATH"), ":")
		dirs = append(dirs, "/bin", "/usr/bin", "/usr/local/bin", "/opt/homebrew/bin")
		for _, dir := range dirs {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, exe)
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				add(candidate, false)
				break
			}
		}
	}
	if len(list) == 0 {
		if st, err := os.Stat("/bin/sh"); err == nil && !st.IsDir() {
			list = append(list, ShellInfo{ID: "/bin/sh", Name: "sh", Integration: "none", command: "/bin/sh", args: []string{"-i"}})
		}
	}
	return list
}

// fishQuote single-quotes a path for fish. macOS userData lives under
// "~/Library/Application Support", so an unquoted source path splits on the space.
func fishQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

func probeWSL() []ShellInfo { return nil }

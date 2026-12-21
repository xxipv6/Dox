// Package cli implements the dox CLI companion argv contract (--cli=...).
package cli

import (
	"runtime"
	"strings"
)

// Command mirrors the renderer CliCommandPayload.
type Command struct {
	Kind   string `json:"kind"`
	Cwd    string `json:"cwd,omitempty"`
	Target string `json:"target,omitempty"`
}

// ParseArgv mirrors src/main/cliCommand.ts parseCliArgv.
//
// Contract: --cli=focus / --cli=local --cwd=<dir> / --cli=connect --target=<user@host:port>.
// Only '=' form values are reliable across Windows argv quoting; the space-separated
// fallback is kept for cold-start compatibility.
func ParseArgv(argv []string) *Command {
	rawIdx := -1
	raw := ""
	for i, a := range argv {
		if a == "--cli" || strings.HasPrefix(a, "--cli=") {
			raw, rawIdx = a, i
			break
		}
	}
	if raw == "" {
		return nil
	}

	action := ""
	if idx := strings.Index(raw, "="); idx >= 0 {
		action = raw[idx+1:]
	} else if rawIdx+1 < len(argv) {
		action = argv[rawIdx+1]
	}

	read := func(flag string) (string, bool) {
		prefix := flag + "="
		for _, a := range argv {
			if strings.HasPrefix(a, prefix) {
				return a[len(prefix):], true
			}
		}
		return "", false
	}

	switch action {
	case "focus":
		return &Command{Kind: "focus"}
	case "local":
		cwd, ok := read("--cwd")
		if !ok || cwd == "" {
			return nil
		}
		if runtime.GOOS == "windows" {
			// Batch quoting can leak a trailing quote (see cliCommand.ts).
			cwd = strings.TrimRight(cwd, "\"")
			if cwd == "" {
				return nil
			}
		}
		return &Command{Kind: "local", Cwd: cwd}
	case "connect":
		target, ok := read("--target")
		if !ok || target == "" {
			return nil
		}
		return &Command{Kind: "connect", Target: target}
	}
	return nil
}

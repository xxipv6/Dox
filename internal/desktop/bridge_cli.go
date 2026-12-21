package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xxipv6/Dox/internal/procutil"
)

type cliInstallResult struct {
	Path string `json:"path"`
	Note string `json:"note,omitempty"`
}

func cliInstallDir() string {
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			if home, err := os.UserHomeDir(); err == nil {
				base = home
			}
		}
		return filepath.Join(base, "dox", "bin")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "bin")
}

func cliCmdScript(exePath string) string {
	// CRLF and ASCII-only comments, mirroring the Electron companion.
	content := "@echo off\r\n" +
		"rem Dox CLI companion - installed from Dox settings page\r\n" +
		"if \"%~1\"==\"\" (\r\n" +
		"  start \"\" cmd /c \"\"" + exePath + "\" --cli=focus >NUL 2>&1\"\r\n" +
		"  exit /b 0\r\n" +
		")\r\n" +
		"if exist \"%~1\\\" goto local\r\n" +
		"start \"\" cmd /c \"\"" + exePath + "\" --cli=connect \"--target=%~1\" >NUL 2>&1\"\r\n" +
		"exit /b 0\r\n" +
		"\r\n" +
		":local\r\n" +
		"set \"p=%~f1\"\r\n" +
		"if \"%p:~-1%\"==\"\\\" set \"p=%p%\\\"\r\n" +
		"start \"\" cmd /c \"\"" + exePath + "\" --cli=local \"--cwd=%p%\" >NUL 2>&1\"\r\n" +
		"exit /b 0\r\n"
	return content
}

func cliShScript(exePath string) string {
	return "#!/bin/sh\n" +
		"# Dox CLI companion - installed from Dox settings page\n" +
		"if [ $# -eq 0 ]; then\n" +
		"  set -- \"--cli=focus\"\n" +
		"elif [ -d \"$1\" ]; then\n" +
		"  set -- \"--cli=local\" \"--cwd=$(cd \"$1\" && pwd)\"\n" +
		"else\n" +
		"  set -- \"--cli=connect\" \"--target=$1\"\n" +
		"fi\n" +
		"\"" + exePath + "\" \"$@\" >/dev/null 2>&1 &\n"
}

func readUserPathReg() string {
	ctx, cancel := contextWithTimeout(5 * time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "reg", "query", `HKCU\Environment`, "/v", "Path")
	procutil.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	text := strings.ReplaceAll(string(out), "\r", "")
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Path") {
			fields := strings.Fields(trimmed)
			if len(fields) >= 3 && strings.HasPrefix(fields[1], "REG_") {
				idx := strings.Index(trimmed, fields[2])
				if idx >= 0 {
					return strings.TrimSpace(trimmed[idx:])
				}
			}
		}
	}
	return ""
}

func addToUserPath(dir string) bool {
	norm := func(s string) string { return strings.ToLower(strings.TrimRight(s, "\\/")) }
	current := readUserPathReg()
	parts := []string{}
	for _, p := range strings.Split(current, ";") {
		p = strings.TrimSpace(p)
		if p != "" {
			if norm(p) == norm(dir) {
				return false
			}
			parts = append(parts, p)
		}
	}
	next := dir
	if len(parts) > 0 {
		next = strings.Join(parts, ";") + ";" + dir
	}
	ctx, cancel := contextWithTimeout(5 * time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "reg", "add", `HKCU\Environment`, "/v", "Path", "/t", "REG_EXPAND_SZ", "/d", next, "/f")
	procutil.HideWindow(cmd)
	if err := cmd.Run(); err != nil {
		return false
	}
	go broadcastEnvironmentChange()
	return true
}

func broadcastEnvironmentChange() {
	script := "Add-Type -Namespace W -Name S -MemberDefinition '" +
		"[System.Runtime.InteropServices.DllImport(\"user32.dll\",CharSet=System.Runtime.InteropServices.CharSet.Auto)]" +
		" public static extern System.IntPtr SendMessageTimeout(System.IntPtr h,uint m,System.UIntPtr w,string l,uint f,uint t,out System.UIntPtr r);';" +
		"$r=[System.UIntPtr]::Zero;" +
		"[W.S]::SendMessageTimeout([System.IntPtr]0xffff,0x1A,[System.UIntPtr]::Zero,\"Environment\",2,5000,[ref]$r) | Out-Null"
	ctx, cancel := contextWithTimeout(8 * time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", script)
	procutil.HideWindow(cmd)
	_ = cmd.Run()
}

func (b *DoxBridge) cliInstall() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		dir := cliInstallDir()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		target := filepath.Join(dir, "dox.cmd")
		if err := os.WriteFile(target, []byte(cliCmdScript(exe)), 0o644); err != nil {
			return "", err
		}
		res := cliInstallResult{Path: target}
		if addToUserPath(dir) {
			res.Note = "已自动加进用户 PATH；新开的终端即可使用 dox（已经开着的终端要重开才生效）"
		}
		return jsonString(res)
	}
	home, _ := os.UserHomeDir()
	candidates := []struct {
		dir       string
		needsPath bool
	}{
		{"/usr/local/bin", false},
		{filepath.Join(home, ".local", "bin"), true},
		{filepath.Join(home, "bin"), true},
	}
	var lastErr error
	for _, c := range candidates {
		if err := os.MkdirAll(c.dir, 0o755); err != nil {
			lastErr = err
			continue
		}
		target := filepath.Join(c.dir, "dox")
		if err := os.WriteFile(target, []byte(cliShScript(exe)), 0o755); err != nil {
			lastErr = err
			continue
		}
		res := cliInstallResult{Path: target}
		if c.needsPath {
			res.Note = fmt.Sprintf("把 %s 加进 PATH 后即可在任意终端使用 dox 命令", c.dir)
		}
		return jsonString(res)
	}
	if lastErr == nil {
		lastErr = errors.New("没有可写的安装位置")
	}
	return "", fmt.Errorf("没有可写的安装位置：%w", lastErr)
}

func (b *DoxBridge) cliStatus() (string, error) {
	if runtime.GOOS == "windows" {
		dir := cliInstallDir()
		target := filepath.Join(dir, "dox.cmd")
		if _, err := os.Stat(target); err != nil {
			return "null", nil
		}
		norm := func(s string) string { return strings.ToLower(strings.TrimRight(s, "/")) }
		inPath := false
		for _, p := range strings.Split(readUserPathReg(), ";") {
			if norm(strings.TrimSpace(p)) == norm(dir) {
				inPath = true
				break
			}
		}
		res := cliInstallResult{Path: target}
		if !inPath {
			res.Note = "目录不在用户 PATH 里（命令还打不到），点「重新安装」会自动补上"
		}
		return jsonString(res)
	}
	home, _ := os.UserHomeDir()
	dirs := []string{"/usr/local/bin", filepath.Join(home, ".local", "bin"), filepath.Join(home, "bin")}
	for _, dir := range dirs {
		target := filepath.Join(dir, "dox")
		if _, err := os.Stat(target); err != nil {
			continue
		}
		res := cliInstallResult{Path: target}
		inPath := false
		for _, p := range strings.Split(os.Getenv("PATH"), ":") {
			if p == dir {
				inPath = true
				break
			}
		}
		if !inPath {
			res.Note = fmt.Sprintf("目录 %s 可能不在 PATH 里，命令打不到的话点「重新安装」看提示", dir)
		}
		return jsonString(res)
	}
	return "null", nil
}

var _ = json.Marshal

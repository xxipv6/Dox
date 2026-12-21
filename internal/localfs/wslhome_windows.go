//go:build windows

package localfs

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/xxipv6/Dox/internal/procutil"
)

// queryWslHome queries the default user's Linux home inside a WSL distro.
func queryWslHome(distro string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "-e", "sh", "-c", `cd "$HOME" && pwd -P`)
	procutil.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "/", err
	}
	home := strings.TrimRight(string(out), "\r\n")
	if !strings.HasPrefix(home, "/") || strings.ContainsAny(home, "\x00\r\n\\") {
		return "/", nil
	}
	return home, nil
}

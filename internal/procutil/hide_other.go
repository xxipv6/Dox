//go:build !windows

package procutil

import "os/exec"

func hideWindow(*exec.Cmd) {}

// Package procutil holds small helpers shared by child-process spawns.
package procutil

import (
	"os/exec"
	"syscall"
)

// HideWindow prevents a console window from flashing when the GUI app spawns
// a console child (Windows only; no-op elsewhere).
func HideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	hideWindow(cmd)
}

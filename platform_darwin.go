//go:build darwin

package main

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// windowsBuildNumber is only defined on Windows (renderer gets undefined elsewhere).
func windowsBuildNumber() *int { return nil }

// systemPrefersDark reads the macOS system appearance (AppleInterfaceStyle is only
// present when dark mode is enabled).
func systemPrefersDark() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "defaults", "read", "-g", "AppleInterfaceStyle").Output()
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "Dark")
}

//go:build !windows && !darwin

package desktop

// windowsBuildNumber is only defined on Windows (renderer gets undefined elsewhere).
func WindowsBuildNumber() *int { return nil }

// systemPrefersDark queries the OS color scheme; overridden per platform when supported.
func SystemPrefersDark() bool { return false }

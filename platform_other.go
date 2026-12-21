//go:build !windows && !darwin

package main

// windowsBuildNumber is only defined on Windows (renderer gets undefined elsewhere).
func windowsBuildNumber() *int { return nil }

// systemPrefersDark queries the OS color scheme; overridden per platform when supported.
func systemPrefersDark() bool { return false }

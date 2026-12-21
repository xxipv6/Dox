//go:build windows

package localpty

// loginShellEnv is Unix-only; Windows terminals inherit the process environment.
func loginShellEnv() map[string]string { return nil }

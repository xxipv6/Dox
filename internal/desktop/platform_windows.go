//go:build windows

package desktop

import (
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// windowsBuildNumber mirrors process.getSystemVersion().split('.')[2] on Windows.
func WindowsBuildNumber() *int {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer k.Close()
	s, _, err := k.GetStringValue("CurrentBuildNumber")
	if err != nil {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return nil
	}
	return &n
}

// systemPrefersDark mirrors Electron nativeTheme.shouldUseDarkColors for 'system' themes.
func SystemPrefersDark() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return false
	}
	return v == 0
}

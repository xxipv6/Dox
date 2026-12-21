//go:build !windows

package localfs

func queryWslHome(distro string) (string, error) { return "/", nil }

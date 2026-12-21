//go:build windows

package localfs

import (
	"golang.org/x/sys/windows"
)

func diskUsageOS(p string) *DiskUsageInfo {
	pathPtr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return nil
	}
	var freeAvail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(pathPtr, &freeAvail, &total, &free); err != nil || total == 0 {
		return nil
	}
	return &DiskUsageInfo{
		Total: int64(total),
		Used:  int64(total - free),
		Avail: int64(freeAvail),
	}
}

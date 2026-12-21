//go:build !windows

package localfs

import "syscall"

func diskUsageOS(p string) *DiskUsageInfo {
	var st syscall.Statfs_t
	if err := syscall.Statfs(p, &st); err != nil {
		return nil
	}
	bsize := uint64(st.Bsize)
	total := bsize * st.Blocks
	avail := bsize * st.Bavail
	if total == 0 {
		return nil
	}
	used := total - bsize*st.Bfree
	return &DiskUsageInfo{Total: int64(total), Used: int64(used), Avail: int64(avail)}
}

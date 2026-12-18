//go:build !windows

package main

import "syscall"

// diskSpace 返回路径所在文件系统的总容量与可用空间（字节）。
func diskSpace(path string) (total, free int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	bs := int64(st.Bsize)
	return int64(st.Blocks) * bs, int64(st.Bavail) * bs, true
}

package main

import "syscall"

// statFS identifies the file system that holds dir.
func statFS(dir string) (fsID, bool) {
	var fs syscall.Statfs_t
	var st syscall.Stat_t
	if syscall.Statfs(dir, &fs) != nil || syscall.Stat(dir, &st) != nil {
		return fsID{}, false
	}
	return fsID{Type: int64(fs.Type), Dev: uint64(st.Dev)}, true
}

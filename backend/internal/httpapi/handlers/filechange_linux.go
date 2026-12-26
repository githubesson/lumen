package handlers

import (
	"os"
	"syscall"
)

// fileChange is a file's inode and when anything about it last changed.
// Unlike its modification time, that can't be set back.
func fileChange(info os.FileInfo) (inode uint64, changed int64) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0
	}
	return st.Ino, st.Ctim.Nano()
}

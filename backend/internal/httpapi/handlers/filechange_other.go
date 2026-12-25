//go:build !linux

package handlers

import "os"

// fileChange is unknown here; size and modification time have to do.
func fileChange(os.FileInfo) (inode uint64, changed int64) { return 0, 0 }

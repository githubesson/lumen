//go:build !linux

package handlers

import "os"

// fileChange is unknown here, so raw downloads can't resume (fileState.etag).
func fileChange(os.FileInfo) (inode uint64, changed int64) { return 0, 0 }

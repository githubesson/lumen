//go:build !linux

package ingest

import "os"

// sameChangeTime is not looked up here; ingest goes by the modification time.
func sameChangeTime(_, _ os.FileInfo) bool { return true }

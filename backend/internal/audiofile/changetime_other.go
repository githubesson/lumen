//go:build !linux && !darwin

package audiofile

import "os"

// SameChangeTime falls back to the caller's modification time check here.
func SameChangeTime(_, _ os.FileInfo) bool { return true }

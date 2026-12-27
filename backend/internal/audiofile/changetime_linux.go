package audiofile

import (
	"os"
	"syscall"
)

// SameChangeTime compares the time of the last write or attribute change,
// which unlike the modification time can't be set back.
func SameChangeTime(before, after os.FileInfo) bool {
	b, ok := before.Sys().(*syscall.Stat_t)
	a, ok2 := after.Sys().(*syscall.Stat_t)
	return ok && ok2 && b.Ctim == a.Ctim
}

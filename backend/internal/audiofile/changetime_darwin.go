package audiofile

import (
	"os"
	"syscall"
)

// SameChangeTime compares the time of the last write or attribute change.
func SameChangeTime(before, after os.FileInfo) bool {
	b, ok := before.Sys().(*syscall.Stat_t)
	a, ok2 := after.Sys().(*syscall.Stat_t)
	return ok && ok2 && b.Ctimespec == a.Ctimespec
}

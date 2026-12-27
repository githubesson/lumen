package ingest

import "syscall"

func renameNoReplace(from, to string) error {
	// syscall.Rename calls MoveFileW, which refuses an existing destination.
	return syscall.Rename(from, to)
}

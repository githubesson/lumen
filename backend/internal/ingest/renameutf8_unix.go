//go:build linux || darwin

package ingest

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func renameNoReplace(from, to string) error {
	return finishRename(from, to, renameExclusive(from, to))
}

// Some mounts reject the exclusive flag even when the kernel supports it.
func finishRename(from, to string, err error) error {
	if err != unix.EINVAL && err != unix.ENOSYS && err != unix.EOPNOTSUPP && err != unix.ENOTSUP {
		return err
	}
	src, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if src.IsDir() {
		// POSIX rename can replace only an empty directory. If someone
		// populates the reservation, neither rename nor rmdir can remove it.
		if err := os.Mkdir(to, 0o700); err != nil {
			return err
		}
		if err := unix.Rename(from, to); err != nil {
			_ = unix.Rmdir(to)
			return err
		}
		return nil
	}

	// A file placeholder could overwrite a concurrent writer. A hard link
	// claims the name with the original content, even across a crash.
	if err := os.Link(from, to); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dst, err := os.Lstat(to)
	if err != nil {
		return err
	}
	if !os.SameFile(src, dst) {
		return os.ErrExist
	}
	return unix.Unlink(from)
}

//go:build !linux && !darwin && !windows

package ingest

import "errors"

// Keep the source in place where we lack an exclusive rename.
func renameNoReplace(from, to string) error {
	return errors.ErrUnsupported
}

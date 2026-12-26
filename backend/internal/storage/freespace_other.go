//go:build !(linux || darwin)

package storage

// FreeBytes is unknown here; the free-space floor is skipped.
func FreeBytes(string) (uint64, bool) { return 0, false }

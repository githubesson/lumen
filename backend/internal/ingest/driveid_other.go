//go:build !linux

package ingest

import "os"

// Elsewhere a drive has no ID, so the songs on it alone tell whether it is there.
func driveID(dir string) (string, error) {
	_, err := os.Stat(dir)
	return "", err
}

func mountsBelow(string) []string { return nil }

//go:build !(linux || darwin)

package ingest

import "io/fs"

// fileIDOf is unknown here.
func fileIDOf(fs.FileInfo) fileID { return fileID{} }

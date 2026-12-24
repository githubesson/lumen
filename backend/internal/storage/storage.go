// Package storage defines the backend-agnostic interface for persisting and
// reading audio files and cover art. A local-filesystem implementation lives
// in this package; an S3-compatible implementation can be added later without
// touching callers.
package storage

import (
	"context"
	"io"
	"time"
)

type ObjectInfo struct {
	Key         string
	Size        int64
	ContentType string
	ModTime     time.Time // last write; zero when the backend doesn't track it
}

type Storage interface {
	// Put writes an object. size may be -1 if unknown.
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (ObjectInfo, error)
	// Get returns a ReadSeekCloser so HTTP range requests can be served directly.
	Get(ctx context.Context, key string) (io.ReadSeekCloser, ObjectInfo, error)
	// Stat returns metadata without opening the body.
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	// Delete removes an object. Missing keys are not an error.
	Delete(ctx context.Context, key string) error
}

// Walker is implemented by backends that can enumerate stored objects. It is
// optional: garbage collection that needs it is skipped on backends without.
type Walker interface {
	// Walk calls fn for every object whose key starts with prefix + "/".
	Walk(ctx context.Context, prefix string, fn func(key string, modTime time.Time) error) error
}

// Toucher is implemented by backends that can refresh an object's
// modification time without rewriting it. It is optional: callers rewrite the
// object on backends without.
type Toucher interface {
	// Touch sets the object's ModTime to now and returns its metadata.
	Touch(ctx context.Context, key string) (ObjectInfo, error)
}

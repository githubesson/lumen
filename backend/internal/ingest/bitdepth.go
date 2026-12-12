package ingest

import (
	"context"
	"os"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/githubesson/lumen/internal/pathsafe"
)

// BackfillBitDepth probes older library files once, including personal uploads
// and files that an ordinary rescan would skip. Read one file at a time and
// release the DB connection before probing. Missing files can retry next boot.
func (s *Service) BackfillBitDepth(ctx context.Context) error {
	type file struct {
		ID   uuid.UUID
		Path string
		Size int64
	}
	var after uuid.UUID
	for {
		rows, err := s.DB.Query(ctx, `
			SELECT id, file_path, file_size FROM tracks
			WHERE id > $1 AND source = 'local' AND deleted_at IS NULL
			  AND bit_depth IS NULL AND file_path ~* '\.(flac|m4a|mp4|wav|ogg)$'
			ORDER BY id LIMIT 128`, after)
		if err != nil {
			return err
		}
		files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
		if err != nil || len(files) == 0 {
			return err
		}
		roots := s.AllRoots(ctx)
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			after = f.ID
			if !pathsafe.WithinAnyRoot(roots, f.Path) {
				continue
			}
			stat, err := os.Lstat(f.Path)
			if err != nil || !stat.Mode().IsRegular() || stat.Size() != f.Size {
				continue
			}
			info, err := ProbeAudio(ctx, f.Path)
			if err != nil || !unchangedSince(f.Path, stat) {
				continue
			}
			// A TIDAL upgrade or re-ingest may have replaced this file.
			_, err = s.DB.Exec(ctx, `
				UPDATE tracks SET bit_depth = $2
				WHERE id = $1 AND bit_depth IS NULL AND deleted_at IS NULL
				  AND file_path = $3 AND file_size = $4`, f.ID, info.BitDepth, f.Path, f.Size)
			if err != nil {
				return err
			}
		}
	}
}

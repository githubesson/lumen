package library

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// MusicDrive is what a rescan noted down about a drive with music on it, to
// know the next time whether it is there.
type MusicDrive struct {
	ID    string    `json:"id"`
	Seen  time.Time `json:"seen"` // the database's clock
	Mount bool      `json:"mount,omitempty"`
}

const musicDrivesKey = "music_drives"

// MusicDrives returns the drives noted down, by the folder each is at.
func (s *Store) MusicDrives(ctx context.Context) (map[string]MusicDrive, error) {
	out := map[string]MusicDrive{}
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT value FROM settings WHERE key = $1`, musicDrivesKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return out, json.Unmarshal(raw, &out)
}

func (s *Store) SaveMusicDrives(ctx context.Context, drives map[string]MusicDrive) error {
	raw, err := json.Marshal(drives)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`, musicDrivesKey, raw)
	return err
}

// LiveFile is the own file of a track in the library.
type LiveFile struct {
	Path  string
	Added time.Time
}

// LiveFiles lists the files under prefixes that tracks play, which end with
// the path separator.
func (s *Store) LiveFiles(ctx context.Context, prefixes []string) ([]LiveFile, error) {
	rows, err := s.db.Query(ctx, `
		SELECT file_path, created_at FROM tracks
		WHERE deleted_at IS NULL AND source = 'local'
		  AND EXISTS (SELECT 1 FROM unnest($1::text[]) pfx WHERE starts_with(file_path, pfx))`, cleanPaths(prefixes))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[LiveFile])
}

package ingest

import (
	"context"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/pathsafe"
)

// setTags gives t the tags in md, as the track of such a file shows them. The
// ids of its artists and album are left to the caller.
func setTags(t *library.TrackInsert, md *Metadata) {
	t.Title, t.Genre, t.Composer, t.Comments, t.ISRC = md.Title, md.Genre, md.Composer, md.Comment, md.ISRC
	t.TrackNo, t.DiscNo, t.Year = md.TrackNo, md.DiscNo, md.Year
	for _, a := range md.Artists {
		t.ArtistNames, t.ArtistRoles = append(t.ArtistNames, a.Name), append(t.ArtistRoles, a.Role)
	}
	if t.AlbumTitle = md.Album; md.Album != "" && !strings.EqualFold(md.AlbumArtist, "Various Artists") {
		t.AlbumArtist = md.AlbumArtist
	}
	if md.Album == "" && len(md.Artists) == 0 {
		t.AlbumTitle = library.CatchAllAlbum
	}
}

// KeepFileTags reads the tags of the shared files that were added before
// Lumen kept them, once each. From then on a correction in a file can be told
// from an edit made in the app, or an album attached from TIDAL. Files that
// changed since they were last read are left to the next rescan, and missing
// ones to the next start.
func (s *Service) KeepFileTags(ctx context.Context) error {
	var after uuid.UUID
	for {
		files, err := s.Library.UntaggedFiles(ctx, after, 128)
		if err != nil || len(files) == 0 {
			return err
		}
		roots := s.AllRoots(ctx)
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			after = f.TrackID
			if !pathsafe.WithinAnyRoot(roots, f.Path) {
				continue
			}
			stat, err := os.Stat(f.Path)
			if err != nil || !stat.Mode().IsRegular() || stat.Size() != f.Size || stat.ModTime().UnixNano() != f.MTimeNS {
				continue
			}
			md, err := ParseFile(f.Path)
			if err != nil || !unchangedSince(f.Path, stat) {
				continue
			}
			t := library.TrackInsert{FilePath: f.Path, Fingerprint: &f.IngestFingerprint}
			setTags(&t, md)
			if err := s.Library.KeepFileTags(ctx, f, t); err != nil {
				return err
			}
		}
	}
}

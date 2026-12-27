package ingest

import (
	"context"
	"encoding/hex"
	"errors"
	"os"

	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/songmatch"
)

// replacedFiles lists the files at paths or in folders that a track plays,
// but that aren't what it last had read: written over with another recording,
// missing or unreadable.
func (s *Service) replacedFiles(ctx context.Context, paths, folders []string) []string {
	files, err := s.Library.TrackFilesAt(ctx, paths, folders)
	if err != nil {
		s.log().Warn("checking replaced files failed", "err", err)
		return nil
	}
	var out []string
	for i, f := range files {
		// Two tracks can't both be right, even if size and date were kept.
		two := i > 0 && files[i-1].Path == f.Path
		info, err := os.Stat(f.Path)
		if !two && err == nil && f.Fingerprint != nil && info.Size() == f.Fingerprint.Size && info.ModTime().UnixNano() == f.Fingerprint.MTimeNS {
			continue
		}
		if len(out) == 0 || out[len(out)-1] != f.Path {
			out = append(out, f.Path)
		}
	}
	return out
}

// settleReplaced looks after the tracks whose file, at one of paths, was
// written over with another recording. By now the new file is ingested, and a
// track whose old recording turned up elsewhere has followed it. For the
// others, that recording is gone. If the new one is the same song, its track
// takes their place (Store.Replace); if not, they leave the library.
//
// went says that the watcher saw the files go before something else came in
// their place. Then a track also leaves if its file is still missing or can't
// be read. Otherwise that may only be a drive that isn't mounted, or a file
// that is still being copied.
func (s *Service) settleReplaced(ctx context.Context, paths []string, went bool) {
	for _, path := range paths {
		if ctx.Err() != nil {
			return
		}
		if !went && s.gone.has(path) {
			continue // the watcher settles it
		}
		var audio []byte
		if info, err := os.Stat(path); err == nil {
			sum, err := library.FileAudio(ctx, s.DB, path)
			if errors.Is(err, library.ErrUnverifiedAudio) {
				continue // ingest protected this recording, including after a remove/create pair
			}
			if err == nil && unchangedSince(path, info) {
				audio, _ = hex.DecodeString(sum)
			}
		}
		if audio == nil && !went {
			continue
		}
		if audio != nil {
			known, err := s.replaceTracks(ctx, path, audio)
			if err != nil {
				s.log().Warn("replacing the tracks of a file failed", "path", path, "err", err)
				continue
			}
			if !known && !went {
				continue
			}
		}
		if err := s.Library.SoftDeleteReplaced(ctx, path, audio); err != nil {
			s.log().Warn("soft delete of a replaced file failed", "path", path, "err", err)
		}
	}
}

// settleContested settles the files that a rescan, by now over, found written
// over, along with any that earlier versions left with two tracks.
func (s *Service) settleContested(ctx context.Context) {
	paths, err := s.Library.ContestedPaths(ctx)
	if err != nil {
		s.log().Warn("looking for replaced files failed", "err", err)
	} else if len(paths) > 0 {
		s.settleReplaced(ctx, s.replacedFiles(ctx, paths, nil), false)
	}
}

// replaceTracks lets the track with audio, which is at path now, take the place
// of those that had the same song there. known is false if there is no such
// track.
func (s *Service) replaceTracks(ctx context.Context, path string, audio []byte) (known bool, err error) {
	s.playOtherCopies(ctx, []string{path}, nil)
	var t library.TrackInsert
	// A name every such file gets doesn't say which song it is.
	if md, err := ParseFile(path); err == nil && !md.Untitled && songmatch.Named(md.Title, joinArtistNames(md.Artists)) {
		setTags(&t, md)
	}
	known, replaced, err := s.Library.Replace(ctx, path, audio, t)
	for _, id := range replaced {
		s.log().Info("file replaced by another recording of the song, its new track takes over", "path", path, "from", id)
	}
	return known, err
}

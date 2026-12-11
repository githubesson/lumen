package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
)

var (
	// errBadTrackRef marks a track id that doesn't parse. It and
	// tidal.ErrInvalidID, for a TIDAL id TIDAL could never have issued, are
	// the resolve failures that are the caller's mistake.
	errBadTrackRef = errors.New("bad track id")
	// errTIDALLookup marks a failed TIDAL lookup of a track being
	// materialized, which is TIDAL's failure rather than the server's.
	errTIDALLookup = errors.New("tidal track lookup failed")
)

// writeTIDALUnavailable answers the TIDAL failures every endpoint reports
// alike: 503 when TIDAL isn't set up, and 502 with TIDAL's reason when it
// refused (refusedLead, see tidalRefusalText). It reports whether err was
// one of them, leaving any other error to the caller.
func writeTIDALUnavailable(w http.ResponseWriter, err error, refusedLead string) bool {
	switch {
	case errors.Is(err, tidal.ErrNotConfigured):
		http.Error(w, "tidal proxy is not configured", http.StatusServiceUnavailable)
	case errors.Is(err, tidal.ErrRefused):
		http.Error(w, tidalRefusalText(refusedLead, err), http.StatusBadGateway)
	default:
		return false
	}
	return true
}

// writeTIDALError answers a failed TIDAL lookup: writeTIDALUnavailable, and
// a 502 with fallback for any other failure.
func writeTIDALError(w http.ResponseWriter, err error, refusedLead, fallback string) {
	if !writeTIDALUnavailable(w, err, refusedLead) {
		http.Error(w, fallback, http.StatusBadGateway)
	}
}

// writeTrackResolveError answers a failure to resolve a request's track id,
// which may have looked the track up on TIDAL. As in writeStoreError, only a
// malformed id is a 400: a track that doesn't exist or that the viewer can't
// see is a 404, TIDAL failing a 502 (503 when it isn't set up), and anything
// else, such as a database error, a 500 the client can retry.
func writeTrackResolveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errBadTrackRef), errors.Is(err, tidal.ErrInvalidID):
		http.Error(w, "bad track id", http.StatusBadRequest)
	case errors.Is(err, library.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, errTIDALLookup), errors.Is(err, tidal.ErrNotConfigured):
		writeTIDALError(w, err, "TIDAL refused this track", "tidal track lookup failed")
	default:
		if !errors.Is(err, context.Canceled) {
			slog.Error("track id resolve failed", "err", err)
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func materializeTIDALTrack(ctx context.Context, lib *library.Store, tidalClient *tidal.Client, tidalID string) (uuid.UUID, error) {
	// A track saved by playlist auto-download is referenced by its local copy
	// from then on, so adds, favorites, and plays all land on the same row.
	if id, err := lib.DownloadedTIDALTrack(ctx, tidalID); err == nil {
		return id, nil
	} else if !errors.Is(err, library.ErrNotFound) {
		return uuid.Nil, err
	}
	if tidalClient == nil {
		return uuid.Nil, tidal.ErrNotConfigured
	}
	if id, err := lib.TrackIDForExternal(ctx, trackref.SourceTIDAL, tidalID); err == nil {
		return id, nil
	} else if !errors.Is(err, library.ErrNotFound) {
		return uuid.Nil, err
	}
	t, err := tidalClient.Track(ctx, tidalID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: %w", errTIDALLookup, err)
	}
	return lib.UpsertRemoteTrack(ctx, library.RemoteTrackInput{
		Source:      trackref.SourceTIDAL,
		ExternalID:  t.ID,
		Title:       t.Title,
		ArtistNames: t.Artists,
		AlbumTitle:  t.AlbumTitle,
		AlbumArtist: t.AlbumArtist,
		DurationMS:  t.DurationMS,
		TrackNo:     t.TrackNo,
		DiscNo:      t.DiscNo,
		Year:        t.Year,
		ISRC:        t.ISRC,
		CoverID:     t.CoverID,
		CoverURL:    t.CoverURL,
		Metadata:    t.Metadata(),
	})
}

// resolveTrackEntries batches existing rows and then walks the request in
// order. This preserves duplicates and the first error, and only materializes
// a missing TIDAL track when an add actually reaches it.
func resolveTrackEntries(ctx context.Context, lib *library.Store, client *tidal.Client, viewer uuid.UUID, raw []string, createRemote bool) ([]library.TrackRow, error) {
	refs := make([]trackref.Ref, 0, min(len(raw), maxPlaylistTrackAddBatch))
	var localIDs []uuid.UUID
	var tidalIDs []string
	var parseErr error
	for _, value := range raw {
		ref, err := trackref.Parse(value)
		if err != nil {
			parseErr = fmt.Errorf("%w: %w", errBadTrackRef, err)
			break
		}
		refs = append(refs, ref)
		if ref.Source == trackref.SourceLocal {
			localIDs = append(localIDs, ref.LocalID)
		} else {
			tidalIDs = append(tidalIDs, dbtext.Clean(ref.ID))
		}
	}

	if len(refs) == 0 {
		return nil, parseErr
	}
	local, err := lib.VisibleTrackRows(ctx, viewer, localIDs)
	if err != nil {
		return nil, err
	}
	// Clients may send the UUID of a TIDAL row from before auto-download.
	for _, row := range local {
		if row.TIDALID != "" {
			tidalIDs = append(tidalIDs, strings.TrimSpace(row.TIDALID))
		}
	}
	remote, err := lib.TIDALTrackRows(ctx, tidalIDs)
	if err != nil {
		return nil, err
	}
	out := make([]library.TrackRow, 0, len(refs))
	for _, ref := range refs {
		if ref.Source == trackref.SourceLocal {
			row, ok := local[ref.LocalID]
			if !ok {
				return nil, library.ErrNotFound
			}
			if row.TIDALID != "" {
				if saved := remote[strings.TrimSpace(row.TIDALID)]; saved.Saved {
					row.ID, row.ShownID = saved.ID, saved.ShownID
				}
			}
			out = append(out, row)
			continue
		}
		key := dbtext.Clean(ref.ID)
		row, ok := remote[key]
		if createRemote && client == nil && !row.Saved {
			return nil, tidal.ErrNotConfigured
		}
		if !ok {
			if !createRemote {
				return nil, library.ErrNotFound
			}
			id, err := materializeTIDALTrack(ctx, lib, client, ref.ID)
			if err != nil {
				return nil, err
			}
			shown, err := lib.ShownTrack(ctx, id)
			if err != nil {
				return nil, err
			}
			row = library.TrackRow{ID: id, ShownID: shown}
			remote[key] = row
		}
		row.TIDALID = ref.ID
		out = append(out, row)
	}
	if parseErr != nil {
		return nil, parseErr
	}
	return out, nil
}

func resolveTrackRowID(ctx context.Context, lib *library.Store, tidalClient *tidal.Client, viewer uuid.UUID, raw string, createRemote bool) (uuid.UUID, error) {
	rows, err := resolveTrackEntries(ctx, lib, tidalClient, viewer, []string{raw}, createRemote)
	if err != nil {
		return uuid.Nil, err
	}
	return rows[0].ID, nil
}

// resolveSongRowID follows the link to the shown track for song-level writes.
func resolveSongRowID(ctx context.Context, lib *library.Store, tidalClient *tidal.Client, viewer uuid.UUID, raw string, createRemote bool) (uuid.UUID, error) {
	rows, err := resolveTrackEntries(ctx, lib, tidalClient, viewer, []string{raw}, createRemote)
	if err != nil {
		return uuid.Nil, err
	}
	return rows[0].ShownID, nil
}

// Removal only touches the caller's own rows and must keep working after
// a soft delete, so it deliberately skips the visibility check.
func resolveTrackRowIDForRemoval(ctx context.Context, lib *library.Store, raw string) (uuid.UUID, error) {
	ref, err := trackref.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: %w", errBadTrackRef, err)
	}
	if ref.Source == trackref.SourceLocal {
		id, _, err := lib.ResolveSavedTIDAL(ctx, ref.LocalID)
		return id, err
	}
	id, err := lib.DownloadedTIDALTrack(ctx, ref.ID)
	if errors.Is(err, library.ErrNotFound) {
		return lib.TrackIDForExternal(ctx, trackref.SourceTIDAL, ref.ID)
	}
	return id, err
}

func sourceOrLocal(source string) string {
	if source == "" {
		return trackref.SourceLocal
	}
	return source
}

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
	"github.com/githubesson/lumen/internal/dbutil"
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
	// Metadata comes from TIDAL's own answers, never from the caller.
	tracks, err := tidalClient.Tracks(ctx, []string{tidalID})
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: %w", errTIDALLookup, err)
	}
	ids, err := lib.InsertRemoteTracks(ctx, []library.RemoteTrackInput{tidalTrackInput(tracks[0])})
	if err != nil {
		return uuid.Nil, err
	}
	return ids[0], nil
}

// tidalLookup is what TIDAL said about a track, asked before the request got
// to it to save time. An error only counts once the request does get to it.
type tidalLookup struct {
	track tidal.Track
	err   error
}

// lookUpTIDALTracks adds TIDAL's answers for these ids to ahead, up to the
// first failure.
func lookUpTIDALTracks(ctx context.Context, tidalClient *tidal.Client, ids []string, ahead map[string]tidalLookup) {
	tracks, err := tidalClient.Tracks(ctx, ids)
	for i, t := range tracks {
		ahead[dbtext.Clean(ids[i])] = tidalLookup{track: t}
	}
	if err != nil {
		ahead[dbtext.Clean(ids[len(tracks)])] = tidalLookup{err: fmt.Errorf("%w: %w", errTIDALLookup, err)}
	}
}

// createTIDALTracks adds rows for the tracks with these ids that TIDAL has
// answered for, up to the first it hasn't, and puts the row ids in created.
// The tracks before a failed one stay added, so a retry of a large add carries
// on from there.
func createTIDALTracks(ctx context.Context, lib *library.Store, tidalIDs []string, ahead map[string]tidalLookup, created map[string]uuid.UUID) error {
	var inputs []library.RemoteTrackInput
	for _, id := range tidalIDs {
		found, ok := ahead[dbtext.Clean(id)]
		if !ok || found.err != nil {
			break
		}
		inputs = append(inputs, tidalTrackInput(found.track))
	}
	ids, err := lib.InsertRemoteTracks(ctx, inputs)
	for i, id := range ids {
		created[dbtext.Clean(tidalIDs[i])] = id
	}
	return err
}

func tidalTrackInput(t tidal.Track) library.RemoteTrackInput {
	return library.RemoteTrackInput{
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
	}
}

type trackBatch struct {
	local  map[uuid.UUID]library.TrackRow
	remote map[string]library.TrackRow
}

// Preserve the failing selection for callers that can offer a correction.
type missingTrack struct{ index int }

func (*missingTrack) Error() string { return library.ErrNotFound.Error() }
func (*missingTrack) Unwrap() error { return library.ErrNotFound }

func lookupTrackBatch(ctx context.Context, lib *library.Store, viewer uuid.UUID, refs []trackref.Ref) (trackBatch, error) {
	var localIDs []uuid.UUID
	var tidalIDs []string
	for _, ref := range refs {
		if ref.Source == trackref.SourceLocal {
			localIDs = append(localIDs, ref.LocalID)
		} else {
			tidalIDs = append(tidalIDs, dbtext.Clean(ref.ID))
		}
	}

	local, err := lib.VisibleTrackRows(ctx, viewer, localIDs)
	if err != nil {
		return trackBatch{}, err
	}
	// Clients may send the UUID of a TIDAL row from before auto-download.
	for _, row := range local {
		if row.TIDALID != "" {
			tidalIDs = append(tidalIDs, strings.TrimSpace(row.TIDALID))
		}
	}
	remote, err := lib.TIDALTrackRows(ctx, tidalIDs)
	return trackBatch{local: local, remote: remote}, err
}

// tidalCreateBatch is how many new TIDAL tracks an add looks up and saves
// before it moves on to the next ones. Whatever was saved outlives a request
// that runs out of time.
const tidalCreateBatch = 50

// missingTIDALTracks lists the first ref's track and the next ones without a
// row either. It stops at a local track the viewer can't use, which fails the
// request before any track after it is needed.
func missingTIDALTracks(refs []trackref.Ref, batch trackBatch, created map[string]uuid.UUID) []string {
	var ids []string
	listed := map[string]bool{}
	for _, ref := range refs {
		if ref.Source == trackref.SourceLocal {
			if _, ok := batch.local[ref.LocalID]; !ok {
				break
			}
			continue
		}
		key := dbtext.Clean(ref.ID)
		_, known := batch.remote[key]
		_, made := created[key]
		if known || made || listed[key] {
			continue
		}
		listed[key] = true
		if ids = append(ids, ref.ID); len(ids) == tidalCreateBatch {
			break
		}
	}
	return ids
}

// After a network fetch, refresh through the next batch of likely misses. This
// avoids repeatedly querying the entire suffix when importing many new tracks.
// The old rows are only a sizing hint, never used to resolve the next batch.
func refreshBatchSize(refs []trackref.Ref, known map[string]library.TrackRow) int {
	if known == nil {
		return 1 // A failed batch forced single-item lookups.
	}
	misses := 0
	for i, ref := range refs {
		if ref.Source == trackref.SourceTIDAL {
			if _, ok := known[dbtext.Clean(ref.ID)]; !ok {
				if misses++; misses == tidalCreateBatch {
					return i + 1
				}
			}
		}
	}
	return len(refs)
}

// resolveTrackEntries batches existing rows and then walks the request in
// order. This preserves duplicates and the first error, and only materializes
// missing TIDAL tracks when an add actually reaches them. They are looked up
// and saved a batch at a time, but only with every track before them resolved.
func resolveTrackEntries(ctx context.Context, lib *library.Store, client *tidal.Client, viewer uuid.UUID, raw []string, createRemote bool) ([]library.TrackRow, error) {
	refs := make([]trackref.Ref, 0, min(len(raw), maxPlaylistTrackAddBatch))
	var parseErr error
	for _, value := range raw {
		ref, err := trackref.Parse(value)
		if err != nil {
			parseErr = fmt.Errorf("%w: %w", errBadTrackRef, err)
			break
		}
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return nil, parseErr
	}

	// The library is still read after the request ends, for a few seconds, so
	// that what TIDAL answered by then can be saved.
	db, cancel := dbutil.Outlast(ctx)
	defer cancel()
	out := make([]library.TrackRow, 0, len(refs))
	batch, err := lookupTrackBatch(db, lib, viewer, refs)
	known := batch.remote
	ahead := map[string]tidalLookup{}
	created := map[string]uuid.UUID{}
	end := len(refs)
	for i := 0; i < len(refs); i++ {
		ref := refs[i]
		if i == end {
			end = i + refreshBatchSize(refs[i:], known)
			batch, err = lookupTrackBatch(db, lib, viewer, refs[i:end])
		}
		if err != nil && end > i+1 {
			// A failed batch may include later references. Resolve in order
			// so their failures cannot mask an earlier missing track.
			known = nil
			end = i + 1
			batch, err = lookupTrackBatch(db, lib, viewer, refs[i:end])
		}
		if err != nil {
			return nil, err
		}
		if ref.Source == trackref.SourceLocal {
			row, ok := batch.local[ref.LocalID]
			if !ok {
				return nil, &missingTrack{index: i}
			}
			if row.TIDALID != "" {
				if saved := batch.remote[strings.TrimSpace(row.TIDALID)]; saved.Saved {
					row.ID, row.ShownID = saved.ID, saved.ShownID
				}
			}
			out = append(out, row)
			continue
		}
		key := dbtext.Clean(ref.ID)
		row, ok := batch.remote[key]
		if createRemote && client == nil && !row.Saved {
			return nil, tidal.ErrNotConfigured
		}
		if !ok {
			if !createRemote {
				return nil, library.ErrNotFound
			}
			if _, made := created[key]; !made {
				missing := missingTIDALTracks(refs[i:end], batch, created)
				found, asked := ahead[key]
				if !asked {
					lookUpTIDALTracks(ctx, client, missing, ahead)
					// Rows, visibility and saved copies may have changed
					// meanwhile: refresh them and come back to this track.
					end = i
					i--
					continue
				}
				if found.err != nil {
					return nil, found.err
				}
				if err := createTIDALTracks(ctx, lib, missing, ahead, created); err != nil {
					return nil, err
				}
			}
			// It wasn't there a moment ago, so it isn't linked to another track.
			row = library.TrackRow{ID: created[key], ShownID: created[key]}
			if known != nil {
				known[key] = row
			}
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

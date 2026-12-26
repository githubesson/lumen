package integration

import (
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

// Artists, albums and track titles have an index of their own, and Postgres
// refuses a row whose entry is too long for one. A whole song was refused for
// it, wherever the name came from.
func TestLongNamesAreCutToFitTheirIndexes(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	root := t.TempDir()
	tag := "Long " + uuid.NewString()[:8] + " "
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM ingest_errors WHERE starts_with(file_path, $1)`, root)
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path, $1) OR starts_with(external_id, $2)`, root, tag)
		pool.Exec(bg, `DELETE FROM albums WHERE starts_with(title, $1)`, tag)
		pool.Exec(bg, `DELETE FROM artists WHERE starts_with(name, $1)`, tag)
	})
	// Random letters, as Postgres compresses a repetitive name into fitting.
	// The capital grows from two bytes to three when it is lower-cased.
	long := func(name string) string {
		b := []rune(strings.Repeat(" ", 6000))
		for i := range b {
			b[i] = []rune("abcdefghijklmnopqrstuvwxyzȺȾ")[rand.IntN(28)]
		}
		return tag + name + string(b)
	}
	lib := library.NewStore(pool)
	svc := &ingest.Service{
		DB: pool, Library: lib, Storage: storage.NewLocal(root), MusicRoot: root,
		Roots:  func(context.Context) []string { return []string{root} },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	title, artist, band, album := long("title"), long("artist"), long("band"), long("album")
	var albums []uuid.UUID
	var track uuid.UUID
	for _, song := range []string{"one", "two"} {
		path := filepath.Join(root, song+".flac")
		writeFLAC(t, path, tag+song, "TITLE="+title, "ARTIST="+artist, "ALBUMARTIST="+band, "ALBUM="+album)
		out := svc.IngestFile(ctx, path)
		if out.Err != nil || !out.Inserted {
			t.Fatalf("ingest: inserted %t, %v", out.Inserted, out.Err)
		}
		track = out.TrackID
		var id uuid.UUID
		var gotTitle, gotArtist, gotBand, gotAlbum string
		if err := pool.QueryRow(ctx, `
			SELECT al.id, t.title, ar.name, band.name, al.title
			FROM tracks t JOIN albums al ON al.id = t.album_id JOIN artists band ON band.id = al.album_artist_id
			JOIN track_artists ta ON ta.track_id = t.id JOIN artists ar ON ar.id = ta.artist_id
			WHERE t.id = $1`, track).Scan(&id, &gotTitle, &gotArtist, &gotBand, &gotAlbum); err != nil {
			t.Fatal(err)
		}
		for _, n := range [][2]string{{gotTitle, title}, {gotArtist, artist}, {gotBand, band}, {gotAlbum, album}} {
			if cut, ok := strings.CutSuffix(n[0], "…"); !ok || !strings.HasPrefix(n[1], cut) {
				t.Errorf("%.40q was saved as %d bytes", n[1], len(n[0]))
			}
		}
		albums = append(albums, id)
	}
	if albums[0] != albums[1] {
		t.Error("two songs of one album were put on two")
	}

	// A copy with fuller tags hands them to a bare original.
	bare, full := filepath.Join(root, "bare.flac"), filepath.Join(root, "full.flac")
	writeFLAC(t, bare, tag+"copy")
	writeFLAC(t, full, tag+"copy", "TITLE="+long("copy"), "ARTIST="+artist, "ALBUM="+album)
	for _, path := range []string{bare, full} {
		if out := svc.IngestFile(ctx, path); out.Err != nil {
			t.Errorf("%s: %v", filepath.Base(path), out.Err)
		}
	}

	// Edits and TIDAL tracks save names too.
	newTitle, newAlbum := long("new title"), long("new album")
	if err := lib.UpdateTrack(ctx, track, library.TrackPatch{Title: &newTitle, AlbumTitle: &newAlbum, Artists: &[]string{long("new artist")}}); err != nil {
		t.Errorf("editing a track: %v", err)
	}
	if err := lib.UpdateAlbum(ctx, albums[0], library.AlbumPatch{Title: &newTitle, AlbumArtist: &band}); err != nil {
		t.Errorf("editing an album: %v", err)
	}
	if _, err := lib.UpsertRemoteTrack(ctx, library.RemoteTrackInput{
		Source: "tidal", ExternalID: tag + "1", Title: long("remote"), ArtistNames: []string{long("remote artist")}, AlbumTitle: long("remote album"),
	}); err != nil {
		t.Errorf("a TIDAL track: %v", err)
	}
}

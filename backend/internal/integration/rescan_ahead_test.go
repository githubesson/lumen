package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/storage"
)

// pictureTag is a Vorbis comment holding embedded art, for writeFLAC.
func pictureTag(data []byte) string {
	be := func(b []byte, n int) []byte { return binary.BigEndian.AppendUint32(b, uint32(n)) }
	b := be(nil, 3)
	b = be(b, len("image/jpeg"))
	b = append(b, "image/jpeg"...)
	for range 5 {
		b = be(b, 0) // description, width, height, depth, colors
	}
	b = be(b, len(data))
	return "METADATA_BLOCK_PICTURE=" + base64.StdEncoding.EncodeToString(append(b, data...))
}

func coverJPEG(t *testing.T, shade int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for i := range 256 {
		img.Set(i%16, i/16, color.RGBA{R: uint8(shade), G: uint8(shade * 7), B: uint8(i), A: 255})
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// writeAlbumTree writes files whose rows depend on the order they are
// ingested in: a cover per track, artists spelled differently from file to
// file, and copies of one recording with more or fewer tags.
func writeAlbumTree(t *testing.T, root, sfx string) (files int) {
	t.Helper()
	add := func(rel, audio string, comments ...string) {
		writeFLAC(t, filepath.Join(root, rel), "ahead-"+sfx+audio, comments...)
		files++
	}
	for a := range 4 {
		for n := range 8 {
			artist, guest := "Ahead Artist "+sfx, fmt.Sprintf("Ahead Guest %d %s", (a+n)%3, sfx)
			if n%3 == a%3 {
				artist, guest = strings.ToUpper(guest), strings.ToUpper(artist)
			}
			add(fmt.Sprintf("album %d/%02d.flac", a, n), fmt.Sprintf("%d-%d", a, n),
				fmt.Sprintf("TITLE=%d-%d", a, n), "ARTIST="+artist+" feat. "+guest, fmt.Sprintf("ALBUM=Ahead %d %s", a, sfx),
				fmt.Sprintf("DATE=%d", 2000+n), pictureTag(coverJPEG(t, a*8+n)))
		}
	}
	for n := range 6 {
		audio := fmt.Sprintf("dup-%d", n)
		full := []string{"TITLE=Dup " + audio, "ARTIST=Ahead Artist " + sfx, "ALBUM=Ahead 0 " + sfx}
		add(fmt.Sprintf("copies/%d a.flac", n), audio)
		add(fmt.Sprintf("copies/%d b.flac", n), audio, full[n%3:]...)
		add(fmt.Sprintf("more copies/%d.flac", n), audio, full...)
	}
	broken := filepath.Join(root, "copies", "broken.flac")
	if err := os.WriteFile(broken, []byte("not a flac"), 0600); err != nil {
		t.Fatal(err)
	}
	return files + 1
}

func scanService(pool *pgxpool.Pool, root string, store storage.Storage) *ingest.Service {
	return &ingest.Service{
		DB: pool, Library: library.NewStore(pool), Storage: store, MusicRoot: root,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// scannedRows is everything a scan of root left behind, in commit order, with
// root and sfx taken out. It then removes it, so another scan starts afresh.
func scannedRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, root, sfx string) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT concat_ws('|', t.file_path, t.title, a.title, a.release_year, a.is_compilation, a.cover_art_path,
			t.year, t.file_size, t.ingested_file_size,
			(SELECT string_agg(ar.name||':'||ta.role, ',' ORDER BY ta.position) FROM track_artists ta JOIN artists ar ON ar.id=ta.artist_id WHERE ta.track_id=t.id),
			(SELECT string_agg(concat_ws('+', x.file_path, x.title, x.artist_names, x.album_title), ',' ORDER BY x.id) FROM track_aliases x WHERE x.track_id=t.id))
		 FROM tracks t LEFT JOIN albums a ON a.id=t.album_id WHERE starts_with(t.file_path,$1) AND $2<>'' ORDER BY t.created_at`,
		`SELECT name FROM artists WHERE name ILIKE '%'||$2 AND $1<>'' ORDER BY created_at, name`,
		`SELECT file_path||error FROM ingest_errors WHERE starts_with(file_path,$1) AND $2<>'' ORDER BY id`,
	} {
		rows, err := pool.Query(ctx, q, root, sfx)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, strings.ReplaceAll(row, root, ""))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`DELETE FROM tracks WHERE starts_with(file_path,$1) AND $2<>''`,
		`DELETE FROM ingest_errors WHERE starts_with(file_path,$1) AND $2<>''`,
		`DELETE FROM albums WHERE title LIKE 'Ahead %'||$2 AND $1<>''`,
		`DELETE FROM artists WHERE name ILIKE '%'||$2 AND $1<>''`,
	} {
		if _, err := pool.Exec(ctx, q, root, sfx); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// Reading ahead must not show in the result: a rescan leaves the rows, and
// the files, that ingesting one file after the other does.
func TestRescanMatchesOneFileAtATime(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	sfx := uuid.NewString()[:8]
	var rows, left [2][]string
	for i := range 2 {
		root := t.TempDir()
		total := writeAlbumTree(t, root, sfx)
		svc := scanService(pool, root, storage.NewLocal(root))
		if i == 0 {
			err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && ingest.IsSupported(path) {
					svc.IngestFile(ctx, path)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		} else {
			p := &ingest.RescanProgress{}
			if err := svc.Rescan(ctx, p); err != nil {
				t.Fatal(err)
			}
			if p.Total.Load() != int64(total) || p.Processed.Load() != int64(total) || p.Errored.Load() != 1 ||
				p.Inserted.Load() != 4*8+6 || p.Dedup.Load() != 12 {
				t.Fatalf("total=%d processed=%d inserted=%d dedup=%d errored=%d of %d files",
					p.Total.Load(), p.Processed.Load(), p.Inserted.Load(), p.Dedup.Load(), p.Errored.Load(), total)
			}
		}
		if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			left[i] = append(left[i], strings.TrimPrefix(path, root))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		rows[i] = scannedRows(t, ctx, pool, root, sfx)
	}
	if len(rows[0]) < 4*8+6 || !reflect.DeepEqual(rows[0], rows[1]) {
		for i := range min(len(rows[0]), len(rows[1])) {
			if rows[0][i] != rows[1][i] {
				t.Fatalf("row %d\none at a time: %s\nrescan:        %s", i, rows[0][i], rows[1][i])
			}
		}
		t.Fatalf("%d rows one at a time, %d from a rescan", len(rows[0]), len(rows[1]))
	}
	if !reflect.DeepEqual(left[0], left[1]) {
		t.Fatalf("files left\none at a time: %v\nrescan:        %v", left[0], left[1])
	}
}

// heldStore calls hold before it stores the object at key.
type heldStore struct {
	storage.Storage
	key  string
	hold func() error
}

func (s *heldStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) (storage.ObjectInfo, error) {
	if key == s.key {
		if err := s.hold(); err != nil {
			return storage.ObjectInfo{}, err
		}
	}
	return s.Storage.Put(ctx, key, r, size, contentType)
}

// coverKey is where a scan stores the cover made from picture.
func coverKey(t *testing.T, picture []byte) string {
	t.Helper()
	key, err := (&ingest.Service{Storage: storage.NewLocal(t.TempDir())}).StoreCoverImage(context.Background(), picture, "")
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func waitFor(t *testing.T, what string, done func() bool) error {
	for deadline := time.Now().Add(time.Minute); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Errorf("timed out waiting for %s", what)
			return errors.New(what)
		}
	}
	return nil
}

// A slow cover must not stop the scan from reading on, and nothing after it
// may be ingested before it.
func TestRescanReadsAheadOfSlowCover(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	sfx := uuid.NewString()[:8]
	root := t.TempDir()
	writeAlbumTree(t, root, sfx)
	t.Cleanup(func() { scannedRows(t, context.Background(), pool, root, sfx) })
	p := &ingest.RescanProgress{}
	first := coverKey(t, coverJPEG(t, 0))
	store := &heldStore{Storage: storage.NewLocal(root), key: first, hold: func() error {
		err := waitFor(t, "the scan to read ahead", func() bool { return p.Total.Load() >= 8 })
		if n := p.Processed.Load(); n != 0 {
			t.Errorf("%d files overtook the first", n)
		}
		return err
	}}
	if err := scanService(pool, root, store).Rescan(ctx, p); err != nil {
		t.Fatal(err)
	}
}

// A file can be overwritten in place while it waits its turn, with its size
// and modification time as before. Nothing may be decided, least of all which
// copy to delete, from what it held when it was read.
func TestRescanKeepsAudioReplacedWhileQueued(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ingest compares change times on Linux only")
	}
	ctx, pool := openRedteamDB(t)
	sfx := uuid.NewString()[:8]
	root := t.TempDir()
	t.Cleanup(func() { scannedRows(t, context.Background(), pool, root, sfx) })
	audio := func(name string) string { return "ahead-" + sfx + "-" + name }
	full := []string{"TITLE=Full", "ARTIST=Ahead Artist " + sfx, "ALBUM=Ahead 0 " + sfx}
	write := func(rel, content string, comments ...string) string {
		path := filepath.Join(root, rel)
		writeFLAC(t, path, audio(content), comments...)
		return path
	}

	// Already in the library: an untagged track, and a user's own upload.
	untagged := write("z/untagged.flac", "adopt")
	var user uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ($1,'x','user') RETURNING id`,
		"ahead_"+sfx).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, user) })
	upload := write(".users/"+user.String()+"/upload.flac", "promote")
	svc := scanService(pool, root, storage.NewLocal(root))
	for path, owner := range map[string]*uuid.UUID{untagged: nil, upload: &user} {
		if out := svc.IngestFileAs(ctx, path, owner, false); out.Err != nil || !out.Inserted {
			t.Fatalf("%s = %+v", path, out)
		}
	}

	held := coverJPEG(t, 1)
	paths := []string{
		write("0.flac", "held", append(full, pictureTag(held))...),
		write("1 replaced.flac", "first"), // the copy of it that follows is now the only one
		write("2.flac", "first"),
		write("3.flac", "second"),
		write("4 replaced.flac", "second"),         // no longer a duplicate of 3
		write("5 replaced.flac", "adopt", full...), // nor a fuller copy of the untagged track
		write("6 replaced.flac", "promote"),        // nor a shared copy of the upload
		untagged, upload,
	}
	p := &ingest.RescanProgress{}
	svc.Storage = &heldStore{Storage: svc.Storage, key: coverKey(t, held), hold: func() error {
		// The untagged track is walked last, so by then all others are read.
		if err := waitFor(t, "the scan to read ahead", func() bool { return p.Total.Load() == 8 }); err != nil {
			return err
		}
		for _, path := range paths {
			if !strings.HasSuffix(path, " replaced.flac") {
				continue
			}
			stat, err := os.Stat(path)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			copy(data[len(data)-6:], fmt.Sprintf("new %2s", filepath.Base(path)[:1]))
			if err := os.WriteFile(path, data, 0o600); err != nil {
				return err
			}
			if err := os.Chtimes(path, time.Time{}, stat.ModTime()); err != nil {
				return err
			}
		}
		return nil
	}}
	if err := svc.Rescan(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		sum, err := ingest.AudioSHA256(ctx, path)
		if err != nil {
			t.Errorf("audio lost: %v", err)
			continue
		}
		var found string
		if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT encode(audio_sha256,'hex') FROM tracks WHERE file_path=$1),'none')`, path).Scan(&found); err != nil {
			t.Fatal(err)
		}
		if found != sum {
			t.Errorf("%s: the library has audio %s, the file %s", strings.TrimPrefix(path, root), found, sum)
		}
	}
}

// A cancelled scan stops where it is: files already read are not ingested or
// reported as failed, and the next scan ends where an undisturbed one does.
func TestRescanCancelledThenResumed(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	sfx := uuid.NewString()[:8]
	var rows [2][]string
	for i := range 2 {
		root := t.TempDir()
		total := int64(writeAlbumTree(t, root, sfx))
		svc := scanService(pool, root, storage.NewLocal(root))
		if i == 1 {
			scanCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			p := &ingest.RescanProgress{}
			// The sixth file waits here, so exactly five can be ingested.
			sixth := coverKey(t, coverJPEG(t, 5))
			svc.Storage = &heldStore{Storage: svc.Storage, key: sixth, hold: func() error {
				defer cancel()
				return waitFor(t, "files to be ingested", func() bool { return p.Processed.Load() >= 5 })
			}}
			if err := svc.Rescan(scanCtx, p); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled scan = %v", err)
			}
			// Only the file being written when the scan was cancelled may fail.
			processed, failed := p.Processed.Load(), p.Errored.Load()
			if processed >= total/2 || failed > 1 {
				t.Fatalf("cancelled scan went on: %d of %d processed, %d failed", processed, total, failed)
			}
			var kept, errs int64
			if err := pool.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM tracks WHERE starts_with(file_path,$1)),
				(SELECT COUNT(*) FROM ingest_errors WHERE starts_with(file_path,$1))`, root).Scan(&kept, &errs); err != nil {
				t.Fatal(err)
			}
			if kept < processed-failed || kept > processed || errs != 0 {
				t.Fatalf("cancelled scan left %d tracks and %d errors for %d files, %d failed", kept, errs, processed, failed)
			}
		}
		p := &ingest.RescanProgress{}
		if err := svc.Rescan(ctx, p); err != nil {
			t.Fatal(err)
		}
		if p.Processed.Load() != total || p.Errored.Load() != 1 {
			t.Fatalf("scan processed %d of %d, %d failed", p.Processed.Load(), total, p.Errored.Load())
		}
		rows[i] = scannedRows(t, ctx, pool, root, sfx)
	}
	if !reflect.DeepEqual(rows[0], rows[1]) {
		t.Fatalf("undisturbed: %q\ncancelled and resumed: %q", rows[0], rows[1])
	}
}

// The duplicate check of a new shared file may not read the whole table, nor,
// where most tracks are personal, the whole index of those.
func TestInsertTrackFindsDuplicatesByIndex(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	for name, personal := range map[string]int{"shared": 0, "mostly personal": 7500} {
		t.Run(name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, `
				WITH owners AS (
					INSERT INTO users (username, password_hash, role)
					SELECT 'filler_'||g||'_'||$2, 'x', 'user' FROM generate_series(0,3) g RETURNING id, username
				)
				INSERT INTO tracks (owner_id, title, duration_ms, file_path, file_size, format, audio_sha256)
				SELECT (SELECT id FROM owners WHERE username LIKE 'filler_'||g%4||'_%' AND g <= $1),
					'filler', 1, '/filler/'||g, 1, 'FLAC', sha256(('filler'||g)::bytea) FROM generate_series(1,10000) g`,
				personal, uuid.NewString()[:8]); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `ANALYZE tracks, users`); err != nil {
				t.Fatal(err)
			}
			read := func() (rows, pages int64) {
				t.Helper()
				if err := tx.QueryRow(ctx, `
					SELECT pg_stat_get_xact_tuples_returned('tracks'::regclass),
						pg_stat_get_xact_blocks_fetched('tracks_personal_sha_uniq'::regclass)`).Scan(&rows, &pages); err != nil {
					t.Fatal(err)
				}
				return rows, pages
			}
			rows, pages := read()
			if _, inserted, _, err := library.InsertTrack(ctx, tx, library.TrackInsert{
				Title: "new", DurationMS: 1, FilePath: "/filler/new", FileSize: 1, Format: "FLAC", AudioSHA256: []byte(uuid.NewString()),
			}); err != nil || !inserted {
				t.Fatalf("insert = %v, %v", inserted, err)
			}
			rowsAfter, pagesAfter := read()
			// The index keeps the rows of earlier, rolled back runs of this
			// test, so its size only means something where it is probed.
			if rowsAfter != rows || personal > 0 && pagesAfter-pages > 40 {
				t.Fatalf("inserting one track scanned %d rows and %d index pages", rowsAfter-rows, pagesAfter-pages)
			}
		})
	}
}

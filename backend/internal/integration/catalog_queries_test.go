package integration

import (
	"context"
	"crypto/md5"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/library"
)

// The catalog lists and searches as they were first written: one plain
// condition over every row. They are slow, but easy to see to be right, so
// the queries that replaced them are checked against them.
const (
	plainVisible = `t.deleted_at IS NULL AND t.library_visible = TRUE AND (t.owner_id IS NULL OR t.owner_id = $1)`
	plainAlias   = `(al.title ILIKE '%' || $2 || '%' OR al.artist_names ILIKE '%' || $2 || '%'
		OR al.album_title ILIKE '%' || $2 || '%' OR al.file_path ILIKE '%' || $2 || '%')`
	plainTracks = `
		FROM tracks t
		LEFT JOIN albums a ON a.id = t.album_id
		LEFT JOIN track_artists ta ON ta.track_id = t.id
		LEFT JOIN artists ar ON ar.id = ta.artist_id
		WHERE ` + plainVisible + ` AND ($2 = ''
			OR t.title ILIKE '%' || $2 || '%'
			OR a.title ILIKE '%' || $2 || '%'
			OR EXISTS (SELECT 1 FROM track_artists sta JOIN artists sar ON sar.id = sta.artist_id
				WHERE sta.track_id = t.id AND sar.name ILIKE '%' || $2 || '%')
			OR EXISTS (SELECT 1 FROM track_aliases al WHERE al.track_id = t.id AND ` + plainAlias + `)
			OR EXISTS (SELECT 1 FROM tracks lt WHERE lt.linked_to = t.id AND lt.deleted_at IS NULL
				AND (lt.title ILIKE '%' || $2 || '%' OR lt.file_path ILIKE '%' || $2 || '%'
					OR EXISTS (SELECT 1 FROM track_aliases al WHERE al.track_id = lt.id AND ` + plainAlias + `))))
		GROUP BY t.id, a.title`
	plainAlbums = `
		FROM albums a
		LEFT JOIN artists aa ON aa.id = a.album_artist_id
		JOIN tracks t ON t.album_id = a.id AND ` + plainVisible + `
		WHERE $2 = '' OR a.title ILIKE '%' || $2 || '%' OR aa.name ILIKE '%' || $2 || '%'
		GROUP BY a.id, aa.name`
	plainArtists = `
		FROM artists ar
		JOIN track_artists ta ON ta.artist_id = ar.id
		JOIN tracks t ON t.id = ta.track_id AND ` + plainVisible + `
		WHERE $2 = '' OR ar.name ILIKE '%' || $2 || '%'
		GROUP BY ar.id`
	plainPage = ` LIMIT $3 OFFSET $4`
)

var plainTrackOrder = map[string]string{
	"recent":   `t.created_at DESC, t.id`,
	"title":    `LOWER(t.title), t.id`,
	"album":    `LOWER(COALESCE(a.title, '')), t.disc_no NULLS LAST, t.track_no NULLS LAST, t.id`,
	"duration": `t.duration_ms, t.id`,
	"artist": `LOWER(COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position) FILTER (WHERE ta.role = 'primary'), '')),
		LOWER(t.title), t.id`,
}

// compareCatalog runs one random page, and its total, through the store and
// through the plain queries.
func compareCatalog(ctx context.Context, pool *pgxpool.Pool, viewer uuid.UUID, kind, sort, query string, limit, offset int) error {
	lib := library.NewStore(pool)
	var got, want any
	var total, wantTotal int64
	var err error
	page := func(sql string) pgx.Rows {
		rows, _ := pool.Query(ctx, sql+plainPage, viewer, query, limit, offset)
		return rows
	}
	count := `SELECT COUNT(*) FROM (SELECT 1 `
	switch kind {
	case "tracks":
		if got, err = lib.ListTracks(ctx, library.ListTracksParams{ViewerID: viewer, Sort: sort, Query: query, Limit: limit, Offset: offset}); err != nil {
			return err
		}
		if total, err = lib.CountTracks(ctx, viewer, query); err != nil {
			return err
		}
		want, err = pgx.CollectRows(page(`
			SELECT t.id, t.title, t.album_id, COALESCE(a.title, ''), COALESCE(t.track_no, 0), t.duration_ms,
				COALESCE(STRING_AGG(ar.name, ', ' ORDER BY ta.position) FILTER (WHERE ta.role = 'primary'), ''),
				COALESCE((SELECT STRING_AGG(DISTINCT v.title, ' • ')
					FROM (SELECT al.title FROM track_aliases al WHERE al.track_id = t.id
						UNION ALL SELECT lt.title FROM tracks lt WHERE lt.linked_to = t.id AND lt.deleted_at IS NULL) v
					WHERE v.title <> t.title), ''),
				t.created_at, FALSE, COALESCE(t.owner_id = $1, FALSE), t.source, t.external_id,
				COALESCE(t.external_meta->>'cover_url', '')`+plainTracks+` ORDER BY `+plainTrackOrder[sort]),
			pgx.RowToStructByPos[library.TrackListItem])
		count += plainTracks
	case "albums":
		if got, err = lib.ListAlbums(ctx, viewer, limit, offset, query); err != nil {
			return err
		}
		if total, err = lib.CountAlbums(ctx, viewer, query); err != nil {
			return err
		}
		want, err = pgx.CollectRows(page(`
			SELECT a.id, a.title, a.album_artist_id, COALESCE(aa.name, ''), a.is_compilation, COALESCE(a.release_year, 0),
				COUNT(t.id)::int, COALESCE(SUM(t.duration_ms), 0)::bigint,
				COALESCE(a.cover_art_path, '') <> '' OR EXISTS (
					SELECT 1 FROM album_personal_covers pc WHERE pc.album_id = a.id AND pc.user_id = $1)`+
			plainAlbums+` ORDER BY a.title, a.id`), pgx.RowToStructByPos[library.AlbumListItem])
		count += plainAlbums
	case "artists":
		if got, err = lib.ListArtists(ctx, viewer, limit, offset, query); err != nil {
			return err
		}
		if total, err = lib.CountArtists(ctx, viewer, query); err != nil {
			return err
		}
		want, err = pgx.CollectRows(page(`
			SELECT ar.id, ar.name, COUNT(DISTINCT t.id)::int, COUNT(DISTINCT t.album_id)::int`+
			plainArtists+` ORDER BY LOWER(ar.name), ar.id`), pgx.RowToStructByPos[library.ArtistListItem])
		count += plainArtists
	}
	if err != nil {
		return err
	}
	if err := pool.QueryRow(ctx, count+`) _`, viewer, query).Scan(&wantTotal); err != nil {
		return err
	}
	if total != wantTotal {
		return fmt.Errorf("total = %d, want %d", total, wantTotal)
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("page differs:\n got %+v\nwant %+v", got, want)
	}
	return nil
}

// catalogQueries draws search texts: pieces of what the library holds, with
// their case changed, and what LIKE and the trigram indexes treat specially.
func catalogQueries(rng *rand.Rand, texts []string) string {
	odd := []string{"%", "_", `\`, "%%", `a\`, `\%`, "'", `"`, "--", "!!!", ". .", "a b", "  ", "e", "in", "zzzqqq", "é", "\u0301", "東", "東京", "🎵", "ß", "İ"}
	if rng.Intn(5) == 0 {
		return odd[rng.Intn(len(odd))]
	}
	text := []rune(texts[rng.Intn(len(texts))])
	if len(text) == 0 {
		return ""
	}
	from := rng.Intn(len(text))
	q := string(text[from:min(len(text), from+1+rng.Intn(9))])
	switch rng.Intn(4) {
	case 0:
		q = strings.ToUpper(q)
	case 1:
		q = strings.ToLower(q)
	}
	return strings.TrimSpace(q) // as the handlers do
}

func compareRandomPages(t *testing.T, ctx context.Context, pool *pgxpool.Pool, rng *rand.Rand, viewers []uuid.UUID, runs int) {
	t.Helper()
	rows, err := pool.Query(ctx, `
		(SELECT title FROM tracks ORDER BY md5(id::text) LIMIT 400) UNION ALL
		(SELECT title FROM tracks WHERE linked_to IS NOT NULL ORDER BY md5(id::text) LIMIT 200) UNION ALL
		(SELECT file_path FROM tracks WHERE linked_to IS NOT NULL ORDER BY md5(id::text) LIMIT 100) UNION ALL
		(SELECT title FROM albums ORDER BY md5(id::text) LIMIT 200) UNION ALL
		(SELECT name FROM artists ORDER BY md5(id::text) LIMIT 200) UNION ALL
		(SELECT unnest(ARRAY[COALESCE(title, ''), COALESCE(artist_names, ''), COALESCE(album_title, ''), file_path])
			FROM track_aliases ORDER BY md5(id::text) LIMIT 400)`)
	if err != nil {
		t.Fatal(err)
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	pick := func(from ...string) string { return from[rng.Intn(len(from))] }
	found := 0
	for range runs {
		kind, sort := pick("tracks", "tracks", "albums", "artists"), pick("recent", "title", "album", "duration", "artist")
		query := ""
		if rng.Intn(6) > 0 {
			query = catalogQueries(rng, texts)
		}
		viewer, limit, offset := viewers[rng.Intn(len(viewers))], 1+rng.Intn(60), 0
		if rng.Intn(3) == 0 {
			offset = rng.Intn(80) * rng.Intn(80) / 2
		}
		if err := compareCatalog(ctx, pool, viewer, kind, sort, query, limit, offset); err != nil {
			t.Errorf("%s by %s, query %q, limit %d, offset %d, viewer %s: %v", kind, sort, query, limit, offset, viewer, err)
		}
		if n, err := library.NewStore(pool).CountTracks(ctx, viewer, query); err == nil && query != "" && n > 0 {
			found++
		}
	}
	if found < runs/4 {
		t.Errorf("only %d of %d runs searched for something in the library", found, runs)
	}
}

// The lists and searches return what the plain queries do, whoever asks:
// someone with uploads of their own, someone else, or nobody with any.
func TestCatalogQueriesMatchPlainOnes(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	owner, other, none := redteamUser(t, ctx, pool), redteamUser(t, ctx, pool), redteamUser(t, ctx, pool)
	seedCatalog(t, ctx, pool, 900)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// n is the number the seed gave the track; two in five get odd text.
	const n = `(ingested_file_size % 900)`
	exec(`UPDATE tracks SET title = (ARRAY['100% Pure', '50%_off', 'under_score', 'Back\slash', 'It''s "Quoted"', 'AC/DC (Live)',
			'Björk Öä', 'İstanbul ışık', 'Straße', 'ΌΣΟΣ Σίσυφος', 'Привет МИР', '東京事変', '🎵 Emoji 🎶', 'étude', E'e\u0301tude',
			'!!!', 'a', 'ab', 'A B', 'two  spaces', 'ﬁne ligature'])[1 + ` + n + ` % 21]
		WHERE ingested_file_size IS NOT NULL AND ` + n + ` % 5 < 2`)
	// Linked groups: tracks 0-99 show, 100-199 hide behind them, and a third
	// of the groups have two hidden tracks. Some hidden ones are deleted.
	exec(`UPDATE tracks h SET linked_to = s.id, library_visible = FALSE, title = 'Hidden ' || h.title, file_path = h.file_path || '.linked'
		FROM tracks s
		WHERE h.ingested_file_size IN (s.ingested_file_size + 100, s.ingested_file_size + 200)
		  AND s.ingested_file_size < 100 AND (h.ingested_file_size < 200 OR h.ingested_file_size % 3 = 0)`)
	exec(`UPDATE tracks SET deleted_at = NOW() WHERE linked_to IS NOT NULL AND ingested_file_size % 7 = 0`)
	exec(`INSERT INTO track_aliases(track_id, file_path, title, artist_names, album_title)
		SELECT id, 'versions/' || title || '/' || ingested_file_size,
			CASE WHEN ` + n + ` % 2 = 0 THEN 'Alias ' || title END, CASE WHEN ` + n + ` % 3 = 0 THEN 'Ghost Singer' END,
			CASE WHEN ` + n + ` % 4 = 0 THEN 'Spectral Album' END
		FROM tracks WHERE ingested_file_size IS NOT NULL AND ` + n + ` % 9 < 2`)
	// Personal uploads, deleted, hidden and TIDAL tracks, by the album so
	// that some albums and artists are left with nothing to show.
	for i, set := range []string{`owner_id = '` + owner.String() + `'`, `owner_id = '` + other.String() + `'`, `deleted_at = NOW()`,
		`library_visible = FALSE`, `library_visible = FALSE, source = 'tidal', external_id = id::text`} {
		exec(`UPDATE tracks SET `+set+` WHERE linked_to IS NULL AND ingested_file_size >= 300 AND ingested_file_size / 10 % 12 = $1`, i)
		exec(`UPDATE tracks SET `+set+` WHERE linked_to IS NULL AND ingested_file_size >= 300 AND ingested_file_size % 50 = $1`, i)
	}
	exec(`UPDATE tracks SET album_id = NULL WHERE ingested_file_size % 13 = 0`)
	exec(`DELETE FROM track_artists WHERE track_id IN (SELECT id FROM tracks WHERE ingested_file_size % 17 = 0)`)
	exec(`INSERT INTO album_personal_covers(album_id, user_id, cover_art_path)
		SELECT DISTINCT album_id, $1::uuid, 'covers/own.jpg' FROM tracks WHERE ingested_file_size % 40 = 1 AND album_id IS NOT NULL`, owner)
	exec(`UPDATE albums SET title = title || ' 50%_ Ünder' WHERE starts_with(title, 'Seed Album ') AND right(title, 1) < '5'`)
	exec(`UPDATE artists SET name = name || ' (Ænima)' WHERE starts_with(name, 'Seed Artist ') AND right(name, 1) < '5'`)
	exec(`ANALYZE tracks, albums, artists, track_artists, track_aliases`)

	compareRandomPages(t, ctx, pool, rand.New(rand.NewSource(1)), []uuid.UUID{owner, other, none}, 400)

	// An offset near the integer limit is an empty page, not an overflow.
	for _, query := range []string{"", "Seed"} {
		if rows, err := library.NewStore(pool).ListTracks(ctx, library.ListTracksParams{ViewerID: none, Query: query, Offset: math.MaxInt}); err != nil || len(rows) != 0 {
			t.Errorf("query %q past the end = %d rows, %v", query, len(rows), err)
		}
	}
}

// seedCatalog adds n shared tracks, numbered by ingested_file_size, ten to an
// album and an album to an artist, and removes them after the test.
func seedCatalog(t *testing.T, ctx context.Context, pool *pgxpool.Pool, n int) {
	t.Helper()
	t.Cleanup(func() {
		bg := context.Background()
		pool.Exec(bg, `DELETE FROM tracks WHERE starts_with(file_path, '/seed-catalog/')`)
		pool.Exec(bg, `DELETE FROM albums WHERE starts_with(title, 'Seed Album ')`)
		pool.Exec(bg, `DELETE FROM artists WHERE starts_with(name, 'Seed Artist ')`)
	})
	for _, sql := range []string{
		`INSERT INTO artists(name)
		 SELECT 'Seed Artist ' || md5(i::text) FROM generate_series(0, ($1::int - 1) / 10) i`,
		`INSERT INTO albums(title, album_artist_id, cover_art_path)
		 SELECT 'Seed Album ' || md5('a' || i), CASE WHEN i % 11 <> 0 THEN ar.id END, CASE WHEN i % 4 <> 0 THEN 'covers/shared.jpg' END
		 FROM generate_series(0, ($1::int - 1) / 10) i JOIN artists ar ON ar.name = 'Seed Artist ' || md5(i::text)`,
		`INSERT INTO tracks(title, album_id, track_no, duration_ms, file_path, file_size, format, audio_sha256, created_at, ingested_file_size)
		 SELECT 'Seed ' || md5('t' || i), al.id, i % 10, 1000 + i % 500, '/seed-catalog/' || i || '.mp3', 1, 'mp3', sha256(convert_to('seed-catalog' || i, 'UTF8')),
			'2020-01-01'::timestamptz + (i / 7) * INTERVAL '1 minute', i
		 FROM generate_series(0, $1::int - 1) i JOIN albums al ON al.title = 'Seed Album ' || md5('a' || i / 10)`,
		`INSERT INTO track_artists(track_id, artist_id, role, position)
		 SELECT t.id, ar.id, v.role, v.position FROM tracks t
		 CROSS JOIN LATERAL (VALUES ('primary', 0, t.ingested_file_size / 10), ('primary', 1, t.ingested_file_size % 37), ('featured', 2, t.ingested_file_size % 53)) v(role, position, i)
		 JOIN artists ar ON ar.name = 'Seed Artist ' || md5(v.i::text)
		 WHERE t.ingested_file_size < $1::int AND (v.position = 0 OR t.ingested_file_size % 5 = v.position)
		 ON CONFLICT DO NOTHING`,
	} {
		if _, err := pool.Exec(ctx, sql, n); err != nil {
			t.Fatal(err)
		}
	}
}

// Catalog pages and searches read the rows they show, not the library. The
// counts below are for a library of 8,000 tracks; before, each of these read
// all of them, some several times over.
func TestCatalogQueriesNeverScanTheLibrary(t *testing.T) {
	ctx, shared := openRedteamDB(t)
	viewer := redteamUser(t, ctx, shared)
	// One connection, so that all it has read can be counted, and so that each
	// statement passes the five runs after which Postgres may settle on a
	// generic plan.
	cfg := shared.Config().Copy()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const tracks = 8000
	seedCatalog(t, ctx, pool, tracks)
	for _, sql := range []string{
		`INSERT INTO track_aliases(track_id, file_path, title, artist_names, album_title)
		 SELECT id, file_path || '.copy', 'Copy of ' || title, 'Copy Artist', 'Copy Album' FROM tracks WHERE ingested_file_size % 3 = 0`,
		`UPDATE tracks SET title = title || ' commonword' WHERE ingested_file_size IS NOT NULL`,
		// A word whose tracks were all added long ago, and one only the titles
		// of hidden linked tracks have.
		`UPDATE tracks SET title = title || ' clumpedword' WHERE ingested_file_size BETWEEN 100 AND 180`,
		`UPDATE tracks h SET linked_to = s.id, library_visible = FALSE, title = 'hiddenword ' || h.title
		 FROM tracks s WHERE h.ingested_file_size = s.ingested_file_size + 1 AND s.ingested_file_size IN (500, 600, 700)`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	// Vacuumed, as autovacuum would, so totals can be read off the index.
	for _, table := range []string{"tracks", "albums", "artists", "track_artists", "track_aliases"} {
		if _, err := pool.Exec(ctx, `VACUUM ANALYZE `+table); err != nil {
			t.Fatal(err)
		}
	}

	lib := library.NewStore(pool)
	// rowsRead is how many rows of the big tables have been read so far, and
	// how many times one was read whole.
	rowsRead := func() (rows, scans int64) {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT SUM(seq_tup_read + COALESCE(idx_tup_fetch, 0)), SUM(seq_scan) FROM pg_stat_user_tables
			WHERE relname IN ('tracks', 'track_artists', 'track_aliases')`).Scan(&rows, &scans); err != nil {
			t.Fatal(err)
		}
		return rows, scans
	}
	search := func(query string, want int) func() error {
		return func() error {
			rows, err := lib.ListTracks(ctx, library.ListTracksParams{ViewerID: viewer, Query: query, Limit: 25})
			if err == nil && len(rows) != want {
				err = fmt.Errorf("%d tracks, want %d", len(rows), want)
			}
			return err
		}
	}
	total := func(count func(context.Context, uuid.UUID, string) (int64, error), query string, want int64) func() error {
		return func() error {
			n, err := count(ctx, viewer, query)
			if err == nil && n < want {
				err = fmt.Errorf("total %d, want at least %d", n, want)
			}
			return err
		}
	}
	for _, op := range []struct {
		name string
		most int64 // rows read by one run
		run  func() error
	}{
		{"search: no match", 50, search("nosuchword", 0)},
		{"search: a word in every title", 1500, search("commonword", 25)},
		{"search: old tracks only", 1500, search("clumpedword", 25)},
		{"search: linked tracks", 200, search("hiddenword", 3)},
		{"search total: no match", 50, total(lib.CountTracks, "nosuchword", 0)},
		{"search total: old tracks only", 500, total(lib.CountTracks, "clumpedword", 81)},
		{"albums", 1000, func() error { _, err := lib.ListAlbums(ctx, viewer, 25, 0, ""); return err }},
		{"albums, one searched for", 200, func() error { _, err := lib.ListAlbums(ctx, viewer, 25, 0, "Seed Album "+md5Hex("a7")); return err }},
		{"albums total", 50, total(lib.CountAlbums, "", tracks/10)},
		{"tracks total", 50, total(lib.CountTracks, "", tracks-3)},
		{"artists", 2500, func() error { _, err := lib.ListArtists(ctx, viewer, 25, 0, ""); return err }},
		{"artists, one searched for", 200, func() error { _, err := lib.ListArtists(ctx, viewer, 25, 0, "Seed Artist "+md5Hex("7")); return err }},
		{"artists total", 2500, total(lib.CountArtists, "", tracks/10)},
	} {
		const runs = 8
		rows, scans := rowsRead()
		for range runs {
			if err := op.run(); err != nil {
				t.Fatalf("%s: %v", op.name, err)
			}
		}
		rowsAfter, scansAfter := rowsRead()
		if n := (rowsAfter - rows) / runs; n > op.most || scansAfter != scans {
			t.Errorf("%s read %d rows a run, want at most %d, and %d full scans, want none", op.name, n, op.most, scansAfter-scans)
		}
		t.Logf("%-32s %5d rows", op.name, (rowsAfter-rows)/runs)
	}
}

func md5Hex(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) }

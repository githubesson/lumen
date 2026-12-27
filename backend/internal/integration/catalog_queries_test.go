package integration

import (
	"context"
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
	bystander(t, ctx, pool)
	seed := seedCatalog(t, ctx, pool, 900)
	// exec changes rows of the seed, which $1 lists, and no others.
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, append([]any{seed.ids}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	// Two in five get odd text.
	exec(`UPDATE tracks SET title = (ARRAY['100% Pure', '50%_off', 'under_score', 'Back\slash', 'It''s "Quoted"', 'AC/DC (Live)',
			'Björk Öä', 'İstanbul ışık', 'Straße', 'ΌΣΟΣ Σίσυφος', 'Привет МИР', '東京事変', '🎵 Emoji 🎶', 'étude', E'e\u0301tude',
			'!!!', 'a', 'ab', 'A B', 'two  spaces', 'ﬁne ligature'])[1 + ingested_file_size % 21]
		WHERE id = ANY($1) AND ingested_file_size % 5 < 2`)
	// Linked groups: tracks 0-99 show, 100-199 hide behind them, and a third
	// of the groups have two hidden tracks. Some hidden ones are deleted.
	exec(`UPDATE tracks h SET linked_to = s.id, library_visible = FALSE, title = 'Hidden ' || h.title, file_path = h.file_path || '.linked'
		FROM tracks s
		WHERE h.id = ANY($1) AND s.id = ANY($1) AND h.ingested_file_size IN (s.ingested_file_size + 100, s.ingested_file_size + 200)
		  AND s.ingested_file_size < 100 AND (h.ingested_file_size < 200 OR h.ingested_file_size % 3 = 0)`)
	exec(`UPDATE tracks SET deleted_at = NOW() WHERE id = ANY($1) AND linked_to IS NOT NULL AND ingested_file_size % 7 = 0`)
	exec(`INSERT INTO track_aliases(track_id, file_path, title, artist_names, album_title)
		SELECT id, 'versions/' || title || '/' || ingested_file_size,
			CASE WHEN ingested_file_size % 2 = 0 THEN 'Alias ' || title END, CASE WHEN ingested_file_size % 3 = 0 THEN 'Ghost Singer' END,
			CASE WHEN ingested_file_size % 4 = 0 THEN 'Spectral Album' END
		FROM tracks WHERE id = ANY($1) AND ingested_file_size % 9 < 2`)
	// Personal uploads, deleted, hidden and TIDAL tracks, by the album so
	// that some albums and artists are left with nothing to show.
	for i, set := range []string{`owner_id = '` + owner.String() + `'`, `owner_id = '` + other.String() + `'`, `deleted_at = NOW()`,
		`library_visible = FALSE`, `library_visible = FALSE, source = 'tidal', external_id = id::text`} {
		exec(`UPDATE tracks SET `+set+` WHERE id = ANY($1) AND linked_to IS NULL AND ingested_file_size >= 300 AND ingested_file_size / 10 % 12 = $2`, i)
		exec(`UPDATE tracks SET `+set+` WHERE id = ANY($1) AND linked_to IS NULL AND ingested_file_size >= 300 AND ingested_file_size % 50 = $2`, i)
	}
	exec(`UPDATE tracks SET album_id = NULL WHERE id = ANY($1) AND ingested_file_size % 13 = 0`)
	exec(`DELETE FROM track_artists WHERE track_id IN (SELECT id FROM tracks WHERE id = ANY($1) AND ingested_file_size % 17 = 0)`)
	exec(`INSERT INTO album_personal_covers(album_id, user_id, cover_art_path)
		SELECT DISTINCT album_id, $2::uuid, 'covers/own.jpg' FROM tracks WHERE id = ANY($1) AND ingested_file_size % 40 = 1 AND album_id IS NOT NULL`, owner)
	exec(`UPDATE albums SET title = title || ' 50%_ Ünder' WHERE id = ANY($1) AND right(title, 1) < '5'`)
	exec(`UPDATE artists SET name = name || ' (Ænima)' WHERE id = ANY($1) AND right(name, 1) < '5'`)
	analyze := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `ANALYZE tracks, albums, artists, track_artists, track_aliases`); err != nil {
			t.Fatal(err)
		}
	}
	analyze()
	rng, viewers := rand.New(rand.NewSource(1)), []uuid.UUID{owner, other, none}
	compareRandomPages(t, ctx, pool, rng, viewers, 400)

	// An offset near the integer limit is an empty page, not an overflow.
	for _, query := range []string{"", "Seed"} {
		if rows, err := library.NewStore(pool).ListTracks(ctx, library.ListTracksParams{ViewerID: none, Query: query, Offset: math.MaxInt}); err != nil || len(rows) != 0 {
			t.Errorf("query %q past the end = %d rows, %v", query, len(rows), err)
		}
	}

	// The library of someone who mostly streams from TIDAL: nearly every
	// track stored is hidden, and Postgres picks other plans.
	exec(hideMostTracks)
	analyze()
	compareRandomPages(t, ctx, pool, rng, viewers, 200)

	// A connection string may turn pgx's caches off, or choose how it runs
	// queries.
	for _, setting := range []string{"description_cache_capacity=0", "default_query_exec_mode=exec"} {
		cfg, err := pgxpool.ParseConfig(pool.Config().ConnString() + "&" + setting)
		if err != nil {
			t.Fatal(err)
		}
		own, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(own.Close)
		for _, kind := range []string{"tracks", "albums", "artists"} {
			for _, query := range []string{"", "e", "Seed"} {
				if err := compareCatalog(ctx, own, owner, kind, "recent", query, 20, 0); err != nil {
					t.Errorf("with %s: %s, query %q: %v", setting, kind, query, err)
				}
			}
		}
	}
}

// hideMostTracks turns the tracks of all but every 50th album of the seed,
// which $1 lists, into hidden ones streamed from TIDAL.
const hideMostTracks = `
	UPDATE tracks SET library_visible = FALSE, source = 'tidal', external_id = id::text
	WHERE id = ANY($1) AND linked_to IS NULL AND owner_id IS NULL AND ingested_file_size / 10 % 50 <> 0`

// catalogSeed is what seedCatalog added: the ids of its tracks, albums and
// artists, for tests to change those and no others, and one album's title and
// artist.
type catalogSeed struct {
	ids           []uuid.UUID
	album, artist string
}

// seedCatalog adds n shared tracks, numbered by ingested_file_size, ten to an
// album and an album to an artist, and removes them after the test.
func seedCatalog(t *testing.T, ctx context.Context, pool *pgxpool.Pool, n int) (seed catalogSeed) {
	t.Helper()
	t.Cleanup(func() {
		for _, table := range []string{"tracks", "albums", "artists"} {
			if _, err := pool.Exec(context.Background(), `DELETE FROM `+table+` WHERE id = ANY($1)`, seed.ids); err != nil {
				t.Errorf("remove the seeded %s: %v", table, err)
			}
		}
	})
	run := uuid.NewString() // keeps the names apart from any other run's
	for _, sql := range []string{
		`INSERT INTO artists(name)
		 SELECT 'Seed Artist ' || md5($2::text || i) FROM generate_series(0, ($1::int - 1) / 10) i RETURNING id`,
		`INSERT INTO albums(title, album_artist_id, cover_art_path)
		 SELECT 'Seed Album ' || md5('a' || $2::text || i), CASE WHEN i % 11 <> 0 THEN ar.id END, CASE WHEN i % 4 <> 0 THEN 'covers/shared.jpg' END
		 FROM generate_series(0, ($1::int - 1) / 10) i JOIN artists ar ON ar.name = 'Seed Artist ' || md5($2::text || i) RETURNING id`,
		`INSERT INTO tracks(title, album_id, track_no, duration_ms, file_path, file_size, format, audio_sha256, created_at, ingested_file_size)
		 SELECT 'Seed ' || md5('t' || i), al.id, i % 10, 1000 + i % 500, '/seed-catalog/' || $2::text || '/' || i || '.mp3', 1, 'mp3', sha256(convert_to($2::text || i, 'UTF8')),
			'2020-01-01'::timestamptz + (i / 7) * INTERVAL '1 minute', i
		 FROM generate_series(0, $1::int - 1) i JOIN albums al ON al.title = 'Seed Album ' || md5('a' || $2::text || i / 10) RETURNING id`,
		`INSERT INTO track_artists(track_id, artist_id, role, position)
		 SELECT t.id, ar.id, v.role, v.position FROM tracks t
		 CROSS JOIN LATERAL (VALUES ('primary', 0, t.ingested_file_size / 10), ('primary', 1, t.ingested_file_size % 37), ('featured', 2, t.ingested_file_size % 53)) v(role, position, i)
		 JOIN artists ar ON ar.name = 'Seed Artist ' || md5($2::text || v.i)
		 WHERE starts_with(t.file_path, '/seed-catalog/' || $2::text) AND t.ingested_file_size < $1::int AND (v.position = 0 OR t.ingested_file_size % 5 = v.position)
		 ON CONFLICT DO NOTHING`,
	} {
		rows, err := pool.Query(ctx, sql, n, run)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			t.Fatal(err)
		}
		seed.ids = append(seed.ids, ids...)
	}
	if err := pool.QueryRow(ctx, `
		SELECT a.title, ar.name FROM albums a JOIN artists ar ON ar.id = a.album_artist_id WHERE a.id = ANY($1) LIMIT 1`, seed.ids).
		Scan(&seed.album, &seed.artist); err != nil {
		t.Fatal(err)
	}
	return seed
}

// bystander adds a track that isn't of the seed, but numbered like one, and
// checks that the test leaves it as it was.
func bystander(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	id := redteamTrack(t, ctx, pool, nil, nil)
	read := func(sql string) (row string) {
		if err := pool.QueryRow(context.Background(), sql, id).Scan(&row); err != nil {
			t.Error(err)
		}
		return row
	}
	before := read(`UPDATE tracks t SET ingested_file_size = 100 WHERE id = $1 RETURNING t::text`)
	t.Cleanup(func() {
		if after := read(`SELECT t::text FROM tracks t WHERE id = $1`); after != before {
			t.Errorf("a track of someone else's changed:\n got %s\nwant %s", after, before)
		}
	})
}

// Catalog pages and searches read the rows they show, not the library, and
// where most of the library is hidden, not the hidden part either. The counts
// below are for 8,000 stored tracks; before, each of these read all of them,
// some several times over.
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
	bystander(t, ctx, pool)
	seed := seedCatalog(t, ctx, pool, tracks)
	// Half the favorites share a timestamp and the rest have none. A page
	// should stop partway through a tie, without sorting the whole group.
	mustExec(t, pool, `INSERT INTO user_track_stats(user_id, track_id, favorited, favorited_at)
		SELECT $1, id, ingested_file_size % 2 = 0, CASE WHEN ingested_file_size % 4 = 0 THEN NOW() END
		FROM tracks WHERE id = ANY($2)`, viewer, seed.ids)
	mustExec(t, pool, `ANALYZE user_track_stats`)
	// change changes rows of the seed, which $1 lists, and no others. Then it
	// vacuums, as autovacuum would, so totals can be read off the index.
	change := func(statements ...string) {
		t.Helper()
		for _, sql := range statements {
			if _, err := pool.Exec(ctx, sql, seed.ids); err != nil {
				t.Fatal(err)
			}
		}
		for _, table := range []string{"tracks", "albums", "artists", "track_artists", "track_aliases"} {
			if _, err := pool.Exec(ctx, `VACUUM ANALYZE `+table); err != nil {
				t.Fatal(err)
			}
		}
	}
	change(
		`INSERT INTO track_aliases(track_id, file_path, title, artist_names, album_title)
		 SELECT id, file_path || '.copy', 'Copy of ' || title, 'Copy Artist', 'Copy Album' FROM tracks WHERE id = ANY($1)`,
		`UPDATE tracks SET title = title || ' commonword' WHERE id = ANY($1)`,
		// A word whose tracks were all added long ago, and one only the titles
		// of hidden linked tracks have.
		`UPDATE tracks SET title = title || ' clumpedword' WHERE id = ANY($1) AND ingested_file_size BETWEEN 100 AND 180`,
		`UPDATE tracks h SET linked_to = s.id, library_visible = FALSE, title = 'hiddenword ' || h.title
		 FROM tracks s WHERE h.id = ANY($1) AND s.id = ANY($1)
		   AND h.ingested_file_size = s.ingested_file_size + 1 AND s.ingested_file_size IN (500, 600, 700)`,
	)

	// A snapshot older than the seed can keep VACUUM from marking its pages
	// all-visible. Both totals below rely on index-only scans of tracks.
	if err := waitFor(t, "the tracks visibility map to cover the seed", func() bool {
		var ready bool
		if err := pool.QueryRow(ctx, `SELECT relallvisible = relpages FROM pg_class WHERE oid = 'tracks'::regclass`).Scan(&ready); err != nil {
			t.Fatal(err)
		}
		if !ready {
			mustExec(t, pool, `VACUUM (ANALYZE, INDEX_CLEANUP ON) tracks`)
		}
		return ready
	}); err != nil {
		t.FailNow()
	}

	lib := library.NewStore(pool)
	// read is how many rows of the big tables have been read so far, and how
	// many blocks of them and their indexes that took.
	read := func() (rows, blocks int64) {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT SUM(seq_tup_read + COALESCE(idx_tup_fetch, 0)),
			       SUM(heap_blks_read + heap_blks_hit + COALESCE(idx_blks_read + idx_blks_hit, 0))
			FROM pg_stat_user_tables JOIN pg_statio_user_tables io USING (relid)
			WHERE io.relname IN ('tracks', 'track_artists', 'track_aliases', 'user_track_stats')`).Scan(&rows, &blocks); err != nil {
			t.Fatal(err)
		}
		return rows, blocks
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
	pastTheEnd := func(query string) func() error {
		return func() error {
			_, err := lib.ListTracks(ctx, library.ListTracksParams{ViewerID: viewer, Query: query, Limit: 25, Offset: 20000})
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
	artists := func(offset int, query string) func() error {
		return func() error { _, err := lib.ListArtists(ctx, viewer, 25, offset, query); return err }
	}
	albums := func(offset int, query string) func() error {
		return func() error { _, err := lib.ListAlbums(ctx, viewer, 25, offset, query); return err }
	}
	type op struct {
		name         string
		rows, blocks int64 // the most one run may read
		run          func() error
	}
	check := func(ops []op) {
		t.Helper()
		for _, op := range ops {
			// Past the first five runs Postgres may use a generic plan. The
			// lowest of some counts, as autovacuum's reads are in them too.
			rows, blocks := int64(math.MaxInt64), int64(math.MaxInt64)
			for i := range 10 {
				rowsBefore, blocksBefore := read()
				if err := op.run(); err != nil {
					t.Fatalf("%s: %v", op.name, err)
				}
				if i >= 5 {
					rowsAfter, blocksAfter := read()
					rows, blocks = min(rows, rowsAfter-rowsBefore), min(blocks, blocksAfter-blocksBefore)
				}
			}
			if rows > op.rows || blocks > op.blocks {
				t.Errorf("%s: a run reads %d rows and %d blocks, want at most %d and %d", op.name, rows, blocks, op.rows, op.blocks)
			}
			t.Logf("%-45s %6d rows %6d blocks", op.name, rows, blocks)
		}
	}
	importTitles, importCodes := make([]string, 1000), make([]string, 1000)
	for i := range importTitles {
		importTitles[i] = fmt.Sprintf("Unmatched recording %d", i)
		importCodes[i] = fmt.Sprintf("ZZZZZ%07d", i)
	}
	check([]op{
		{"playlist import: no matches", 1000, 6000, func() error {
			items, err := lib.ImportCandidates(ctx, viewer, importTitles, importCodes)
			if err == nil && len(items) != 0 {
				return fmt.Errorf("%d matches, want none", len(items))
			}
			return err
		}},
		{"favorites: first page", 500, 2000, func() error {
			page, err := lib.ListFavorites(ctx, viewer, 25, 0)
			if err == nil && len(page) != 25 {
				err = fmt.Errorf("%d favorites, want 25", len(page))
			}
			return err
		}},
		{"search: no match", 50, 2000, search("nosuchword", 0)},
		{"search: a word in every title", 1500, 2000, search("commonword", 25)},
		{"search: old tracks only", 1500, 2000, search("clumpedword", 25)},
		{"search: linked tracks", 200, 2000, search("hiddenword", 3)},
		{"search: a letter, past the end", 2 * tracks, 2000, pastTheEnd("e")},
		{"search total: no match", 50, 2000, total(lib.CountTracks, "nosuchword", 0)},
		{"search total: old tracks only", 500, 2000, total(lib.CountTracks, "clumpedword", 81)},
		{"albums", 1000, 2000, albums(0, "")},
		{"albums, one searched for", 200, 2000, albums(0, seed.album)},
		{"albums total", 50, 2000, total(lib.CountAlbums, "", tracks/10)},
		{"tracks total", 50, 2000, total(lib.CountTracks, "", tracks-3)},
		{"artists", 2500, 10000, artists(0, "")},
		{"artists, one searched for", 200, 2000, artists(0, seed.artist)},
		// Every visible track counts here, so it may read them all, once.
		{"artists total", 3 * tracks, 3000, total(lib.CountArtists, "", tracks/10)},
	})

	// Now all but 160 tracks are hidden.
	change(hideMostTracks)
	check([]op{
		{"mostly hidden: search: no match", 50, 2000, search("nosuchword", 0)},
		{"mostly hidden: search: a word in every title", 600, 2000, search("commonword", 25)},
		{"mostly hidden: search: a letter", 4000, 2000, search("e", 25)},
		{"mostly hidden: search total: a letter", 500, 2000, total(lib.CountTracks, "e", 150)},
		{"mostly hidden: search total: a word", 500, 2000, total(lib.CountTracks, "commonword", 150)},
		{"mostly hidden: albums", 500, 10000, albums(0, "")},
		{"mostly hidden: albums, last page", 500, 10000, albums(10, "")},
		{"mostly hidden: albums, searched for", 500, 10000, albums(0, "Seed")},
		// With an index bloated by earlier runs, Postgres may read the few
		// visible tracks themselves instead.
		{"mostly hidden: albums total", 500, 2000, total(lib.CountAlbums, "", 16)},
		{"mostly hidden: tracks total", 500, 2000, total(lib.CountTracks, "", 150)},
		{"mostly hidden: artists", 2 * tracks, 10000, artists(0, "")},
		{"mostly hidden: artists, last page", 2 * tracks, 10000, artists(50, "")},
		{"mostly hidden: artists, searched for", 2 * tracks, 10000, artists(0, "Seed")},
		{"mostly hidden: artists total", 2 * tracks, 3000, total(lib.CountArtists, "", 16)},
		{"mostly hidden: artists total: a letter", 2 * tracks, 3000, total(lib.CountArtists, "e", 16)},
	})

	// Favorites include tracks hidden from the catalog. Soft-delete the
	// newest 99% to make the page skip them and start in the older tie.
	// Unlink the seed first so no other copy inherits a deleted favorite.
	mustExec(t, pool, `UPDATE tracks SET linked_to = NULL WHERE id = ANY($1) AND linked_to IS NOT NULL`, seed.ids)
	const removed = (tracks / 2) * 99 / 100
	want, err := lib.ListFavorites(ctx, viewer, 25, removed)
	if err != nil || len(want) != 25 {
		t.Fatalf("older favorites: %d rows, %v", len(want), err)
	}
	mustExec(t, pool, `UPDATE tracks SET deleted_at = NOW() WHERE id IN (
		SELECT track_id FROM user_track_stats WHERE user_id = $1 AND favorited
		ORDER BY favorited_at DESC NULLS LAST, track_id LIMIT $2
	)`, viewer, removed)
	change()
	// The ordered scan may check every favorite against tracks. Allow one
	// lookup per favorite, including the index blocks and the heap.
	check([]op{
		{"favorites: newest 99% deleted", 10000, 24000, func() error {
			page, err := lib.ListFavorites(ctx, viewer, 25, 0)
			if err == nil && !reflect.DeepEqual(page, want) {
				err = fmt.Errorf("first page differs from the older favorites")
			}
			return err
		}},
	})
}

package discovery

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/tidal"
)

const (
	artistLimit     = 5
	albumsPerArtist = 2
)

// The live lookup runs only on explicit request. Only the names of the top
// artists are sent to the configured catalog, never the user's play history.
func topArtists(ctx context.Context, db *pgxpool.Pool, viewer uuid.UUID) ([]string, error) {
	rows, err := db.Query(ctx, `
		SELECT ar.name
		  FROM user_track_stats s
		  JOIN tracks t ON t.id=s.track_id
		  JOIN track_artists ta ON ta.track_id=t.id AND ta.role='primary'
		  JOIN artists ar ON ar.id=ta.artist_id
		 WHERE s.user_id=$1 AND (s.favorited OR s.play_count>0)
		   AND t.deleted_at IS NULL AND (t.owner_id IS NULL OR t.owner_id=$1)
		   AND (t.library_visible OR t.source='tidal') AND TRIM(ar.name)<>''
		 GROUP BY ar.id
		 ORDER BY SUM(LN(1.0+s.play_count) + CASE WHEN s.favorited THEN 3 ELSE 0 END) DESC,
		          MAX(s.last_played_at) DESC NULLS LAST, ar.id
		 LIMIT $2`, viewer, artistLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, strings.TrimSpace(name))
	}
	return out, rows.Err()
}

type release struct {
	date  string
	track tidal.Track
}

type artistResult struct {
	releases []release
	warning  string
	err      error
}

// Releases caps a request at five artist searches, five artist pages and ten
// small album pages. All upstream calls share the deadline. The caller can
// distinguish "no new releases" from missing or incomplete upstream data.
func Releases(ctx context.Context, db *pgxpool.Pool, client *tidal.Client, viewer uuid.UUID, now time.Time) ([]tidal.Track, []string, error) {
	if client == nil {
		return nil, nil, tidal.ErrNotConfigured
	}
	names, err := topArtists(ctx, db, viewer)
	if err != nil {
		return nil, nil, err
	}
	if len(names) == 0 {
		return nil, []string{"Play or favorite songs to find releases by your top artists."}, nil
	}
	return liveReleases(ctx, client, names, now)
}

func liveReleases(ctx context.Context, client *tidal.Client, names []string, now time.Time) ([]tidal.Track, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	today := now.UTC().Truncate(24 * time.Hour)
	results := make([]artistResult, len(names))
	workers := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i, name := range names {
		workers <- struct{}{}
		wg.Go(func() {
			defer func() { <-workers }()
			result, err := safego.Call("release radar", func() (artistResult, error) {
				if ctx.Err() != nil {
					return artistResult{}, ctx.Err()
				}
				return artistReleases(ctx, client, name, today)
			})
			result.err = err
			results[i] = result
		})
	}
	wg.Wait()
	var releases []release
	warnings := []string{}
	for i, r := range results {
		switch {
		case errors.Is(r.err, tidal.ErrNotConfigured):
			return nil, nil, tidal.ErrNotConfigured
		case r.err != nil:
			warnings = append(warnings, "Couldn’t check releases for "+names[i]+".")
		case r.warning != "":
			warnings = append(warnings, r.warning)
		}
		releases = append(releases, r.releases...)
	}
	slices.SortStableFunc(releases, func(a, b release) int { return cmp.Compare(b.date, a.date) })
	seen := map[string]bool{}
	var tracks []tidal.Track
	for _, r := range releases {
		t := r.track
		if seen["album:"+t.AlbumID] || seen["track:"+t.ID] || t.ISRC != "" && seen["isrc:"+t.ISRC] {
			continue
		}
		seen["album:"+t.AlbumID] = true
		seen["track:"+t.ID] = true
		seen["isrc:"+t.ISRC] = true
		tracks = append(tracks, t)
	}
	return tracks, warnings, nil
}

func artistReleases(ctx context.Context, client *tidal.Client, name string, today time.Time) (artistResult, error) {
	var out artistResult
	hits, _, err := client.SearchArtists(ctx, name, 5, 0)
	if err != nil {
		return out, err
	}
	var id string
	for _, h := range hits {
		if !strings.EqualFold(name, strings.TrimSpace(h.Name)) {
			continue
		}
		if id != "" && id != h.ID {
			out.warning = "Several artists share the name " + name + " on TIDAL."
			return out, nil
		}
		id = h.ID
	}
	if id == "" {
		out.warning = "No exact artist match for " + name + " on TIDAL."
		return out, nil
	}
	page, err := client.ArtistReleases(ctx, id)
	if err != nil {
		return out, err
	}
	if page.Artist != nil && !strings.EqualFold(name, strings.TrimSpace(page.Artist.Name)) {
		out.warning = "Couldn’t verify the artist page for " + name + "."
		return out, nil
	}
	incomplete := len(page.Warnings) > 0
	for _, a := range recentAlbums(page.Albums, id, name, today) {
		album, err := client.Album(ctx, a.ID, 5, 0)
		if err != nil || album.ID != a.ID || (album.ReleaseDate != "" && album.ReleaseDate != a.ReleaseDate) {
			incomplete = true
			continue
		}
		i := slices.IndexFunc(album.Tracks, func(t tidal.Track) bool { return !t.Removed && t.DurationMS > 0 && t.AlbumID == a.ID })
		if i < 0 {
			incomplete = true
			continue
		}
		t := album.Tracks[i]
		if len(t.Artists) == 0 {
			t.Artists = a.Artists
		}
		out.releases = append(out.releases, release{a.ReleaseDate, t})
	}
	if incomplete {
		out.warning = "Some TIDAL results for " + name + " couldn’t be loaded."
	}
	return out, nil
}

// Artist pages combine separate runs of singles and albums. Sort by actual
// date and fold duplicate versions before spending an album lookup.
func recentAlbums(albums []tidal.Album, id, name string, today time.Time) []tidal.Album {
	var recent []tidal.Album
	for _, a := range albums {
		date, err := time.Parse(time.DateOnly, a.ReleaseDate)
		if err != nil || date.Before(today.AddDate(0, 0, -27)) || date.After(today) {
			continue
		}
		if a.ArtistID != id && !slices.ContainsFunc(a.Artists, func(n string) bool { return strings.EqualFold(name, strings.TrimSpace(n)) }) {
			continue
		}
		recent = append(recent, a)
	}
	slices.SortStableFunc(recent, func(a, b tidal.Album) int {
		if a.ReleaseDate != b.ReleaseDate {
			return cmp.Compare(b.ReleaseDate, a.ReleaseDate)
		}
		if a.DolbyAtmos != b.DolbyAtmos {
			if a.DolbyAtmos {
				return 1
			}
			return -1
		}
		if a.Explicit != b.Explicit {
			if a.Explicit {
				return -1
			}
			return 1
		}
		return 0
	})
	seen := map[string]bool{}
	var selected []tidal.Album
	for _, a := range recent {
		key := a.ReleaseDate + "\x00" + strings.ToLower(a.Title) + "\x00" + strings.ToLower(a.Version)
		if seen[key] || seen[a.ID] {
			continue
		}
		seen[key], seen[a.ID] = true, true
		selected = append(selected, a)
		if len(selected) == albumsPerArtist {
			break
		}
	}
	return selected
}

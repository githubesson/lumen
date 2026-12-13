package playlistimport

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/library"
	"github.com/githubesson/lumen/internal/safego"
	"github.com/githubesson/lumen/internal/tidal"
	"github.com/githubesson/lumen/internal/trackref"
	"github.com/google/uuid"
)

type Match struct {
	Song
	ID string `json:"id"`
}
type Row struct {
	Song
	Match  *Match `json:"match,omitempty"`
	Review bool   `json:"review,omitempty"`
}
type Preview struct {
	Name    string `json:"name"`
	Rows    []Row  `json:"rows"`
	Warning string `json:"warning,omitempty"`
	// The client only sends IDs back. Keep trusted search results for the
	// final insert so saving a large playlist doesn't refetch every song.
	Remote map[string]tidal.Track `json:"-"`
}

func fold(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}

// A conflicting identifier, version suffix, missing artist or large duration
// difference must never silently select the wrong recording.
func best(src Song, choices []Match) Row {
	row := Row{Song: src}
	title, artist, album := fold(src.Title), fold(src.Artist), fold(src.Album)
	score := 0
	for i := range choices {
		c := &choices[i]
		if src.ISRC != "" && src.ISRC == c.ISRC {
			row.Match = c
			row.Review = false
			return row
		}
		if title == "" || title != fold(c.Title) || artist == "" {
			continue
		}
		// Different providers can include different featured credits.
		// Suggest a primary-artist match, but require confirmation.
		sameCredits := artist == fold(c.Artist)
		if !sameCredits {
			primary, _, _ := strings.Cut(src.Artist, ", ")
			other, _, _ := strings.Cut(c.Artist, ", ")
			if fold(primary) == "" || fold(primary) != fold(other) {
				continue
			}
		}
		rank := 1
		sameAlbum := album != "" && album == fold(c.Album)
		if sameAlbum {
			rank++
		}
		delta := src.DurationMS - c.DurationMS
		known := src.DurationMS > 0 && c.DurationMS > 0
		if sameCredits && (src.ISRC == "" || c.ISRC == "") && ((known && delta >= -2000 && delta <= 2000) || (!known && sameAlbum)) {
			rank += 2
		}
		if rank > score {
			row.Match = c
			row.Review = rank < 3
			score = rank
		} else if rank == score && row.Match.ID != c.ID {
			row.Review = true
		}
	}
	return row
}

type Catalog interface {
	SearchTracks(context.Context, string, int, int) ([]tidal.Track, error)
}

func Build(ctx context.Context, lib *library.Store, catalog Catalog, viewer uuid.UUID, p Playlist, progress func(int, int)) (*Preview, error) {
	titles, codes := []string{}, []string{}
	for _, s := range p.Tracks {
		if fold(s.Title) != "" {
			titles = append(titles, s.Title)
		}
		if s.ISRC != "" {
			codes = append(codes, s.ISRC)
		}
	}
	candidates, err := lib.ImportCandidates(ctx, viewer, titles, codes)
	if err != nil {
		return nil, err
	}
	byCode := map[string]Match{}
	byTitle := map[string][]Match{}
	for _, c := range candidates {
		m := Match{ID: trackref.Local(c.ID), Song: Song{Title: c.Title, Artist: c.Artist, Album: c.Album, DurationMS: c.DurationMS, ISRC: ingest.NormalizeISRC(c.ISRC)}}
		if m.ISRC != "" {
			byCode[m.ISRC] = m
		}
		k := fold(m.Title)
		byTitle[k] = append(byTitle[k], m)
	}
	preview := &Preview{Name: p.Name, Rows: make([]Row, len(p.Tracks)), Remote: map[string]tidal.Track{}}
	missing := map[Song][]int{}
	var pending []Song
	for i, s := range p.Tracks {
		r := best(s, byTitle[fold(s.Title)])
		if m, ok := byCode[s.ISRC]; ok {
			r = Row{Song: s, Match: &m}
		}
		preview.Rows[i] = r
		if catalog != nil && (r.Match == nil || r.Review) && s.Title != "" {
			if _, seen := missing[s]; !seen {
				pending = append(pending, s)
			}
			missing[s] = append(missing[s], i)
		}
	}
	if len(pending) > 0 {
		return preview, preview.search(ctx, catalog, pending, missing, progress)
	}
	return preview, ctx.Err()
}

// One lookup per distinct unresolved song. Bound concurrent searches and
// stop early on a broken proxy. Partial results remain reviewable.
func (p *Preview) search(ctx context.Context, catalog Catalog, pending []Song, missing map[Song][]int, progress func(int, int)) error {
	type result struct {
		tracks []tidal.Track
		err    error
	}
	failures := 0
	unconfigured := false
	done := len(p.Rows)
	for _, idx := range missing {
		done -= len(idx)
	}
	progress(done, len(p.Rows))
	const batch = 3
	for start := 0; start < len(pending) && ctx.Err() == nil && failures < 6 && !unconfigured; start += batch {
		songs := pending[start:min(start+batch, len(pending))]
		results := make([]chan result, len(songs))
		for i, s := range songs {
			ch := make(chan result, 1)
			results[i] = ch
			go func() {
				tracks, err := safego.Call("playlist import search", func() ([]tidal.Track, error) {
					c, cancel := context.WithTimeout(ctx, 8*time.Second)
					defer cancel()
					return catalog.SearchTracks(c, strings.TrimSpace(s.Title+" "+s.Artist), 10, 0)
				})
				ch <- result{tracks, err}
			}()
		}
		for i, s := range songs {
			res := <-results[i]
			if res.err != nil {
				failures++
				if errors.Is(res.err, tidal.ErrNotConfigured) {
					p.Warning = "TIDAL isn't configured. Only library matches are shown."
					unconfigured = true
				} else if !unconfigured {
					p.Warning = "Some TIDAL searches failed. Check the remaining tracks before importing."
				}
			} else {
				failures = 0
				var choices []Match
				for _, t := range res.tracks {
					title, version := strings.ToLower(t.Title), strings.ToLower(t.Version)
					if version != "" && !strings.HasSuffix(title, " ("+version+")") && !strings.HasSuffix(title, " - "+version) {
						t.Title += " (" + t.Version + ")"
					}
					choices = append(choices, Match{ID: trackref.Remote(trackref.SourceTIDAL, t.ID), Song: Song{Title: t.Title, Artist: strings.Join(t.Artists, ", "), Album: t.AlbumTitle, DurationMS: t.DurationMS, ISRC: ingest.NormalizeISRC(t.ISRC)}})
				}
				r := best(s, choices)
				if r.Match != nil && (!r.Review || p.Rows[missing[s][0]].Match == nil) {
					for _, idx := range missing[s] {
						p.Rows[idx] = r
					}
					for j := range choices {
						if r.Match == &choices[j] {
							p.Remote[r.Match.ID] = res.tracks[j]
							break
						}
					}
				}
			}
			done += len(missing[s])
			progress(done, len(p.Rows))
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		p.Warning = "TIDAL search timed out. Review the remaining tracks before importing."
		return nil
	}
	return ctx.Err()
}

// Package playlistimport reads public playlist metadata and finds recordings
// the importing listener can play. No source audio or account tokens are used.
package playlistimport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/githubesson/lumen/internal/dbtext"
	"github.com/githubesson/lumen/internal/ingest"
)

const MaxTracks = 1000

var (
	spotifyPath    = regexp.MustCompile(`^/(?:intl-[a-z]{2}(?:-[a-zA-Z]{2})?/)?playlist/([a-zA-Z0-9]{22})/?$`)
	applePath      = regexp.MustCompile(`^/([a-z]{2})/playlist/(?:[^/]+/)?(pl\.[a-zA-Z0-9-]{1,128})/?$`)
	deezerPath     = regexp.MustCompile(`^/(?:[a-z]{2}(?:-[a-zA-Z]{2})?/)?playlist/([0-9]{1,24})/?$`)
	tidalPath      = regexp.MustCompile(`^/(?:browse/)?playlist/([a-fA-F0-9-]{16,40})/?$`)
	youtubeID      = regexp.MustCompile(`^[a-zA-Z0-9_-]{10,60}$`)
	shareID        = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	ErrUnavailable = errors.New("Lab86 couldn't read this playlist. Check that it's public and try again.")
	ErrProvider    = errors.New("Could not load the playlist from Lab86. Try again later.")
	ErrTooLarge    = errors.New("This playlist is too large. Import up to 1,000 tracks at a time.")
)

// Only forward the public playlist identifier and storefront. Never forward a
// user-supplied host, tracking query, invite token, fragment or owner slug.
func PublicURL(raw string) string {
	if len(raw) > 2048 {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil {
		return ""
	}
	switch strings.ToLower(u.Host) {
	case "open.spotify.com":
		if m := spotifyPath.FindStringSubmatch(u.Path); m != nil {
			return "https://open.spotify.com/playlist/" + m[1]
		}
	case "music.apple.com":
		if m := applePath.FindStringSubmatch(u.Path); m != nil {
			return "https://music.apple.com/" + m[1] + "/playlist/" + m[2]
		}
	case "deezer.com", "www.deezer.com":
		if m := deezerPath.FindStringSubmatch(u.Path); m != nil {
			return "https://www.deezer.com/playlist/" + m[1]
		}
	case "tidal.com", "www.tidal.com", "listen.tidal.com":
		if m := tidalPath.FindStringSubmatch(u.Path); m != nil {
			return "https://tidal.com/playlist/" + m[1]
		}
	case "youtube.com", "www.youtube.com", "music.youtube.com", "m.youtube.com":
		if id := u.Query().Get("list"); u.Path == "/playlist" && youtubeID.MatchString(id) {
			return "https://www.youtube.com/playlist?list=" + id
		}
	}
	return ""
}

type Song struct {
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Album      string `json:"album"`
	DurationMS int    `json:"duration_ms"`
	ISRC       string `json:"-"`
}
type Playlist struct {
	Name   string
	Tracks []Song
}

// Lab86's first call creates a 48-hour share. Only follow the opaque ID on
// the original API host, never its shareUrl or a redirect.
type Lab86 struct{ Transport http.RoundTripper }

func (l Lab86) Read(ctx context.Context, link string) (Playlist, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	client := &http.Client{Transport: l.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	body, _ := json.Marshal(map[string]string{"url": link})
	var created struct {
		Success bool
		Data    struct {
			ShareID    string
			TrackCount int
		}
	}
	if err := request(ctx, client, http.MethodPost, "from-url", body, &created); err != nil {
		return Playlist{}, err
	}
	if !created.Success || !shareID.MatchString(created.Data.ShareID) {
		return Playlist{}, ErrProvider
	}
	if created.Data.TrackCount > MaxTracks {
		return Playlist{}, ErrTooLarge
	}
	var shared struct {
		Success bool
		Data    struct {
			PlaylistName string
			TrackCount   int
			Tracks       []struct {
				Name, Artist, Album, ISRC string
				DurationMS                int `json:"duration_ms"`
			}
		}
	}
	if err := request(ctx, client, http.MethodGet, created.Data.ShareID, nil, &shared); err != nil {
		return Playlist{}, err
	}
	data := shared.Data
	if len(data.Tracks) > MaxTracks {
		return Playlist{}, ErrTooLarge
	}
	// Both counts are the length of the *stored* list after any upstream
	// omissions (Lab86 lib/share.ts). A mismatch means an incomplete share.
	if !shared.Success || len(data.Tracks) == 0 || len(data.Tracks) != created.Data.TrackCount || len(data.Tracks) != data.TrackCount {
		return Playlist{}, ErrProvider
	}
	p := Playlist{Name: strings.TrimSpace(dbtext.Clean(data.PlaylistName))}
	if len(p.Name) > 1024 {
		return Playlist{}, ErrProvider
	}
	if p.Name == "" {
		p.Name = "Imported playlist"
	}
	for _, t := range data.Tracks {
		if len(t.Name)+len(t.Artist)+len(t.Album) > 2048 || t.DurationMS < 0 {
			return Playlist{}, ErrProvider
		}
		p.Tracks = append(p.Tracks, Song{Title: strings.TrimSpace(dbtext.Clean(t.Name)), Artist: strings.TrimSpace(dbtext.Clean(t.Artist)), Album: strings.TrimSpace(dbtext.Clean(t.Album)), DurationMS: t.DurationMS, ISRC: ingest.NormalizeISRC(t.ISRC)})
	}
	return p, nil
}

func request(ctx context.Context, client *http.Client, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "https://music.lab86.io/api/share/"+path, bytes.NewReader(body))
	if err != nil {
		return ErrProvider
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return ErrProvider
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusBadRequest, http.StatusNotFound, http.StatusForbidden, http.StatusUnprocessableEntity:
		return ErrUnavailable
	default:
		return ErrProvider
	}
	const limit = 4 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, out) != nil {
		return ErrProvider
	}
	return nil
}

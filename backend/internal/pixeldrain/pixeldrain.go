// Package pixeldrain downloads pixeldrain files found in tracker catalogs at
// full speed. Pixeldrain throttles free downloads per IP once a day's 6 GB is
// spent and puts popular files behind a captcha, both of which a server that
// scans trackers runs into. The community speed-bypass mirrors
// (cdn18.pixeldrain.eu.cc through cdn50, a Cloudflare worker in front of
// pixeldrain's own /api/file endpoint) serve the same bytes without either.
//
// This is a port of SudipMHX/pixeldrain-speed-bypass and YlanzinhoY/Regieleki:
// rewrite the file id onto a mirror picked at random, move to the next mirror
// when one refuses, and, unlike them, end at pixeldrain itself so a mirror
// outage only costs speed. Lists (/l/{id}) expand into their files through
// pixeldrain's API, like a lastshare share.
package pixeldrain

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/githubesson/lumen/internal/httpx"
)

const (
	// apiBase is pixeldrain's own API. List lookups always go here, and a
	// download ends here when no mirror served the file.
	apiBase = "https://pixeldrain.com/api"

	mirrorDomain = "pixeldrain.eu.cc"
	mirrorFirst  = 18
	mirrorLast   = 50

	// mirrorTries bounds the mirrors one download tries before going to
	// pixeldrain itself. Every mirror fronts the same worker, so when three in
	// a row refuse, more of them rarely help and a dead mirror domain would
	// otherwise cost a dial timeout per mirror.
	mirrorTries = 3

	maxListBytes = 16 << 20
)

// hosts are pixeldrain's own domains. Detection is deliberately narrow, as for
// lastshare: look-alike domains are not pixeldrain's and stay plain URLs.
var hosts = []string{"pixeldrain.com", "pixeldrain.net", "pixeldra.in"}

// randIntN picks the first mirror. Tests replace it.
var randIntN = rand.IntN

// FileID returns the id of the pixeldrain file raw points to, or "". It
// accepts a file page (/u/{id}) and the API's file endpoint (/api/file/{id})
// on pixeldrain's domains, and a mirror's /api/file/{id} or bare /{id}.
func FileID(raw string) string {
	u, ok := parse(raw)
	if !ok {
		return ""
	}
	parts := pathParts(u.Path)
	switch {
	case isHost(u.Hostname()):
		if len(parts) == 2 && parts[0] == "u" {
			return validID(parts[1])
		}
		if len(parts) == 3 && parts[0] == "api" && parts[1] == "file" {
			return validID(parts[2])
		}
	case isMirrorHost(u.Hostname()):
		if len(parts) == 3 && parts[0] == "api" && parts[1] == "file" {
			return validID(parts[2])
		}
		if len(parts) == 1 {
			return validID(parts[0])
		}
	}
	return ""
}

// ListID returns the id of the pixeldrain list raw points to (/l/{id} or
// /api/list/{id}), or "". item is the list position the URL's "#item=N"
// fragment opens, which names one file of the list, or -1 for the whole list.
func ListID(raw string) (id string, item int) {
	u, ok := parse(raw)
	if !ok || !isHost(u.Hostname()) {
		return "", -1
	}
	parts := pathParts(u.Path)
	switch {
	case len(parts) == 2 && parts[0] == "l":
		id = validID(parts[1])
	case len(parts) == 3 && parts[0] == "api" && parts[1] == "list":
		id = validID(parts[2])
	}
	if id == "" {
		return "", -1
	}
	item = -1
	if values, err := url.ParseQuery(u.Fragment); err == nil {
		if n, err := strconv.Atoi(values.Get("item")); err == nil && n >= 0 {
			item = n
		}
	}
	return id, item
}

// IsListURL reports whether raw points to a pixeldrain list.
func IsListURL(raw string) bool {
	id, _ := ListID(raw)
	return id != ""
}

// FileURL is file id's page on pixeldrain. Lists expand into these: they are
// stable across scans, so they work as the download history's key.
func FileURL(id string) string {
	return "https://pixeldrain.com/u/" + url.PathEscape(id)
}

// DownloadURL is pixeldrain's own direct download of file id.
func DownloadURL(id string) string {
	return apiBase + "/file/" + url.PathEscape(id)
}

func mirrorURL(n int, id string) string {
	return fmt.Sprintf("https://cdn%d.%s/api/file/%s", n, mirrorDomain, url.PathEscape(id))
}

// mirrors returns n mirror numbers to try, from a random one onwards and
// wrapping past the last.
func mirrors(n int) []int {
	count := mirrorLast - mirrorFirst + 1
	n = min(n, count)
	start := randIntN(count)
	out := make([]int, n)
	for i := range out {
		out[i] = mirrorFirst + (start+i)%count
	}
	return out
}

// Do sends req, a GET for a pixeldrain file (FileID), through client. The
// file comes from the speed-bypass mirrors first: a mirror that fails to
// connect, refuses (403, 429) or errs (5xx) hands over to the next one. A
// mirror's 404 is pixeldrain's own "not found" passed through, so it skips
// straight to pixeldrain, which has the final say: its response comes back
// with any status, for the caller's usual status check. A request for any
// other URL is client.Do(req).
func Do(client *http.Client, req *http.Request) (*http.Response, error) {
	id := FileID(req.URL.String())
	if id == "" {
		return client.Do(req)
	}
	for _, n := range mirrors(mirrorTries) {
		resp, err := client.Do(withURL(req, mirrorURL(n, id)))
		if err != nil {
			if ctxErr := req.Context().Err(); ctxErr != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		discard(resp)
		if resp.StatusCode == http.StatusNotFound {
			break
		}
	}
	return client.Do(withURL(req, DownloadURL(id)))
}

// withURL is req aimed at rawURL, which is built here and always parses.
func withURL(req *http.Request, rawURL string) *http.Request {
	u, _ := url.Parse(rawURL)
	out := req.Clone(req.Context())
	out.URL = u
	// Clone keeps the original request's Host, which would override u's.
	out.Host = ""
	return out
}

// discard drains a little of a refused response so its connection can be
// reused, then closes it.
func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
}

// File is one file in a pixeldrain list.
type File struct {
	ID   string
	Name string
	Size int64
}

// List is the part of a pixeldrain list the downloader needs.
type List struct {
	ID    string
	Title string
	Files []File
}

// GetList fetches list id from pixeldrain's API through client, which must be
// the caller's SSRF-hardened download client.
func GetList(ctx context.Context, client *http.Client, id string) (List, error) {
	if validID(id) == "" {
		return List{}, fmt.Errorf("invalid pixeldrain list id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/list/"+url.PathEscape(id), nil)
	if err != nil {
		return List{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpx.BrowserUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return List{}, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return List{}, fmt.Errorf("pixeldrain list %s not found", id)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return List{}, fmt.Errorf("pixeldrain list %s: %s", id, resp.Status)
	}
	var doc struct {
		Title string `json:"title"`
		Files []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListBytes)).Decode(&doc); err != nil {
		return List{}, fmt.Errorf("pixeldrain list %s: decode: %w", id, err)
	}
	list := List{ID: id, Title: strings.TrimSpace(doc.Title)}
	for _, f := range doc.Files {
		fileID := validID(f.ID)
		if fileID == "" {
			continue
		}
		list.Files = append(list.Files, File{ID: fileID, Name: strings.TrimSpace(f.Name), Size: f.Size})
	}
	return list, nil
}

func parse(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u, true
	}
	return nil, false
}

func isHost(host string) bool {
	host = strings.ToLower(host)
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func isMirrorHost(host string) bool {
	host = strings.ToLower(host)
	return host == mirrorDomain || strings.HasSuffix(host, "."+mirrorDomain)
}

func pathParts(p string) []string {
	raw := strings.Split(strings.Trim(p, "/"), "/")
	out := raw[:0]
	for _, part := range raw {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// validID returns s when it looks like a pixeldrain id, else "".
func validID(s string) string {
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return ""
		}
	}
	return s
}

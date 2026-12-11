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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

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

	// maxListBytes fits pixeldrain's largest lists (10,000 files at well
	// under 1 KiB of JSON each).
	maxListBytes = 16 << 20

	// listTimeout bounds a list lookup, which runs outside the per-file
	// download timeout.
	listTimeout = 45 * time.Second
)

// hosts are pixeldrain's own domains. Detection is deliberately narrow, as for
// lastshare: look-alike domains are not pixeldrain's and stay plain URLs.
var hosts = []string{"pixeldrain.com", "pixeldrain.net", "pixeldrain.dev", "pixeldra.in"}

// randIntN picks the first mirror. Tests replace it.
var randIntN = rand.IntN

// mirrorHeaderTimeout bounds how long a mirror may take to answer before the
// next one is tried. Without it a mirror that accepts the connection and
// never answers would use up the caller's whole per-file timeout. It covers
// only the wait for headers, not the body. Tests lower it.
var mirrorHeaderTimeout = 30 * time.Second

var errMirrorSlow = errors.New("pixeldrain mirror did not answer in time")

// mirrorPause is how long downloads go straight to pixeldrain after none of
// one download's mirrors answered at all (each stalled or failed to connect)
// while pixeldrain did. Every mirror fronts the same worker, so until it is
// back each further file would only wait out the same timeouts first. Tests
// lower it.
var mirrorPause = 10 * time.Minute

var mirrorsDown struct {
	sync.Mutex
	until time.Time
}

func mirrorsPaused() bool {
	mirrorsDown.Lock()
	defer mirrorsDown.Unlock()
	return time.Now().Before(mirrorsDown.until)
}

func pauseMirrors() {
	mirrorsDown.Lock()
	mirrorsDown.until = time.Now().Add(mirrorPause)
	mirrorsDown.Unlock()
	slog.Warn("pixeldrain mirrors are not answering; downloading from pixeldrain directly for a while", "pause", mirrorPause)
}

// itemPattern finds the list position in a list link's fragment the way
// pixeldrain's own viewer does (/item=([\d]+)/ on location.hash).
var itemPattern = regexp.MustCompile(`item=(\d+)`)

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
	if m := itemPattern.FindStringSubmatch(u.Fragment); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			item = n
		}
	}
	return id, item
}

// IsDirect reports whether raw downloads a pixeldrain file itself, from
// pixeldrain's API or a mirror (/api/file/{id}), rather than showing a page:
// pixeldrain's for the file (/u/{id}) or the bypass site's
// (pixeldrain.eu.cc/{id}). A cdn host's bare /{id} redirects to its
// /api/file/{id}, which is what a download records.
func IsDirect(raw string) bool {
	u, ok := parse(raw)
	return ok && FileID(raw) != "" && len(pathParts(u.Path)) == 3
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
// file comes from the speed-bypass mirrors first. A mirror hands over to the
// next one when it fails to connect, takes longer than mirrorHeaderTimeout to
// answer, refuses (403, 408, 429), errs (5xx), or answers 2xx with something
// that isn't pixeldrain's file response. Any other 4xx is about the file, so
// it skips straight to pixeldrain. Pixeldrain has the final say: its response
// comes back with any status, for the caller's usual status check. When no
// mirror answered at all but pixeldrain did, so the fault is the mirrors' and
// not our network's, the next mirrorPause of downloads skip them. Any other
// request is client.Do(req).
func Do(client *http.Client, req *http.Request) (*http.Response, error) {
	id := FileID(req.URL.String())
	if id == "" || (req.Method != "" && req.Method != http.MethodGet) {
		return client.Do(req)
	}
	mirrorsSilent := false
	if !mirrorsPaused() {
		resp, answered, err := fromMirrors(client, req, id)
		if resp != nil || err != nil {
			return resp, err
		}
		mirrorsSilent = !answered
	}
	resp, err := client.Do(withURL(req, DownloadURL(id)))
	if mirrorsSilent && err == nil {
		pauseMirrors()
	}
	return resp, err
}

// fromMirrors returns a mirror's file response, or the error once the
// caller's context ended, or no response to go on to pixeldrain. answered
// reports whether any mirror gave an HTTP response at all.
func fromMirrors(client *http.Client, req *http.Request, id string) (resp *http.Response, answered bool, err error) {
	for _, n := range mirrors(mirrorTries) {
		resp, err := tryMirror(client, withURL(req, mirrorURL(n, id)))
		if err != nil {
			if req.Context().Err() != nil {
				return nil, answered, err
			}
			continue
		}
		answered = true
		switch code := resp.StatusCode; {
		case code >= 200 && code < 300 && resp.Header.Get("Content-Disposition") != "":
			return resp, true, nil
		case code >= 400 && code < 500 && code != http.StatusForbidden &&
			code != http.StatusRequestTimeout && code != http.StatusTooManyRequests:
			discard(resp)
			return nil, true, nil
		}
		discard(resp)
	}
	return nil, answered, nil
}

// tryMirror is client.Do(req), giving up on a mirror that hasn't answered
// within mirrorHeaderTimeout. The deadline stops once headers arrive, so the
// body can take as long as the caller's own context allows.
func tryMirror(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(mirrorHeaderTimeout, cancel)
	resp, err := client.Do(req.WithContext(ctx))
	if !timer.Stop() {
		// The deadline fired, maybe just as headers arrived: the body
		// would fail mid-read, so treat the mirror as too slow.
		if err == nil {
			discard(resp)
		}
		cancel()
		return nil, errMirrorSlow
	}
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// cancelOnClose releases a mirror attempt's context with its body.
type cancelOnClose struct {
	io.ReadCloser
	cancel func()
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// withURL is req aimed at rawURL, which is built here and always parses.
// Credentials the caller meant for req's host stay behind, since rawURL may be
// another host's: a mirror (a third party) or another pixeldrain domain.
func withURL(req *http.Request, rawURL string) *http.Request {
	u, _ := url.Parse(rawURL)
	out := req.Clone(req.Context())
	out.URL = u
	// Clone keeps the original request's Host, which would override u's.
	out.Host = ""
	for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization"} {
		out.Header.Del(h)
	}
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
	// Index is the file's position in the list, which "#item=N" links name.
	Index int
	ID    string
	Name  string
}

// List is the part of a pixeldrain list the downloader needs.
type List struct {
	ID    string
	Files []File
}

// GetList fetches list id from pixeldrain's API through client, which must be
// the caller's SSRF-hardened download client.
func GetList(ctx context.Context, client *http.Client, id string) (List, error) {
	if validID(id) == "" {
		return List{}, fmt.Errorf("invalid pixeldrain list id")
	}
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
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
		Files []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListBytes)).Decode(&doc); err != nil {
		return List{}, fmt.Errorf("pixeldrain list %s: decode: %w", id, err)
	}
	list := List{ID: id}
	for i, f := range doc.Files {
		fileID := validID(f.ID)
		if fileID == "" {
			continue
		}
		list.Files = append(list.Files, File{Index: i, ID: fileID, Name: strings.TrimSpace(f.Name)})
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
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func isMirrorHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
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

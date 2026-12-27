// Package sourceurl resolves the external file hosts used by tracker catalogs.
package sourceurl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/githubesson/lumen/internal/downloadfile"
	"github.com/githubesson/lumen/internal/httpx"
	"github.com/githubesson/lumen/internal/ingest"
	"github.com/githubesson/lumen/internal/lastshare"
	"github.com/githubesson/lumen/internal/pixeldrain"
)

const skipHost = "music.froste.lol"

// Resolve rewrites supported file-host URLs: a pillows.su or pixeldrain file
// page becomes its direct download. The callback preserves the integration's
// client configuration and is only invoked for imgur.gg files.
func Resolve(ctx context.Context, rawURL string, resolveImgur func(context.Context, string) (string, error)) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	pixeldrainID := pixeldrain.FileID(rawURL)
	switch {
	case lastshare.IsShareURL(rawURL):
		return "", fmt.Errorf("lastshare share could not be resolved to a file")
	case pixeldrain.IsListURL(rawURL):
		return "", fmt.Errorf("pixeldrain list could not be resolved to files")
	case pixeldrainID != "":
		return pixeldrain.DownloadURL(pixeldrainID), nil
	case host == "pillows.su" || strings.HasSuffix(host, ".pillows.su"):
		parts := httpx.PathParts(u.Path)
		if len(parts) >= 2 && parts[0] == "f" {
			return "https://api.pillows.su/api/download/" + url.PathEscape(parts[1]), nil
		}
	case host == "imgur.gg" || strings.HasSuffix(host, ".imgur.gg"):
		id := imgurGGFileID(u)
		if id == "" {
			return rawURL, nil
		}
		return resolveImgur(ctx, id)
	}
	return rawURL, nil
}

// NoAudioFiles is the skip reason for a share or list without audio files.
// It isn't final (downloadfile.SkipFinal): files can be added later.
const NoAudioFiles = "no audio files"

// Link is one file a tracker link stands for, as an Expander yields it.
type Link struct {
	URL string
	// OneOfMany is set when the tracker link stood for several files (a
	// lastshare share or pixeldrain list), so the tracker row's title names
	// none of them in particular.
	OneOfMany bool
	// Skip, when set, is why URL, the tracker link itself, has nothing to
	// download, to record as a skip: a share or list without audio files, or
	// a list item that isn't audio.
	Skip string
}

// Expander expands tracker links during one scan. HTTP must enforce the same
// URL/IP policy as the eventual downloader; nil uses the default hardened
// download client. It fetches each pixeldrain list once, however many rows
// link items of it, so use a new Expander per scan.
type Expander struct {
	HTTP  *http.Client
	lists map[string]listResult
}

type listResult struct {
	list pixeldrain.List
	err  error
}

// ExpandRecord expands a tracker row's nonblank links in order. Keep a
// failed link so the downloader records the failure in the usual way.
func (e *Expander) ExpandRecord(ctx context.Context, urls []string, logger *slog.Logger, source string) []Link {
	out := make([]Link, 0, len(urls))
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		links, err := e.Expand(ctx, raw)
		if err != nil {
			if logger != nil {
				logger.Warn(source+" source url expansion failed", "url", raw, "err", err)
			}
			out = append(out, Link{URL: raw})
			continue
		}
		out = append(out, links...)
	}
	return out
}

// Expand returns the files rawURL stands for: one Link per audio file of a
// lastshare share or pixeldrain list, and rawURL itself for anything else.
// An error means the share or list couldn't be read. It can quote the host's
// response body, so it belongs in logs, not in download history.
func (e *Expander) Expand(ctx context.Context, rawURL string) ([]Link, error) {
	switch {
	case lastshare.IsShareURL(rawURL):
		return e.expandLastshare(ctx, rawURL)
	case pixeldrain.IsListURL(rawURL):
		return e.expandPixeldrainList(ctx, rawURL)
	}
	return []Link{{URL: rawURL}}, nil
}

func (e *Expander) client() *http.Client {
	if e.HTTP != nil {
		return e.HTTP
	}
	return httpx.DefaultDownloadClient()
}

func (e *Expander) expandLastshare(ctx context.Context, rawURL string) ([]Link, error) {
	share, err := (&lastshare.Client{HTTP: e.client()}).Resolve(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	urls := make([]string, 0, len(share.Files))
	for _, f := range share.Files {
		if ingest.IsSupported(f.Name) {
			urls = append(urls, f.DownloadURL)
		}
	}
	return filesOf(rawURL, urls), nil
}

// expandPixeldrainList turns a pixeldrain list into its audio files' pages,
// or into the one file its "#item=N" fragment opens, as pixeldrain does.
func (e *Expander) expandPixeldrainList(ctx context.Context, rawURL string) ([]Link, error) {
	id, item := pixeldrain.ListID(rawURL)
	list, err := e.pixeldrainList(ctx, id)
	if err != nil {
		return nil, err
	}
	if item >= 0 {
		for _, f := range list.Files {
			if f.Index != item {
				continue
			}
			if !ingest.IsSupported(f.Name) {
				return []Link{{URL: rawURL, Skip: downloadfile.UnsupportedExtension(f.Name).Reason}}, nil
			}
			return []Link{{URL: pixeldrain.FileURL(f.ID)}}, nil
		}
		// The list changed since the link was made; it may change back.
		return []Link{{URL: rawURL, Skip: fmt.Sprintf("pixeldrain list has no item %d", item)}}, nil
	}
	urls := make([]string, 0, len(list.Files))
	for _, f := range list.Files {
		if ingest.IsSupported(f.Name) {
			urls = append(urls, pixeldrain.FileURL(f.ID))
		}
	}
	return filesOf(rawURL, urls), nil
}

func (e *Expander) pixeldrainList(ctx context.Context, id string) (pixeldrain.List, error) {
	if r, ok := e.lists[id]; ok {
		return r.list, r.err
	}
	list, err := pixeldrain.GetList(ctx, e.client(), id)
	if e.lists == nil {
		e.lists = map[string]listResult{}
	}
	e.lists[id] = listResult{list, err}
	return list, err
}

// filesOf is the links for the audio files rawURL stood for, or a skip when
// it had none.
func filesOf(rawURL string, urls []string) []Link {
	if len(urls) == 0 {
		return []Link{{URL: rawURL, Skip: NoAudioFiles}}
	}
	out := make([]Link, len(urls))
	for i, u := range urls {
		out[i] = Link{URL: u, OneOfMany: len(urls) > 1}
	}
	return out
}

// RecordOutdated reports whether a download recorded for sourceURL, which
// then resolved to resolvedURL, predates how the link is resolved now, so it
// deserves another look however settled it seems. A pixeldrain file link
// scanned before pixeldrain support fetched the file's page, not the file,
// and named it after the tracker row: a row like "Song (prod. X)" was
// skipped for the extension ". X)", however final that reads
// (downloadfile.SkipFinal), and one like "Song.mp3" had the page saved under
// that name, which ingest may even have made a silent track of. Only a
// record whose download URL is itself a pixeldrain page counts.
func RecordOutdated(sourceURL, resolvedURL string) bool {
	return pixeldrain.FileID(sourceURL) != "" && pixeldrain.FileID(resolvedURL) != "" && !pixeldrain.IsDirect(resolvedURL)
}

// Do sends a download request for a URL Resolve returned, through the
// caller's SSRF-hardened download client. It is client.Do(req), except that a
// pixeldrain file comes through pixeldrain's speed-bypass mirrors first
// (pixeldrain.Do). The response may carry any status, as from client.Do.
func Do(client *http.Client, req *http.Request) (*http.Response, error) {
	return pixeldrain.Do(client, req)
}

// ResolveImgurGG uses the integration's initialized HTTP client.
func ResolveImgurGG(ctx context.Context, id string, client *http.Client) (string, error) {
	apiURL := "https://imgur.gg/api/file/" + url.PathEscape(id) + "/download"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, nil)
	if err != nil {
		return "", err
	}
	for k, v := range imgurGGHeaders(id) {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("imgur.gg resolve %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	if strings.TrimSpace(parsed.URL) == "" {
		return "", fmt.Errorf("imgur.gg returned no download URL")
	}
	return parsed.URL, nil
}

func imgurGGHeaders(id string) map[string]string {
	return map[string]string{
		"Accept":          "*/*",
		"Accept-Language": "en-US,en;q=0.9",
		"Content-Type":    "application/json",
		"Origin":          "https://imgur.gg",
		"Referer":         "https://imgur.gg/f/" + id,
		"User-Agent":      httpx.BrowserUserAgent,
	}
}

func imgurGGFileID(u *url.URL) string {
	parts := httpx.PathParts(u.Path)
	if len(parts) >= 2 && parts[0] == "f" {
		return parts[1]
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return ""
}

func ShouldSkipURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == skipHost || strings.HasSuffix(host, "."+skipHost)
}

package tidal

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// assembleHLSFile streams a direct file at rawURL as is. For HLS it descends
// into a master playlist if present, then streams a decrypted body of all
// media segments, less any that trim drops from the media playlist. onRefused
// runs when TIDAL's media host refuses a segment after the response has
// started, too late to report as an error.
func (c *Client) assembleHLSFile(ctx context.Context, rawURL string, head bool, trim func(*parsedPlaylist), onRefused func()) (*http.Response, error) {
	if err := validateTIDALMediaURL(rawURL); err != nil {
		slog.Warn("tidal hls file url rejected", "url", logSafeURL(rawURL), "err", err)
		return nil, err
	}
	parsed, audio, err := c.fetchPlaylistOrAudio(ctx, rawURL, head)
	if err != nil || audio != nil {
		return audio, err
	}
	if parsed.isMaster {
		if len(parsed.variants) == 0 {
			return nil, errors.New("tidal master playlist had no variants")
		}
		variant := pickBestVariant(parsed.variants)
		variantURL := resolveHLSURI(parsed.base, variant.uri)
		if err := validateTIDALMediaURL(variantURL); err != nil {
			slog.Warn("tidal hls variant url rejected", "url", logSafeURL(variantURL), "err", err)
			return nil, err
		}
		slog.Debug("tidal hls master picked variant",
			"bandwidth", variant.bandwidth,
			"url", logSafeURL(variantURL))
		parsed, audio, err = c.fetchPlaylistOrAudio(ctx, variantURL, head)
		if err != nil || audio != nil {
			return audio, err
		}
		if parsed.isMaster {
			return nil, errors.New("tidal variant playlist was itself a master playlist")
		}
	}
	if len(parsed.segments) == 0 {
		return nil, errors.New("tidal media playlist had no segments")
	}
	trim(&parsed)
	base := parsed.base

	// Fetch keys up front so resolution errors surface before streaming. A
	// playlist may repeat one #EXT-X-KEY line before every segment, so each
	// distinct key URL is fetched once, and only after the number of
	// distinct keys has been checked.
	keyURLs := make([]string, len(parsed.keys))
	keyByURL := make(map[string][]byte)
	for i, k := range parsed.keys {
		if strings.EqualFold(k.method, "NONE") || k.method == "" {
			continue
		}
		if !strings.EqualFold(k.method, "AES-128") {
			return nil, fmt.Errorf("tidal hls unsupported key method %q", k.method)
		}
		keyURL := resolveHLSURI(base, k.uri)
		if err := validateTIDALMediaURL(keyURL); err != nil {
			slog.Warn("tidal hls key url rejected", "url", logSafeURL(keyURL), "err", err)
			return nil, err
		}
		keyURLs[i] = keyURL
		keyByURL[keyURL] = nil
	}
	if len(keyByURL) > maxHLSKeys {
		return nil, fmt.Errorf("tidal hls playlist has more than %d keys", maxHLSKeys)
	}

	header := http.Header{}
	header.Set("Content-Type", hlsContentType(parsed, base))
	header.Set("Cache-Control", "private, max-age=0")
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Header:        header,
		Body:          http.NoBody,
		ContentLength: -1,
	}
	if head {
		return resp, nil
	}

	keys := make([][]byte, len(parsed.keys))
	for i, keyURL := range keyURLs {
		if keyURL == "" {
			continue
		}
		if keyByURL[keyURL] == nil {
			keyBytes, kerr := c.fetchKey(ctx, keyURL)
			if kerr != nil {
				return nil, fmt.Errorf("tidal hls key fetch failed: %w", kerr)
			}
			keyByURL[keyURL] = keyBytes
		}
		keys[i] = keyByURL[keyURL]
	}

	pr, pw := io.Pipe()
	go func() {
		// Outside chi's Recoverer: a panic in segment parsing would otherwise
		// take the process down, and would leave the reader blocked on a pipe
		// nobody closes. Fail the pipe instead.
		defer func() {
			if p := recover(); p != nil {
				slog.Error("tidal hls segment writer panicked", "panic", p)
				_ = pw.CloseWithError(fmt.Errorf("tidal hls segment writer panicked"))
			}
		}()
		err := c.streamSegments(ctx, parsed, base, keys, pw)
		if err != nil {
			if errors.Is(err, ErrRefused) {
				onRefused()
			}
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	header.Set("Accept-Ranges", "none")
	resp.Body = pr
	return resp, nil
}

// fetchPlaylistOrAudio leaves a direct audio response open for the caller.
// Only playlists need to be buffered and parsed.
func (c *Client) fetchPlaylistOrAudio(ctx context.Context, rawURL string, head bool) (parsedPlaylist, *http.Response, error) {
	resp, err := c.openStream(ctx, rawURL, nil)
	if err != nil {
		slog.Warn("tidal hls playlist fetch failed", "url", logSafeURL(rawURL), "err", err)
		return parsedPlaylist{}, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden {
			return parsedPlaylist{}, nil, mediaRefusal(rawURL, resp.Status)
		}
		return parsedPlaylist{}, nil, fmt.Errorf("tidal hls playlist fetch failed: %s", resp.Status)
	}
	base := hlsPlaylistURL(resp, rawURL)
	if base == nil {
		resp.Header.Set("Accept-Ranges", "none")
		resp.Header.Set("Cache-Control", "private, max-age=0")
		if head {
			resp.Body.Close()
			resp.Body = http.NoBody
		}
		return parsedPlaylist{}, resp, nil
	}
	body, err := readHLSPlaylist(resp)
	if err != nil {
		slog.Warn("tidal hls playlist read failed", "url", logSafeURL(rawURL), "err", err)
		return parsedPlaylist{}, nil, err
	}
	parsed, perr := parseHLSPlaylist(body)
	if perr != nil {
		return parsedPlaylist{}, nil, fmt.Errorf("tidal hls playlist parse failed: %w", perr)
	}
	parsed.base = base
	return parsed, nil, nil
}

// fetchKey downloads an AES-128 key (16 bytes) from keyURL.
func (c *Client) fetchKey(ctx context.Context, keyURL string) ([]byte, error) {
	resp, err := c.openStream(ctx, keyURL, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return nil, mediaRefusal(keyURL, resp.Status)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("tidal hls key fetch status %s", resp.Status)
	}
	key, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return nil, err
	}
	if len(key) != 16 {
		return nil, fmt.Errorf("tidal hls key has unexpected length %d", len(key))
	}
	return key, nil
}

// streamSegments fetches the fMP4 init section (if any) and each segment
// sequentially, decrypts AES-128-CBC segments with their associated key+IV,
// strips PKCS7 padding per segment, and writes the concatenated plaintext to
// w. The init section is written first so the assembled file has valid
// ftyp/moov boxes before the moof/mdat fragments.
func (c *Client) streamSegments(ctx context.Context, parsed parsedPlaylist, base *url.URL, keys [][]byte, w io.Writer) error {
	if parsed.initURI != "" {
		initURL := resolveHLSURI(base, parsed.initURI)
		if err := validateTIDALMediaURL(initURL); err != nil {
			slog.Warn("tidal hls init url rejected", "url", logSafeURL(initURL), "err", err)
			return err
		}
		resp, err := c.openStream(ctx, initURL, nil)
		if err != nil {
			slog.Warn("tidal hls init fetch failed", "url", logSafeURL(initURL), "err", err)
			return err
		}
		if err := writeHLSSegment(resp, w, parsed.initKey, keys, parsed.keys, 0); err != nil {
			return fmt.Errorf("tidal hls init: %w", err)
		}
	}
	for i, seg := range parsed.segments {
		segURL := resolveHLSURI(base, seg.uri)
		if err := validateTIDALMediaURL(segURL); err != nil {
			slog.Warn("tidal hls segment url rejected", "url", logSafeURL(segURL), "err", err)
			return err
		}
		resp, err := c.openStream(ctx, segURL, nil)
		if err != nil {
			slog.Warn("tidal hls segment fetch failed", "url", logSafeURL(segURL), "err", err)
			return err
		}
		if err := writeHLSSegment(resp, w, seg.keyIndex, keys, parsed.keys, parsed.mediaSequence+uint64(i)); err != nil {
			return fmt.Errorf("tidal hls segment %d: %w", i+1, err)
		}
	}
	return nil
}

// Encrypted segments need a complete ciphertext for CBC padding validation.
// 32 MiB accommodates large lossless audio segments without unbounded buffering.
const maxEncryptedHLSSegmentBytes = 32 << 20

func writeHLSSegment(resp *http.Response, w io.Writer, keyIndex int, keys [][]byte, refs []hlsKeyRef, sequence uint64) error {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return &RefusedError{cause: fmt.Errorf("tidal media host refused a segment: %s", resp.Status)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %s", resp.Status)
	}
	if keyIndex < 0 || keyIndex >= len(keys) || keys[keyIndex] == nil {
		_, err := io.Copy(w, resp.Body)
		return err
	}
	if keyIndex >= len(refs) {
		return errors.New("missing encryption key metadata")
	}
	if resp.ContentLength > maxEncryptedHLSSegmentBytes {
		return errors.New("encrypted segment exceeds size limit")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEncryptedHLSSegmentBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxEncryptedHLSSegmentBytes {
		return errors.New("encrypted segment exceeds size limit")
	}
	plain, err := decryptHLSSegment(body, keys[keyIndex], refs[keyIndex].iv, sequence)
	if err != nil {
		return err
	}
	_, err = w.Write(plain)
	return err
}

// hlsPlaylistURL returns the base for relative entries, or nil for audio.
// Either URL may identify the playlist, but only the final URL locates it.
func hlsPlaylistURL(resp *http.Response, rawURL string) *url.URL {
	requested, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	base := requested
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "mpegurl") || strings.Contains(ct, "application/vnd.apple") ||
		strings.HasSuffix(strings.ToLower(requested.Path), ".m3u8") || strings.HasSuffix(strings.ToLower(base.Path), ".m3u8") {
		return base
	}
	return nil
}

func readHLSPlaylist(resp *http.Response) (string, error) {
	defer resp.Body.Close()
	const maxPlaylistBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxPlaylistBytes {
		return "", errors.New("tidal hls playlist exceeds 4 MiB")
	}
	return string(body), nil
}

func rewriteHLSPlaylist(playlist, baseRawURL string, proxyURL func(string) string) string {
	if proxyURL == nil {
		return playlist
	}
	base, _ := url.Parse(baseRawURL)
	lines := strings.Split(playlist, "\n")
	for i, line := range lines {
		lines[i] = rewriteHLSURIAttributes(line, base, proxyURL)
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		resolved := resolveHLSURI(base, trimmed)
		if resolved != "" {
			lines[i] = proxyURL(resolved)
		}
	}
	return strings.Join(lines, "\n")
}

func rewriteHLSURIAttributes(line string, base *url.URL, proxyURL func(string) string) string {
	return hlsURIAttrRe.ReplaceAllStringFunc(line, func(match string) string {
		parts := hlsURIAttrRe.FindStringSubmatch(match)
		resolved := resolveHLSURI(base, parts[1])
		if resolved == "" {
			return match
		}
		return `URI="` + proxyURL(resolved) + `"`
	})
}

func resolveHLSURI(base *url.URL, rawURI string) string {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	return u.String()
}

// ---- HLS download assembly helpers ----

type hlsVariant struct {
	uri       string
	bandwidth int64
	// attrs is the #EXT-X-STREAM-INF line that describes it.
	attrs string
}

type hlsKeyRef struct {
	method string
	uri    string
	iv     []byte
}

type hlsSegment struct {
	uri      string
	keyIndex int
	length   time.Duration // zero when the playlist doesn't say
}

// maxHLSSegments bounds the segments one download fetches. Every non-comment
// line of a media playlist is a segment, so the 4 MiB playlist cap alone
// still admits a couple of million tiny URIs, each a sequential GET on a
// route with no request timeout. TIDAL cuts tracks into segments of about
// 4 s, so even a 24-hour recording needs ~21,600; 30,000 leaves room for
// shorter segments without letting a hostile playlist run unbounded.
const maxHLSSegments = 30000

// maxHLSKeys bounds the distinct AES-128 keys fetched before a download
// starts, which a hostile playlist could otherwise list by the hundred
// thousand. Rotating the key on every segment is the most a valid playlist
// does, so the cap matches the segment cap.
const maxHLSKeys = maxHLSSegments

type parsedPlaylist struct {
	base          *url.URL
	isMaster      bool
	variants      []hlsVariant
	segments      []hlsSegment
	keys          []hlsKeyRef
	mediaSequence uint64
	// initURI is the #EXT-X-MAP URI (fMP4 initialization section). Empty for
	// non-fMP4 playlists. The init segment carries the ftyp/moov boxes that
	// make a concatenated .m4s file playable; without it the segments are
	// orphaned moof/mdat fragments.
	initURI string
	initKey int
}

// Repeating an EXT-X-KEY creates a new index even for the same declaration.
func (p *parsedPlaylist) sameKey(i, j int) bool {
	if i < 0 || j < 0 {
		return i == j
	}
	a, b := p.keys[i], p.keys[j]
	return strings.EqualFold(a.method, b.method) && a.uri == b.uri && bytes.Equal(a.iv, b.iv)
}

func parseHLSPlaylist(body string) (parsedPlaylist, error) {
	var p parsedPlaylist
	lines := strings.Split(body, "\n")
	curKeyIndex := -1
	var curLength time.Duration
	var pendingVariant *hlsVariant
	for _, raw := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			switch {
			case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
				// The media sequence is the default AES-128 IV, so reading a
				// bad value as 0 would decrypt every segment to garbage.
				n, err := strconv.ParseUint(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64)
				if err != nil {
					return p, errors.New("hls media sequence is not an unsigned 64-bit integer")
				}
				p.mediaSequence = n
			case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
				bw := bandwidthFromAttrs(line)
				p.isMaster = true
				pendingVariant = &hlsVariant{bandwidth: bw, attrs: line}
			case strings.HasPrefix(line, "#EXT-X-KEY:"):
				k, err := parseKeyAttrs(line)
				if err != nil {
					return p, err
				}
				if strings.EqualFold(k.method, "NONE") {
					curKeyIndex = -1
				} else {
					p.keys = append(p.keys, k)
					curKeyIndex = len(p.keys) - 1
				}
			case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
				return p, errors.New("hls segment byte ranges are unsupported")
			case strings.HasPrefix(line, "#EXT-X-MAP:"):
				attrs := hlsAttributes(line)
				if _, ranged := attrs["BYTERANGE"]; ranged {
					return p, errors.New("hls initialization byte ranges are unsupported")
				}
				u := strings.TrimSpace(attrs["URI"])
				if u == "" {
					return p, errors.New("hls initialization section has no URI")
				}
				// Assembly writes one initialization section before all media.
				if len(p.segments) > 0 && (u != p.initURI || !p.sameKey(p.initKey, curKeyIndex)) {
					return p, errors.New("changing hls initialization sections is unsupported")
				}
				p.initURI = u
				p.initKey = curKeyIndex
			case strings.HasPrefix(line, "#EXTINF:"):
				// Next non-comment line is a segment URI; handled below.
				curLength = segmentLength(strings.TrimPrefix(line, "#EXTINF:"))
			}
			continue
		}
		if pendingVariant != nil {
			pendingVariant.uri = line
			p.variants = append(p.variants, *pendingVariant)
			pendingVariant = nil
			continue
		}
		if len(p.segments) == maxHLSSegments {
			return p, fmt.Errorf("hls playlist has more than %d segments", maxHLSSegments)
		}
		p.segments = append(p.segments, hlsSegment{uri: line, keyIndex: curKeyIndex, length: curLength})
		curLength = 0
	}
	return p, nil
}

// segmentLength parses #EXTINF's "<seconds>,[<title>]", or returns 0 if that
// isn't a plausible length.
func segmentLength(value string) time.Duration {
	value, _, _ = strings.Cut(value, ",")
	seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || !(seconds > 0 && seconds < 3600) {
		return 0
	}
	return time.Duration(math.Round(seconds * float64(time.Second)))
}

func pickBestVariant(variants []hlsVariant) hlsVariant {
	best := variants[0]
	for _, v := range variants[1:] {
		if v.bandwidth > best.bandwidth {
			best = v
		}
	}
	return best
}

func hlsContentType(parsed parsedPlaylist, base *url.URL) string {
	// The init segment (#EXT-X-MAP) is the most reliable signal for fMP4.
	if parsed.initURI != "" {
		if u, err := url.Parse(strings.TrimSpace(parsed.initURI)); err == nil {
			if base != nil {
				u = base.ResolveReference(u)
			}
			if strings.EqualFold(path.Ext(u.Path), ".flac") {
				return "audio/flac"
			}
		}
		return "audio/mp4"
	}
	for _, seg := range parsed.segments {
		u, err := url.Parse(strings.TrimSpace(seg.uri))
		if err != nil {
			continue
		}
		if base != nil {
			u = base.ResolveReference(u)
		}
		ext := strings.ToLower(path.Ext(u.Path))
		switch ext {
		case ".flac":
			return "audio/flac"
		case ".ts", ".m2t":
			return "video/mp2t"
		case ".mp4", ".m4s", ".aac", ".cmfa", ".cmfv":
			return "audio/mp4"
		case ".ogg", ".oga":
			return "audio/ogg"
		case ".wav":
			return "audio/wav"
		}
	}
	return "audio/mp4"
}

func decryptHLSSegment(ciphertext, key, iv []byte, mediaSeq uint64) ([]byte, error) {
	if len(key) != 16 {
		return nil, fmt.Errorf("aes key length %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	var ivBytes [16]byte
	if len(iv) == 16 {
		copy(ivBytes[:], iv)
	} else {
		// HLS default IV: 128-bit big-endian media sequence number.
		for i := 0; i < 16; i++ {
			ivBytes[15-i] = byte(mediaSeq >> (8 * i))
		}
	}
	if len(ciphertext)%block.BlockSize() != 0 {
		return nil, fmt.Errorf("ciphertext length %d not a multiple of block size", len(ciphertext))
	}
	out := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, ivBytes[:]).CryptBlocks(out, ciphertext)
	return pkcs7Unpad(out), nil
}

func pkcs7Unpad(in []byte) []byte {
	if len(in) == 0 {
		return in
	}
	pad := int(in[len(in)-1])
	if pad <= 0 || pad > 16 || pad > len(in) {
		return in
	}
	for i := len(in) - pad; i < len(in); i++ {
		if int(in[i]) != pad {
			return in
		}
	}
	return in[:len(in)-pad]
}

func parseKeyAttrs(line string) (hlsKeyRef, error) {
	var k hlsKeyRef
	attrs := hlsAttributes(line)
	k.method = strings.TrimSpace(attrs["METHOD"])
	if k.method == "" {
		return k, errors.New("hls key missing METHOD")
	}
	if strings.EqualFold(k.method, "NONE") {
		return k, nil
	}
	k.uri = strings.TrimSpace(attrs["URI"])
	if k.uri == "" {
		return k, errors.New("hls aes-128 key missing URI")
	}
	if v, ok := attrs["IV"]; ok {
		// Ignoring a malformed IV would fall back to the media-sequence IV
		// and decrypt to garbage, so anything but the 128-bit hex value the
		// spec requires is an error.
		v = strings.TrimSpace(v)
		if len(v) != 34 || !strings.EqualFold(v[:2], "0x") {
			return k, errors.New("hls key iv is not 0x followed by 32 hex digits")
		}
		b, err := hex.DecodeString(v[2:])
		if err != nil {
			return k, fmt.Errorf("hls key iv decode: %w", err)
		}
		k.iv = b
	}
	return k, nil
}

// hlsAttributes splits a tag's attribute list (everything after the first
// ':') into name=value pairs. Quoted values keep their commas and lose their
// quotes, so a URI containing ",IV=" or "METHOD=" can't be read as another
// attribute, which a regexp over the whole line would do. The first of a
// repeated name wins.
func hlsAttributes(line string) map[string]string {
	attrs := map[string]string{}
	_, rest, ok := strings.Cut(line, ":")
	if !ok {
		return attrs
	}
	for rest != "" {
		name, after, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		name = strings.TrimSpace(name)
		var value string
		if strings.HasPrefix(after, `"`) {
			// HLS quoted strings have no escapes: the value ends at the next
			// quote, and an unterminated one runs to the end of the line.
			value, rest, _ = strings.Cut(after[1:], `"`)
			_, rest, _ = strings.Cut(rest, ",")
		} else {
			value, rest, _ = strings.Cut(after, ",")
		}
		if _, seen := attrs[name]; !seen {
			attrs[name] = value
		}
	}
	return attrs
}

func bandwidthFromAttrs(line string) int64 {
	n, _ := strconv.ParseInt(hlsAttributes(line)["BANDWIDTH"], 10, 64)
	return n
}

var (
	urlRe        = regexp.MustCompile(`https?://[^\s"'<>()]+`)
	hlsURIAttrRe = regexp.MustCompile(`URI="([^"]+)"`)
)

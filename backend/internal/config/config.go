package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/githubesson/lumen/internal/tidal"
)

type Config struct {
	HTTPAddr                 string
	DatabaseURL              string
	MusicPath                string
	TranscodeCache           string
	AudioAnalysisConcurrency int
	AdminUsername            string
	AdminPassword            string
	// AdminPasswordFile is ADMIN_PASSWORD_FILE as set; see
	// AdminPasswordFiles for where a generated password actually goes.
	AdminPasswordFile string
	CookieName        string
	CookieSecure      bool
	SessionTTL        time.Duration
	// APITrackerBaseURL overrides the tracker-API instance for all scans,
	// including pins with their own stored api_base_url. Blank means each
	// pin's stored URL, falling back to apitracker.DefaultBaseURL.
	APITrackerBaseURL          string
	APITrackerScanPollInterval time.Duration
	APITrackerFileTimeout      time.Duration
	ArtistGridScanPollInterval time.Duration
	ArtistGridFileTimeout      time.Duration
	FilenScanPollInterval      time.Duration
	FilenFileTimeout           time.Duration
	FilenDownloaderNode        string
	FilenDownloaderScript      string
	TIDALCountryCode           string
	TIDALQuality               string
	TIDALHifiAPIURL            string
	TIDALDownloadPollInterval  time.Duration
	TIDALDownloadFileTimeout   time.Duration
	// TIDALDownloadMinFreeBytes pauses auto-downloads below this much free
	// space on the destination volume. Set via TIDAL_DOWNLOAD_MIN_FREE_MB.
	TIDALDownloadMinFreeBytes int64
	// TIDALCacheMaxBytes caps the TIDAL audio kept on disk after it was
	// played. Set via TIDAL_CACHE_MAX_MB; 0 keeps none.
	TIDALCacheMaxBytes int64
	// TIDALCacheDir is {TranscodeCache}/tidal-audio.
	TIDALCacheDir      string
	LastFMAPIKey       string
	LastFMSharedSecret string
	TrustedProxies     []string
	// PublicHosts allowlists the hostnames that may appear in generated
	// share/embed/og:url absolute URLs. Set via PUBLIC_HOSTS
	// (comma-separated); docker-compose requires it. Empty trusts the
	// request's Host (and whatever a trusted proxy forwarded), which is only
	// safe while every request arrives through a proxy that pins Host, so
	// startup warns about it.
	PublicHosts []string
	// CoverSignKey is the HMAC secret used to mint/verify public signed
	// cover-art URLs (for Discord Rich Presence, which fetches large_image
	// server-side and has no cookies). Set via COVER_SIGN_KEY (hex-encoded);
	// if unset, a random 32-byte key is generated at startup — signed URLs
	// rotate on each restart, but Discord just re-fetches. The same secret
	// signs share-page and preview-MP4 URLs, which have identical trust
	// properties (the signature is the auth).
	CoverSignKey []byte
	// CoverSignKeyEphemeral is true when CoverSignKey was randomly generated
	// because COVER_SIGN_KEY wasn't set. Main uses it to emit a warning.
	CoverSignKeyEphemeral bool
	// PreviewCacheDir is where generated share-preview MP4s are cached.
	// Defaults to {TranscodeCache}/previews so both transcode artifacts
	// live under a single mounted cache volume.
	PreviewCacheDir string
	// PersonalUploadQuotaBytes caps the total size of one non-admin user's
	// personal uploads. Set via PERSONAL_UPLOAD_QUOTA_MB; 0 disables the cap.
	PersonalUploadQuotaBytes int64
}

func FromEnv() (*Config, error) {
	cookieSecure, err := boolenv("COOKIE_SECURE", true)
	if err != nil {
		return nil, err
	}
	sessionTTL, err := durenv("SESSION_TTL", 30*24*time.Hour)
	if err != nil {
		return nil, err
	}
	apiPoll, err := durenv("API_TRACKER_SCAN_POLL_INTERVAL", 5*time.Minute)
	if err != nil {
		return nil, err
	}
	apiFileTimeout, err := durenv("API_TRACKER_FILE_TIMEOUT", 30*time.Minute)
	if err != nil {
		return nil, err
	}
	artistPoll, err := durenv("ARTISTGRID_SCAN_POLL_INTERVAL", 5*time.Minute)
	if err != nil {
		return nil, err
	}
	artistFileTimeout, err := durenv("ARTISTGRID_FILE_TIMEOUT", 30*time.Minute)
	if err != nil {
		return nil, err
	}
	filenPoll, err := durenv("FILEN_SCAN_POLL_INTERVAL", 5*time.Minute)
	if err != nil {
		return nil, err
	}
	filenFileTimeout, err := durenv("FILEN_FILE_TIMEOUT", 30*time.Minute)
	if err != nil {
		return nil, err
	}
	tidalDownloadPoll, err := durenv("TIDAL_DOWNLOAD_POLL_INTERVAL", 5*time.Minute)
	if err != nil {
		return nil, err
	}
	tidalDownloadFileTimeout, err := durenv("TIDAL_DOWNLOAD_FILE_TIMEOUT", 30*time.Minute)
	if err != nil {
		return nil, err
	}
	tidalDownloadMinFreeMB, err := nonnegintenv("TIDAL_DOWNLOAD_MIN_FREE_MB", 5<<10)
	if err != nil {
		return nil, err
	}
	tidalCacheMaxMB, err := nonnegintenv("TIDAL_CACHE_MAX_MB", 5<<10)
	if err != nil {
		return nil, err
	}
	trustedProxies, err := proxyenv("TRUSTED_PROXIES")
	if err != nil {
		return nil, err
	}
	uploadQuotaMB, err := nonnegintenv("PERSONAL_UPLOAD_QUOTA_MB", defaultPersonalUploadQuotaMB)
	if err != nil {
		return nil, err
	}
	parallel, err := nonnegintenv("AUDIO_ANALYSIS_CONCURRENCY", 4)
	if err != nil || parallel < 1 || parallel > 8 {
		return nil, fmt.Errorf("AUDIO_ANALYSIS_CONCURRENCY must be an integer from 1 to 8")
	}
	c := &Config{
		AudioAnalysisConcurrency:   int(parallel),
		HTTPAddr:                   getenv("HTTP_ADDR", ":8080"),
		DatabaseURL:                os.Getenv("DATABASE_URL"),
		MusicPath:                  getenv("MUSIC_PATH", "/music"),
		TranscodeCache:             getenv("TRANSCODE_CACHE", "/cache"),
		AdminUsername:              getenv("ADMIN_USERNAME", "admin"),
		AdminPassword:              os.Getenv("ADMIN_PASSWORD"),
		CookieName:                 getenv("SESSION_COOKIE", "mlsession"),
		CookieSecure:               cookieSecure,
		SessionTTL:                 sessionTTL,
		APITrackerBaseURL:          getenv("API_TRACKER_BASE_URL", ""),
		APITrackerScanPollInterval: apiPoll,
		APITrackerFileTimeout:      apiFileTimeout,
		ArtistGridScanPollInterval: artistPoll,
		ArtistGridFileTimeout:      artistFileTimeout,
		FilenScanPollInterval:      filenPoll,
		FilenFileTimeout:           filenFileTimeout,
		FilenDownloaderNode:        getenv("FILEN_DOWNLOADER_NODE", "node"),
		FilenDownloaderScript:      getenv("FILEN_DOWNLOADER_SCRIPT", ""),
		TIDALCountryCode:           strings.ToUpper(getenv("TIDAL_COUNTRY_CODE", "US")),
		TIDALQuality:               strings.ToUpper(getenv("TIDAL_QUALITY", "LOSSLESS")),
		TIDALHifiAPIURL:            strings.TrimSpace(os.Getenv("TIDAL_HIFI_API_URL")),
		TIDALDownloadPollInterval:  tidalDownloadPoll,
		TIDALDownloadFileTimeout:   tidalDownloadFileTimeout,
		TIDALDownloadMinFreeBytes:  tidalDownloadMinFreeMB << 20,
		TIDALCacheMaxBytes:         tidalCacheMaxMB << 20,
		LastFMAPIKey:               getenv("LASTFM_API_KEY", ""),
		LastFMSharedSecret:         getenv("LASTFM_SHARED_SECRET", ""),
		TrustedProxies:             trustedProxies,
		PublicHosts:                splitenv("PUBLIC_HOSTS"),
		PersonalUploadQuotaBytes:   uploadQuotaMB << 20,
	}
	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	if _, err := tidal.ParseHifiAPIURL(c.TIDALHifiAPIURL); err != nil {
		return nil, err
	}
	key, ephemeral, err := loadCoverSignKey()
	if err != nil {
		return nil, err
	}
	c.CoverSignKey = key
	c.CoverSignKeyEphemeral = ephemeral
	c.AdminPasswordFile = os.Getenv("ADMIN_PASSWORD_FILE")
	c.PreviewCacheDir = getenv("PREVIEW_CACHE", filepath.Join(c.TranscodeCache, "previews"))
	c.TIDALCacheDir = filepath.Join(c.TranscodeCache, "tidal-audio")
	return c, nil
}

func loadCoverSignKey() ([]byte, bool, error) {
	raw := strings.TrimSpace(os.Getenv("COVER_SIGN_KEY"))
	if raw != "" {
		k, err := hex.DecodeString(raw)
		if err != nil {
			return nil, false, fmt.Errorf("COVER_SIGN_KEY must be hex-encoded: %w", err)
		}
		if len(k) < 16 {
			return nil, false, fmt.Errorf("COVER_SIGN_KEY must decode to at least 16 bytes, got %d", len(k))
		}
		return k, false, nil
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, false, fmt.Errorf("generate cover sign key: %w", err)
	}
	return k, true, nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func boolenv(k string, def bool) (bool, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean, got %q: %w", k, v, err)
	}
	return b, nil
}

// defaultPersonalUploadQuotaMB is 20 GiB per user.
const defaultPersonalUploadQuotaMB = 20 << 10

func nonnegintenv(k string, def int64) (int64, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > 1<<40 {
		return 0, fmt.Errorf("%s must be a non-negative integer, got %q", k, v)
	}
	return n, nil
}

func durenv(k string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration, got %q: %w", k, v, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero, got %q", k, v)
	}
	return d, nil
}

func splitenv(k string) []string {
	v := os.Getenv(k)
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := parts[:0]
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func proxyenv(k string) ([]string, error) {
	values := splitenv(k)
	for _, value := range values {
		if net.ParseIP(value) != nil {
			continue
		}
		if _, _, err := net.ParseCIDR(value); err == nil {
			continue
		}
		return nil, fmt.Errorf("%s contains invalid IP or CIDR %q", k, value)
	}
	return values, nil
}

// AdminPasswordFiles lists where a generated first-run admin password may be
// written, in order of preference. An explicit ADMIN_PASSWORD_FILE is the only
// choice. Otherwise the music volume comes first (it persists in the Compose
// setup), then the user config directory for local runs where MUSIC_PATH is
// left at a default that isn't writable.
func (c *Config) AdminPasswordFiles() []string {
	if c.AdminPasswordFile != "" {
		return []string{c.AdminPasswordFile}
	}
	out := []string{filepath.Join(c.MusicPath, ".initial-admin-password")}
	if dir, err := os.UserConfigDir(); err == nil {
		out = append(out, filepath.Join(dir, "lumen", "initial-admin-password"))
	}
	return out
}

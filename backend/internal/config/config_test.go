package config

import (
	"strings"
	"testing"
	"time"
)

func TestBoolenvRejectsMalformedValue(t *testing.T) {
	t.Setenv("TEST_BOOLEAN", "sometimes")
	if _, err := boolenv("TEST_BOOLEAN", true); err == nil || !strings.Contains(err.Error(), "TEST_BOOLEAN") {
		t.Fatalf("boolenv error = %v, want named validation error", err)
	}
}

func TestDurenvRejectsMalformedAndNonPositiveValues(t *testing.T) {
	for _, value := range []string{"later", "0s", "-1m"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("TEST_DURATION", value)
			if _, err := durenv("TEST_DURATION", time.Minute); err == nil || !strings.Contains(err.Error(), "TEST_DURATION") {
				t.Fatalf("durenv(%q) error = %v, want named validation error", value, err)
			}
		})
	}
}

func TestProxyenvValidatesEveryEntry(t *testing.T) {
	t.Setenv("TEST_PROXIES", "127.0.0.1,10.0.0.0/8")
	values, err := proxyenv("TEST_PROXIES")
	if err != nil || len(values) != 2 {
		t.Fatalf("proxyenv valid = %v, %v", values, err)
	}

	t.Setenv("TEST_PROXIES", "127.0.0.1,not-an-address")
	if _, err := proxyenv("TEST_PROXIES"); err == nil || !strings.Contains(err.Error(), "not-an-address") {
		t.Fatalf("proxyenv invalid error = %v", err)
	}
}

func TestNonnegintenv(t *testing.T) {
	t.Setenv("TEST_QUOTA", "")
	if n, err := nonnegintenv("TEST_QUOTA", 7); err != nil || n != 7 {
		t.Fatalf("default = %d, %v", n, err)
	}
	t.Setenv("TEST_QUOTA", "0")
	if n, err := nonnegintenv("TEST_QUOTA", 7); err != nil || n != 0 {
		t.Fatalf("zero = %d, %v", n, err)
	}
	for _, value := range []string{"-1", "lots", "1099511627777"} {
		t.Setenv("TEST_QUOTA", value)
		if _, err := nonnegintenv("TEST_QUOTA", 7); err == nil || !strings.Contains(err.Error(), "TEST_QUOTA") {
			t.Fatalf("nonnegintenv(%q) error = %v, want named validation error", value, err)
		}
	}
}

func TestTIDALCache(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("TRANSCODE_CACHE", "/cache")
	for raw, want := range map[string]int64{"": 5 << 30, "0": 0, "100": 100 << 20} {
		t.Setenv("TIDAL_CACHE_MAX_MB", raw)
		cfg, err := FromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TIDALCacheMaxBytes != want || cfg.TIDALCacheDir != "/cache/tidal-audio" {
			t.Errorf("TIDAL_CACHE_MAX_MB=%q: %d bytes in %s, want %d", raw, cfg.TIDALCacheMaxBytes, cfg.TIDALCacheDir, want)
		}
	}
	t.Setenv("TIDAL_CACHE_MAX_MB", "-1")
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "TIDAL_CACHE_MAX_MB") {
		t.Errorf("negative size: %v", err)
	}
}

func TestAudioAnalysisConcurrency(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	for raw, want := range map[string]int{"": 4, "1": 1, "8": 8, "0": 0, "9": 0, "-1": 0, "2.5": 0} {
		t.Setenv("AUDIO_ANALYSIS_CONCURRENCY", raw)
		cfg, err := FromEnv()
		if want == 0 {
			if err == nil || !strings.Contains(err.Error(), "AUDIO_ANALYSIS_CONCURRENCY") {
				t.Errorf("expected invalid concurrency %q, got %v", raw, err)
			}
		} else if err != nil {
			t.Errorf("concurrency %q: %v", raw, err)
		} else if cfg.AudioAnalysisConcurrency != want {
			t.Errorf("concurrency %q: got %d, want %d", raw, cfg.AudioAnalysisConcurrency, want)
		}
	}
}

func TestTIDALHifiAPIURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	for _, raw := range []string{"http://[", "localhost:8080", "ftp://host", "https:///no-host"} {
		t.Setenv("TIDAL_HIFI_API_URL", raw)
		if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "TIDAL_HIFI_API_URL") {
			t.Errorf("TIDAL_HIFI_API_URL=%q returned %v", raw, err)
		}
	}
	for _, raw := range []string{"", " http://hifi-api:8000/ ", "https://example.test"} {
		t.Setenv("TIDAL_HIFI_API_URL", raw)
		if _, err := FromEnv(); err != nil {
			t.Errorf("TIDAL_HIFI_API_URL=%q returned %v", raw, err)
		}
	}
}

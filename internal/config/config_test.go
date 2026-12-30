package config

import (
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := load(env(map[string]string{"SCRAPER_API_KEY": "0123456789abcdef"}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Addr != ":8080" {
		t.Errorf("Addr = %q, want :8080", cfg.Addr)
	}
	if cfg.CacheTTL != 10*time.Minute || cfg.ProviderTimeout != 12*time.Second || cfg.StreamURLTTL != 6*time.Hour {
		t.Errorf("unexpected default durations: %v %v %v", cfg.CacheTTL, cfg.ProviderTimeout, cfg.StreamURLTTL)
	}
	if cfg.VidlinkBaseURL != "https://vidlink.pro" {
		t.Errorf("VidlinkBaseURL = %q", cfg.VidlinkBaseURL)
	}
	if cfg.VidsrcBaseURL != "https://vidsrc2.ru" {
		t.Errorf("VidsrcBaseURL = %q", cfg.VidsrcBaseURL)
	}
	if cfg.VidrockBaseURL != "https://vidrock.to" {
		t.Errorf("VidrockBaseURL = %q", cfg.VidrockBaseURL)
	}
	if len(cfg.SigningKey) != 32 {
		t.Errorf("derived signing key length = %d, want 32", len(cfg.SigningKey))
	}
	if len(cfg.AllowedOrigins) != 0 {
		t.Errorf("AllowedOrigins = %v, want empty", cfg.AllowedOrigins)
	}
}

func TestLoadCustomValues(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"PORT":               "9090",
		"SCRAPER_API_KEY":    "0123456789abcdef",
		"STREAM_SIGNING_KEY": "abcdef0123456789",
		"ALLOWED_ORIGINS":    "https://difilm.example, http://localhost:5173,https://difilm.example/",
		"CACHE_TTL":          "5m",
		"PROVIDER_TIMEOUT":   "8s",
		"STREAM_URL_TTL":     "2h",
		"PUBLIC_BASE_URL":    "https://Scraper.Example.com/",
		"VIDLINK_BASE_URL":   "https://vidlink.pro/",
		"VIDSRC_BASE_URL":    "https://Vidsrc.Example.com/",
		"VIDROCK_BASE_URL":   "https://Vidrock.Example.com/",
		"LOG_LEVEL":          "debug",
	}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Addr != ":9090" || string(cfg.SigningKey) != "abcdef0123456789" {
		t.Errorf("unexpected addr or signing key: %q %q", cfg.Addr, cfg.SigningKey)
	}
	if len(cfg.AllowedOrigins) != 2 || cfg.AllowedOrigins[0] != "https://difilm.example" || cfg.AllowedOrigins[1] != "http://localhost:5173" {
		t.Errorf("AllowedOrigins = %v", cfg.AllowedOrigins)
	}
	if cfg.PublicBaseURL != "https://scraper.example.com" {
		t.Errorf("PublicBaseURL = %q", cfg.PublicBaseURL)
	}
	if cfg.VidsrcBaseURL != "https://vidsrc.example.com" {
		t.Errorf("VidsrcBaseURL = %q", cfg.VidsrcBaseURL)
	}
	if cfg.VidrockBaseURL != "https://vidrock.example.com" {
		t.Errorf("VidrockBaseURL = %q", cfg.VidrockBaseURL)
	}
	if cfg.CacheTTL != 5*time.Minute || cfg.ProviderTimeout != 8*time.Second || cfg.StreamURLTTL != 2*time.Hour {
		t.Errorf("unexpected durations: %v %v %v", cfg.CacheTTL, cfg.ProviderTimeout, cfg.StreamURLTTL)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	base := map[string]string{"SCRAPER_API_KEY": "0123456789abcdef"}
	cases := []struct {
		name string
		set  map[string]string
		want string
	}{
		{"missing api key", map[string]string{"SCRAPER_API_KEY": ""}, "SCRAPER_API_KEY is required"},
		{"short api key", map[string]string{"SCRAPER_API_KEY": "short"}, "at least 16"},
		{"bad port", map[string]string{"PORT": "70000"}, "PORT must be"},
		{"wildcard origin", map[string]string{"ALLOWED_ORIGINS": "*"}, "not *"},
		{"origin with path", map[string]string{"ALLOWED_ORIGINS": "https://example.com/app"}, "origins only"},
		{"bad cache ttl", map[string]string{"CACHE_TTL": "1s"}, "CACHE_TTL"},
		{"bad provider timeout", map[string]string{"PROVIDER_TIMEOUT": "2m"}, "PROVIDER_TIMEOUT"},
		{"bad log level", map[string]string{"LOG_LEVEL": "trace"}, "LOG_LEVEL"},
		{"base url with path", map[string]string{"PUBLIC_BASE_URL": "https://example.com/scraper"}, "PUBLIC_BASE_URL"},
		{"bad vidsrc base url", map[string]string{"VIDSRC_BASE_URL": "https://example.com/path"}, "VIDSRC_BASE_URL"},
		{"bad vidrock base url", map[string]string{"VIDROCK_BASE_URL": "https://example.com/path"}, "VIDROCK_BASE_URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values := make(map[string]string, len(base)+len(tc.set))
			for k, v := range base {
				values[k] = v
			}
			for k, v := range tc.set {
				values[k] = v
			}
			_, err := load(env(values))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

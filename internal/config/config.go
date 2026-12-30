// Package config loads and validates the scraper service configuration from
// environment variables.
package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultPort            = 8080
	defaultCacheTTL        = 10 * time.Minute
	defaultProviderTimeout = 12 * time.Second
	defaultStreamURLTTL    = 6 * time.Hour
	defaultVidlinkBaseURL  = "https://vidlink.pro"
	defaultVidsrcBaseURL   = "https://vidsrc2.ru"
	defaultVidrockBaseURL  = "https://vidrock.to"
	minAPIKeyLength        = 16
	minSigningKeyLength    = 16
)

// Config is the validated runtime configuration.
type Config struct {
	Addr            string
	APIKey          string
	SigningKey      []byte
	AllowedOrigins  []string
	CacheTTL        time.Duration
	ProviderTimeout time.Duration
	StreamURLTTL    time.Duration
	PublicBaseURL   string
	VidlinkBaseURL  string
	VidsrcBaseURL   string
	VidrockBaseURL  string
	LogLevel        slog.Level
}

// Load reads configuration from the process environment.
func Load() (Config, error) {
	return load(os.Getenv)
}

func load(getenv func(string) string) (Config, error) {
	cfg := Config{
		AllowedOrigins:  []string{},
		CacheTTL:        defaultCacheTTL,
		ProviderTimeout: defaultProviderTimeout,
		StreamURLTTL:    defaultStreamURLTTL,
		VidlinkBaseURL:  defaultVidlinkBaseURL,
		VidsrcBaseURL:   defaultVidsrcBaseURL,
		VidrockBaseURL:  defaultVidrockBaseURL,
		LogLevel:        slog.LevelInfo,
	}

	if raw := strings.TrimSpace(getenv("PORT")); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("PORT must be a number between 1 and 65535")
		}
		cfg.Addr = ":" + strconv.Itoa(port)
	} else {
		cfg.Addr = ":" + strconv.Itoa(defaultPort)
	}

	cfg.APIKey = strings.TrimSpace(getenv("SCRAPER_API_KEY"))
	if cfg.APIKey == "" {
		return Config{}, errors.New("SCRAPER_API_KEY is required")
	}
	if len(cfg.APIKey) < minAPIKeyLength {
		return Config{}, fmt.Errorf("SCRAPER_API_KEY must be at least %d characters", minAPIKeyLength)
	}

	if raw := strings.TrimSpace(getenv("STREAM_SIGNING_KEY")); raw != "" {
		if len(raw) < minSigningKeyLength {
			return Config{}, fmt.Errorf("STREAM_SIGNING_KEY must be at least %d characters", minSigningKeyLength)
		}
		cfg.SigningKey = []byte(raw)
	} else {
		// Derive a separate signing key from the API key so deployments with a
		// single secret still get unforgeable stream URLs.
		sum := sha256.Sum256([]byte("difilm-stream-signing:" + cfg.APIKey))
		cfg.SigningKey = sum[:]
	}

	origins, err := parseOrigins(getenv("ALLOWED_ORIGINS"))
	if err != nil {
		return Config{}, err
	}
	cfg.AllowedOrigins = origins

	if raw := strings.TrimSpace(getenv("CACHE_TTL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 10*time.Second || d > 24*time.Hour {
			return Config{}, errors.New("CACHE_TTL must be a duration between 10s and 24h")
		}
		cfg.CacheTTL = d
	}

	if raw := strings.TrimSpace(getenv("PROVIDER_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second || d > 60*time.Second {
			return Config{}, errors.New("PROVIDER_TIMEOUT must be a duration between 1s and 60s")
		}
		cfg.ProviderTimeout = d
	}

	if raw := strings.TrimSpace(getenv("STREAM_URL_TTL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			return Config{}, errors.New("STREAM_URL_TTL must be a duration between 1m and 24h")
		}
		cfg.StreamURLTTL = d
	}

	if raw := strings.TrimSpace(getenv("PUBLIC_BASE_URL")); raw != "" {
		normalized, err := normalizeBaseURL(raw)
		if err != nil {
			return Config{}, fmt.Errorf("PUBLIC_BASE_URL: %w", err)
		}
		cfg.PublicBaseURL = normalized
	}

	if raw := strings.TrimSpace(getenv("VIDLINK_BASE_URL")); raw != "" {
		normalized, err := normalizeBaseURL(raw)
		if err != nil {
			return Config{}, fmt.Errorf("VIDLINK_BASE_URL: %w", err)
		}
		cfg.VidlinkBaseURL = normalized
	}

	if raw := strings.TrimSpace(getenv("VIDSRC_BASE_URL")); raw != "" {
		normalized, err := normalizeBaseURL(raw)
		if err != nil {
			return Config{}, fmt.Errorf("VIDSRC_BASE_URL: %w", err)
		}
		cfg.VidsrcBaseURL = normalized
	}

	if raw := strings.TrimSpace(getenv("VIDROCK_BASE_URL")); raw != "" {
		normalized, err := normalizeBaseURL(raw)
		if err != nil {
			return Config{}, fmt.Errorf("VIDROCK_BASE_URL: %w", err)
		}
		cfg.VidrockBaseURL = normalized
	}

	if raw := strings.ToLower(strings.TrimSpace(getenv("LOG_LEVEL"))); raw != "" {
		switch raw {
		case "debug":
			cfg.LogLevel = slog.LevelDebug
		case "info":
			cfg.LogLevel = slog.LevelInfo
		case "warn", "warning":
			cfg.LogLevel = slog.LevelWarn
		case "error":
			cfg.LogLevel = slog.LevelError
		default:
			return Config{}, errors.New("LOG_LEVEL must be one of debug, info, warn, error")
		}
	}

	return cfg, nil
}

func parseOrigins(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}, nil
	}
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if part == "*" {
			return nil, errors.New("ALLOWED_ORIGINS must list explicit origins, not *")
		}
		u, err := url.Parse(part)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("ALLOWED_ORIGINS contains an invalid origin: %q", part)
		}
		if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("ALLOWED_ORIGINS must contain origins only (scheme://host[:port]): %q", part)
		}
		origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	return origins, nil
}

func normalizeBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("must be an absolute http(s) URL")
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be an origin without path, query, or credentials")
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

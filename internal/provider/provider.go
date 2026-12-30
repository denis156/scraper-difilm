// Package provider defines the contract between the HTTP server and stream
// providers. Only vidlink is implemented today; additional providers can be
// added without touching the server layer.
package provider

import (
	"context"
	"errors"
	"fmt"
)

// ErrNoSources is returned when a provider has no playable source for the
// requested media.
var ErrNoSources = errors.New("no sources available")

// Media identifies one movie or one TV episode by TMDB ID.
type Media struct {
	Type     string // "movie" or "tv"
	TMDBID   int
	Season   int    // TV only, 1-based
	Episode  int    // TV only, 1-based
	Language string // optional TMDB original_language code used to prefer original-language sources
}

// IsTV reports whether the media is a TV episode.
func (m Media) IsTV() bool { return m.Type == "tv" }

// Valid reports whether the media fields are in a sane range.
func (m Media) Valid() bool {
	if m.TMDBID < 1 || m.TMDBID > 1_000_000_000 {
		return false
	}
	switch m.Type {
	case "movie":
		return m.Season == 0 && m.Episode == 0
	case "tv":
		return m.Season >= 1 && m.Season <= 10_000 && m.Episode >= 1 && m.Episode <= 100_000
	default:
		return false
	}
}

// Key returns the cache key for the media.
func (m Media) Key() string {
	key := fmt.Sprintf("movie:%d", m.TMDBID)
	if m.IsTV() {
		key = fmt.Sprintf("tv:%d:%d:%d", m.TMDBID, m.Season, m.Episode)
	}
	if m.Language != "" {
		return key + ":" + m.Language
	}
	return key
}

// Linker turns raw upstream URLs into signed URLs served by this scraper.
type Linker interface {
	StreamURL(rawURL string, headers map[string]string) (string, error)
	PlaylistURL(rawURL string, headers map[string]string) (string, error)
	SubtitleURL(rawURL string) (string, error)
}

// Source is one playable stream.
type Source struct {
	URL       string `json:"url"`
	Type      string `json:"type"`    // "mp4", "hls", or "dash"
	Quality   string `json:"quality"` // e.g. "1080p" or "auto"
	Language  string `json:"language,omitempty"`
	Codec     string `json:"codec,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	Proxied   bool   `json:"proxied"`
}

// Subtitle is one subtitle track. URL always serves WebVTT.
type Subtitle struct {
	ID       string `json:"id,omitempty"`
	Language string `json:"language"`
	Label    string `json:"label"`
	Format   string `json:"format"` // always "vtt"
	URL      string `json:"url"`
}

// Embed is an iframe fallback when no direct source is playable.
type Embed struct {
	Type string `json:"type"` // "iframe"
	URL  string `json:"url"`
}

// Result is the JSON returned by the media endpoints.
type Result struct {
	Provider  string     `json:"provider"`
	Type      string     `json:"type"`
	TMDBID    int        `json:"tmdbId"`
	Season    int        `json:"season,omitempty"`
	Episode   int        `json:"episode,omitempty"`
	SourceID  string     `json:"sourceId,omitempty"`
	Sources   []Source   `json:"sources"`
	Subtitles []Subtitle `json:"subtitles"`
	Embed     *Embed     `json:"embed,omitempty"`
}

// Provider resolves media to playable sources.
type Provider interface {
	Name() string
	Fetch(ctx context.Context, media Media) (*Result, error)
}

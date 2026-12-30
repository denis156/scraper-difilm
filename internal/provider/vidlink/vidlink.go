// Package vidlink resolves TMDB movies and TV episodes using vidlink.pro's
// JSON API. It is the first provider of scraper-difilm.
package vidlink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/denis156/scraper-difilm/internal/httpx"
	"github.com/denis156/scraper-difilm/internal/provider"
)

const (
	// playbackEnvironment asks Vidlink for its best stream response. With
	// "dash-hevc" Vidlink returns real DASH/HLS playlists for movies (with
	// upstream headers) and proxied MP4 qualities for TV episodes. The
	// "standard" environment instead serves decoy HTML landing pages for
	// movies.
	playbackEnvironment = "dash-hevc"
	defaultBaseURL      = "https://vidlink.pro"
	maxAPIResponseBytes = 2 << 20
	maxAttempts         = 2
	retryDelay          = 250 * time.Millisecond
)

// Config configures a Vidlink provider.
type Config struct {
	BaseURL string
	Client  *http.Client
	Linker  provider.Linker
}

// Provider implements provider.Provider for vidlink.pro.
type Provider struct {
	baseURL string
	client  *http.Client
	linker  provider.Linker
	now     func() time.Time
}

// New validates cfg and returns a Vidlink provider.
func New(cfg Config) (*Provider, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultBaseURL
	}
	u, err := httpx.ValidateURL(base)
	if err != nil {
		return nil, fmt.Errorf("vidlink: invalid base URL: %w", err)
	}
	if u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("vidlink: base URL must be an origin without path or query")
	}
	if cfg.Client == nil {
		return nil, errors.New("vidlink: HTTP client is required")
	}
	if cfg.Linker == nil {
		return nil, errors.New("vidlink: linker is required")
	}
	return &Provider{
		baseURL: strings.TrimRight(base, "/"),
		client:  cfg.Client,
		linker:  cfg.Linker,
		now:     time.Now,
	}, nil
}

// Name returns the provider identifier used in responses and cache keys.
func (p *Provider) Name() string { return "vidlink" }

type apiResponse struct {
	SourceID string     `json:"sourceId"`
	Stream   *apiStream `json:"stream"`
}

type apiStream struct {
	ID              string                `json:"id"`
	Type            string                `json:"type"`
	DeliveryType    string                `json:"deliveryType"`
	TTL             int                   `json:"TTL"`
	Qualities       map[string]apiQuality `json:"qualities"`
	Captions        []apiCaption          `json:"captions"`
	Playlist        string                `json:"playlist"`
	PlaylistHeaders map[string]string     `json:"playlistHeaders"`
	PlaybackMeta    *apiPlaybackMetadata  `json:"playbackMetadata"`
	RequiresProxy   bool                  `json:"requiresProxy"`
	Flags           []string              `json:"flags"`
}

type apiPlaybackMetadata struct {
	Format      string      `json:"format"`
	CodecName   string      `json:"codecName"`
	Resolutions []flexInt64 `json:"resolutions"`
	Size        flexInt64   `json:"size"`
	Duration    flexInt64   `json:"duration"`
}

type apiQuality struct {
	Type          string            `json:"type"`
	URL           string            `json:"url"`
	CodecName     string            `json:"codecName"`
	Size          flexInt64         `json:"size"`
	Headers       map[string]string `json:"headers"`
	RequiresProxy bool              `json:"requiresProxy"`
}

type apiCaption struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	Language string `json:"language"`
	Type     string `json:"type"`
}

// flexInt64 accepts either a JSON number or a numeric string (Vidlink sends
// file sizes as strings).
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.TrimSpace(s[1 : len(s)-1])
		if s == "" {
			*f = 0
			return nil
		}
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt64(v)
		return nil
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt64(v)
		return nil
	}
	return fmt.Errorf("vidlink: invalid size %q", string(b))
}

// Fetch requests sources for media from Vidlink and converts them into the
// provider result contract (signed proxy URLs, WebVTT subtitle URLs, embed
// fallback).
func (p *Provider) Fetch(ctx context.Context, media provider.Media) (*provider.Result, error) {
	if !media.Valid() {
		return nil, errors.New("vidlink: invalid media")
	}

	apiURL, err := p.apiURL(media)
	if err != nil {
		return nil, err
	}

	body, err := p.fetchAPI(ctx, apiURL)
	if err != nil {
		return nil, err
	}

	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("vidlink: decode response: %w", err)
	}
	if resp.Stream == nil {
		return nil, provider.ErrNoSources
	}

	result := &provider.Result{
		Provider:  p.Name(),
		Type:      media.Type,
		TMDBID:    media.TMDBID,
		Season:    media.Season,
		Episode:   media.Episode,
		SourceID:  resp.SourceID,
		Sources:   make([]provider.Source, 0, len(resp.Stream.Qualities)+1),
		Subtitles: make([]provider.Subtitle, 0, len(resp.Stream.Captions)),
		Embed: &provider.Embed{
			Type: "iframe",
			URL:  p.embedURL(media),
		},
	}

	type rankedSource struct {
		height int
		source provider.Source
	}
	ranked := make([]rankedSource, 0, len(resp.Stream.Qualities))
	for rawHeight, q := range resp.Stream.Qualities {
		height, err := strconv.Atoi(strings.TrimSpace(rawHeight))
		if err != nil || height <= 0 || height > 100_000 {
			continue
		}
		u, ok := allowedStreamURL(q.URL)
		if !ok {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(q.Type))
		if typ == "" {
			typ = "mp4"
		}
		if typ != "mp4" && typ != "hls" {
			continue
		}

		// HLS playlists always go through the proxy so relative segment URIs
		// can be rewritten. MP4 is proxied when Vidlink marks it requiresProxy
		// or attaches upstream headers (e.g. Origin/Referer for the CDN).
		proxied := typ == "hls" || q.RequiresProxy || len(q.Headers) > 0
		src := provider.Source{
			Type:      typ,
			Quality:   strconv.Itoa(height) + "p",
			Codec:     strings.ToLower(strings.TrimSpace(q.CodecName)),
			SizeBytes: int64(q.Size),
			Proxied:   proxied,
		}
		if proxied {
			var link string
			if typ == "hls" {
				link, err = p.linker.PlaylistURL(u.String(), q.Headers)
			} else {
				link, err = p.linker.StreamURL(u.String(), q.Headers)
			}
			if err != nil {
				continue
			}
			src.URL = link
		} else {
			src.URL = u.String()
		}
		ranked = append(ranked, rankedSource{height: height, source: src})
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].height > ranked[j].height })
	for _, r := range ranked {
		result.Sources = append(result.Sources, r.source)
	}

	// HLS/DASH manifests from Vidlink's playlist field: movies use these
	// (HLS for some titles, HEVC DASH for others), with short-lived CDN
	// headers that must be kept inside the signed playlist token.
	if len(result.Sources) == 0 {
		if src, ok := p.playlistSource(resp.Stream); ok {
			result.Sources = append(result.Sources, src)
		}
	}

	for _, c := range resp.Stream.Captions {
		u, ok := allowedPublicURL(c.URL)
		if !ok {
			continue
		}
		link, err := p.linker.SubtitleURL(u.String())
		if err != nil {
			continue
		}
		language := strings.TrimSpace(c.Language)
		if language == "" {
			language = "Unknown"
		}
		result.Subtitles = append(result.Subtitles, provider.Subtitle{
			ID:       c.ID,
			Language: language,
			Label:    language,
			Format:   "vtt",
			URL:      link,
		})
	}

	return result, nil
}

// playlistSource converts Vidlink's stream.playlist (HLS or DASH manifest)
// into a proxied source. The playlist token carries upstream headers such as
// the CDN's short-lived edge-cache Cookie and also authorizes relative child
// requests rewritten by the stream proxy.
func (p *Provider) playlistSource(stream *apiStream) (provider.Source, bool) {
	raw := strings.TrimSpace(stream.Playlist)
	if raw == "" {
		return provider.Source{}, false
	}
	u, ok := allowedStreamURL(raw)
	if !ok {
		return provider.Source{}, false
	}
	kind := playlistKind(stream, u)
	if kind == "" {
		return provider.Source{}, false
	}
	link, err := p.linker.PlaylistURL(u.String(), stream.PlaylistHeaders)
	if err != nil {
		return provider.Source{}, false
	}
	src := provider.Source{
		URL:     link,
		Type:    kind,
		Quality: "auto",
		Proxied: true,
	}
	if meta := stream.PlaybackMeta; meta != nil {
		src.Codec = strings.ToLower(strings.TrimSpace(meta.CodecName))
		src.SizeBytes = int64(meta.Size)
		var maxHeight int64
		for _, r := range meta.Resolutions {
			if int64(r) > maxHeight && r > 0 && r <= 100_000 {
				maxHeight = int64(r)
			}
		}
		if maxHeight > 0 {
			src.Quality = strconv.FormatInt(maxHeight, 10) + "p"
		}
	}
	return src, true
}

func playlistKind(stream *apiStream, u *url.URL) string {
	delivery := strings.ToLower(strings.TrimSpace(stream.DeliveryType))
	typ := strings.ToLower(strings.TrimSpace(stream.Type))
	format := ""
	if stream.PlaybackMeta != nil {
		format = strings.ToLower(strings.TrimSpace(stream.PlaybackMeta.Format))
	}
	path := strings.ToLower(u.Path)
	if delivery == "dash" || typ == "dash" || format == "dash" || strings.HasSuffix(path, ".mpd") {
		return "dash"
	}
	if delivery == "hls" || typ == "hls" || format == "hls" || strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u") {
		return "hls"
	}
	return ""
}

func (p *Provider) apiURL(media provider.Media) (string, error) {
	token := encodeToken(strconv.Itoa(media.TMDBID), p.now())
	if media.IsTV() {
		return fmt.Sprintf("%s/api/b/tv/%s/%d/%d?multiLang=1", p.baseURL, token, media.Season, media.Episode), nil
	}
	if media.Type == "movie" {
		return fmt.Sprintf("%s/api/b/movie/%s?multiLang=1", p.baseURL, token), nil
	}
	return "", fmt.Errorf("vidlink: unsupported media type %q", media.Type)
}

func (p *Provider) embedURL(media provider.Media) string {
	if media.IsTV() {
		return fmt.Sprintf("%s/tv/%d/%d/%d", p.baseURL, media.TMDBID, media.Season, media.Episode)
	}
	return fmt.Sprintf("%s/movie/%d", p.baseURL, media.TMDBID)
}

func (p *Provider) fetchAPI(ctx context.Context, apiURL string) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryDelay):
			}
		}
		body, status, err := p.doRequest(ctx, apiURL)
		if err == nil && status == http.StatusOK {
			return body, nil
		}
		if err == nil {
			lastErr = fmt.Errorf("vidlink: API returned HTTP %d", status)
			if status != http.StatusTooManyRequests && status < 500 {
				return nil, lastErr
			}
		} else {
			lastErr = fmt.Errorf("vidlink: request failed: %w", err)
		}
	}
	return nil, lastErr
}

func (p *Provider) doRequest(ctx context.Context, apiURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", httpx.DefaultUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", p.baseURL)
	req.Header.Set("Referer", p.baseURL+"/")
	req.Header.Set("X-Playback-Environment", playbackEnvironment)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(body)) > maxAPIResponseBytes {
		return nil, resp.StatusCode, errors.New("vidlink: API response too large")
	}
	return body, resp.StatusCode, nil
}

// allowedPublicURL validates an upstream URL and rejects literal private IPs.
func allowedPublicURL(raw string) (*url.URL, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	u, err := httpx.ValidateURL(raw)
	if err != nil {
		return nil, false
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !httpx.IsPublicIP(ip) {
		return nil, false
	}
	return u, true
}

// allowedStreamURL also rejects Vidlink's decoy landing-page URLs. When Vidlink
// has no playable file for the requested environment it returns identical
// fzmovies.net / fzmovies.cms HTML pages for every quality key; those are not
// media and must never be handed to a player.
func allowedStreamURL(raw string) (*url.URL, bool) {
	u, ok := allowedPublicURL(raw)
	if !ok {
		return nil, false
	}
	host := strings.ToLower(u.Hostname())
	for _, decoy := range []string{"fzmovies.net", "fzmovies.cms", "ailok.pe"} {
		if host == decoy || strings.HasSuffix(host, "."+decoy) {
			return nil, false
		}
	}
	path := strings.ToLower(u.EscapedPath())
	if strings.HasSuffix(path, ".htm") || strings.HasSuffix(path, ".html") {
		return nil, false
	}
	return u, true
}

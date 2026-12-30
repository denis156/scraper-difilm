// Package vidrock resolves TMDB movies and TV episodes using vidrock.to's
// JSON API. The API returns per-server HLS URLs encrypted with AES-256-GCM; the
// provider decrypts them and signs proxied playlist links.
package vidrock

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/denis156/scraper-difilm/internal/httpx"
	"github.com/denis156/scraper-difilm/internal/provider"
)

const (
	defaultBaseURL = "https://vidrock.to"

	maxAPIResponseBytes = 2 << 20
	sourceKeyHex        = "7f3e9c2a8b5d1f4e6a9c3b7d2e5f8a1c4b6d9e2f5a8c1b4d7e9f2a5c8b1d4e7f"
)

var sourceKey = func() []byte {
	key, err := hex.DecodeString(sourceKeyHex)
	if err != nil {
		panic(err)
	}
	return key
}()

// Config configures a Vidrock provider.
type Config struct {
	BaseURL string
	Client  *http.Client
	Linker  provider.Linker
}

// Provider implements provider.Provider for vidrock.to.
type Provider struct {
	baseURL string
	client  *http.Client
	linker  provider.Linker
}

// New validates cfg and returns a Vidrock provider.
func New(cfg Config) (*Provider, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultBaseURL
	}
	u, err := httpx.ValidateURL(base)
	if err != nil {
		return nil, fmt.Errorf("vidrock: invalid base URL: %w", err)
	}
	if u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("vidrock: base URL must be an origin without path or query")
	}
	if cfg.Client == nil {
		return nil, errors.New("vidrock: HTTP client is required")
	}
	if cfg.Linker == nil {
		return nil, errors.New("vidrock: linker is required")
	}
	return &Provider{
		baseURL: strings.TrimRight(base, "/"),
		client:  cfg.Client,
		linker:  cfg.Linker,
	}, nil
}

// Name returns the provider identifier used in responses and cache keys.
func (p *Provider) Name() string { return "vidrock" }

type apiSource struct {
	URL      string `json:"url"`
	Language string `json:"language"`
	Flag     string `json:"flag"`
	Type     string `json:"type"`
}

type candidate struct {
	name     string
	rawURL   string
	typ      string
	language string
}

// languageAliases maps Vidrock's display language names to TMDB/ISO 639-1
// codes. Multiple names can map to the same code (e.g. Mandarin/Cantonese).
var languageAliases = map[string]string{
	"arabic":     "ar",
	"bengali":    "bn",
	"cantonese":  "zh",
	"chinese":    "zh",
	"czech":      "cs",
	"danish":     "da",
	"dutch":      "nl",
	"english":    "en",
	"filipino":   "tl",
	"finnish":    "fi",
	"french":     "fr",
	"german":     "de",
	"greek":      "el",
	"hebrew":     "he",
	"hindi":      "hi",
	"hungarian":  "hu",
	"indonesian": "id",
	"italian":    "it",
	"japanese":   "ja",
	"korean":     "ko",
	"malay":      "ms",
	"mandarin":   "zh",
	"norwegian":  "no",
	"persian":    "fa",
	"polish":     "pl",
	"portuguese": "pt",
	"punjabi":    "pa",
	"romanian":   "ro",
	"russian":    "ru",
	"spanish":    "es",
	"swedish":    "sv",
	"tagalog":    "tl",
	"tamil":      "ta",
	"telugu":     "te",
	"thai":       "th",
	"turkish":    "tr",
	"ukrainian":  "uk",
	"urdu":       "ur",
	"vietnamese": "vi",
}

func normalizeLanguageCode(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if i := strings.IndexByte(code, '-'); i > 0 {
		code = code[:i]
	}
	switch code {
	case "cn":
		return "zh"
	case "nb", "nn":
		return "no"
	case "iw":
		return "he"
	}
	return code
}

func languageCode(name string) string {
	return languageAliases[strings.ToLower(strings.TrimSpace(name))]
}

// Fetch resolves media to signed proxy URLs. Provider subtitles are
// intentionally ignored (subtitles always empty).
func (p *Provider) Fetch(ctx context.Context, media provider.Media) (*provider.Result, error) {
	if !media.Valid() {
		return nil, errors.New("vidrock: invalid media")
	}

	apiURL := p.apiURL(media)
	body, status, err := p.get(ctx, apiURL)
	if err != nil {
		return nil, fmt.Errorf("vidrock: API request failed: %w", err)
	}
	if status == http.StatusNotFound {
		return nil, provider.ErrNoSources
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("vidrock: API returned HTTP %d", status)
	}

	var payload map[string]apiSource
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("vidrock: decode API response: %w", err)
	}

	names := make([]string, 0, len(payload))
	for name := range payload {
		names = append(names, name)
	}
	sort.Strings(names)

	headers := map[string]string{"Origin": p.baseURL}
	candidates := make([]candidate, 0, len(payload))
	seenURL := make(map[string]struct{}, len(payload))
	for _, name := range names {
		entry := payload[name]
		rawURL := strings.TrimSpace(entry.URL)
		if rawURL == "" {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(entry.Type))
		if typ != "hls" && typ != "mp4" {
			continue
		}
		plain, err := decryptSourceURL(rawURL)
		if err != nil {
			continue
		}
		u, err := httpx.ValidateURL(plain)
		if err != nil {
			continue
		}
		if _, dup := seenURL[u.String()]; dup {
			continue
		}
		seenURL[u.String()] = struct{}{}
		candidates = append(candidates, candidate{
			name:     name,
			rawURL:   u.String(),
			typ:      typ,
			language: strings.TrimSpace(entry.Language),
		})
	}
	if len(candidates) == 0 {
		return nil, provider.ErrNoSources
	}

	// Prefer sources matching TMDB's original_language so the default source
	// uses the original audio instead of whichever server sorts first.
	if wanted := normalizeLanguageCode(media.Language); wanted != "" {
		sort.SliceStable(candidates, func(i, j int) bool {
			return languageCode(candidates[i].language) == wanted &&
				languageCode(candidates[j].language) != wanted
		})
	}

	sources := make([]provider.Source, 0, len(candidates))
	for _, c := range candidates {
		var link string
		var err error
		switch c.typ {
		case "hls":
			link, err = p.linker.PlaylistURL(c.rawURL, headers)
		case "mp4":
			link, err = p.linker.StreamURL(c.rawURL, headers)
		}
		if err != nil {
			continue
		}
		// Vidrock tidak mengembalikan kualitas per sumber; label memakai nama
		// server dan bahasa agar pilihan bahasa jelas di dropdown.
		quality := c.name
		if c.language != "" {
			quality = c.name + " · " + c.language
		}
		sources = append(sources, provider.Source{
			URL:      link,
			Type:     c.typ,
			Quality:  quality,
			Language: c.language,
			Proxied:  true,
		})
	}
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}

	return &provider.Result{
		Provider:  p.Name(),
		Type:      media.Type,
		TMDBID:    media.TMDBID,
		Season:    media.Season,
		Episode:   media.Episode,
		Sources:   sources,
		Subtitles: make([]provider.Subtitle, 0),
		Embed: &provider.Embed{
			Type: "iframe",
			URL:  p.embedURL(media),
		},
	}, nil
}

func (p *Provider) apiURL(media provider.Media) string {
	if media.IsTV() {
		return fmt.Sprintf("%s/api/tv/%d/%d/%d", p.baseURL, media.TMDBID, media.Season, media.Episode)
	}
	return fmt.Sprintf("%s/api/movie/%d", p.baseURL, media.TMDBID)
}

func (p *Provider) embedURL(media provider.Media) string {
	if media.IsTV() {
		return fmt.Sprintf("%s/embed/tv/%d/%d/%d", p.baseURL, media.TMDBID, media.Season, media.Episode)
	}
	return fmt.Sprintf("%s/embed/movie/%d", p.baseURL, media.TMDBID)
}

// decryptSourceURL decrypts one base64url AES-256-GCM source URL. The first
// 12 bytes are the nonce and the remaining bytes are ciphertext + GCM tag.
func decryptSourceURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("vidrock: empty encrypted url")
	}
	enc, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(raw, "="))
	if err != nil {
		return "", fmt.Errorf("vidrock: decode encrypted url: %w", err)
	}
	if len(enc) < 12+16 {
		return "", errors.New("vidrock: encrypted url too short")
	}
	block, err := aes.NewCipher(sourceKey)
	if err != nil {
		return "", fmt.Errorf("vidrock: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("vidrock: gcm: %w", err)
	}
	plain, err := gcm.Open(nil, enc[:12], enc[12:], nil)
	if err != nil {
		return "", fmt.Errorf("vidrock: decrypt url: %w", err)
	}
	return string(plain), nil
}

func (p *Provider) get(ctx context.Context, rawURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", httpx.DefaultUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", p.baseURL)
	req.Header.Set("Referer", p.baseURL+"/")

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
		return nil, resp.StatusCode, errors.New("vidrock: API response too large")
	}
	return body, resp.StatusCode, nil
}

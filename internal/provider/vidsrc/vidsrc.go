// Package vidsrc resolves TMDB movies and TV episodes using vidsrc2.ru's
// browser-free HTTP flow. It follows the embed page to the inner player, calls
// the stream API, decrypts the stream list with the provider's small WASM
// decryptor, and mints a per-host playback token for the returned HLS sources.
package vidsrc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/tetratelabs/wazero"

	"github.com/denis156/scraper-difilm/internal/httpx"
	"github.com/denis156/scraper-difilm/internal/provider"
)

const (
	defaultBaseURL = "https://vidsrc2.ru"

	maxHTMLBytes  = 1 << 20
	maxAPIBytes   = 2 << 20
	maxWasmBytes  = 1 << 20
	maxTokenBytes = 16 << 10
)

var dataAPIRE = regexp.MustCompile(`data-api=["']([^"']+)["']`)

// Config configures a Vidsrc provider.
type Config struct {
	BaseURL string
	Client  *http.Client
	Linker  provider.Linker
}

// Provider implements provider.Provider for vidsrc2.ru.
type Provider struct {
	baseURL string
	client  *http.Client
	linker  provider.Linker
}

// New validates cfg and returns a Vidsrc provider.
func New(cfg Config) (*Provider, error) {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = defaultBaseURL
	}
	u, err := httpx.ValidateURL(base)
	if err != nil {
		return nil, fmt.Errorf("vidsrc: invalid base URL: %w", err)
	}
	if u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("vidsrc: base URL must be an origin without path or query")
	}
	if cfg.Client == nil {
		return nil, errors.New("vidsrc: HTTP client is required")
	}
	if cfg.Linker == nil {
		return nil, errors.New("vidsrc: linker is required")
	}
	return &Provider{
		baseURL: strings.TrimRight(base, "/"),
		client:  cfg.Client,
		linker:  cfg.Linker,
	}, nil
}

// Name returns the provider identifier used in responses and cache keys.
func (p *Provider) Name() string { return "vidsrc" }

type embedCFG struct {
	MetaAPI   string `json:"metaApi"`
	PlayerURL string `json:"playerUrl"`
}

type playerConfig struct {
	API        string `json:"api"`
	MetaAPI    string `json:"metaApi"`
	StreamBase string `json:"streamBase"`
	APIToken   string `json:"apiToken"`
	MediaType  string `json:"mediaType"`
	Season     int    `json:"season"`
	Episode    int    `json:"episode"`
}

type streamAPIResponse struct {
	StatusCode json.RawMessage `json:"status_code"`
	Error      string          `json:"error"`
	Data       *struct {
		StreamURLs string `json:"stream_urls"`
		StreamHost string `json:"stream_urls_api_host"`
	} `json:"data"`
	GenToken string `json:"gen_token"`
	VS       struct {
		W       int    `json:"w"`
		WasmURL string `json:"wasm_url"`
	} `json:"vs"`
}

// Fetch resolves media to signed HLS proxy URLs. Provider subtitles are
// intentionally ignored (subtitles always empty).
func (p *Provider) Fetch(ctx context.Context, media provider.Media) (*provider.Result, error) {
	if !media.Valid() {
		return nil, errors.New("vidsrc: invalid media")
	}

	embedURL := p.embedURL(media)
	innerURL, err := p.resolveInnerURL(ctx, embedURL)
	if err != nil {
		return nil, err
	}
	playerURL, cfg, err := p.resolvePlayer(ctx, innerURL, embedURL)
	if err != nil {
		return nil, err
	}
	streams, genToken, err := p.resolveStreams(ctx, playerURL, innerURL, cfg)
	if err != nil {
		return nil, err
	}
	if genToken == "" {
		genToken = cfg.apiToken
	}

	sources := make([]provider.Source, 0, len(streams))
	hostTokens := make(map[string]string)
	for _, raw := range streams {
		u, err := httpx.ValidateURL(raw)
		if err != nil {
			continue
		}
		origin := u.Scheme + "://" + u.Host
		token, ok := hostTokens[origin]
		if !ok {
			token, err = p.fetchHostToken(ctx, origin, genToken)
			if err != nil || token == "" {
				hostTokens[origin] = ""
				continue
			}
			hostTokens[origin] = token
		}
		if token == "" {
			continue
		}
		q := u.Query()
		q.Set("token", token)
		u.RawQuery = q.Encode()
		link, err := p.linker.PlaylistURL(u.String(), nil)
		if err != nil {
			continue
		}
		sources = append(sources, provider.Source{
			URL:     link,
			Type:    "hls",
			Quality: "auto",
			Proxied: true,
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
			URL:  embedURL,
		},
	}, nil
}

func (p *Provider) embedURL(media provider.Media) string {
	if media.IsTV() {
		return fmt.Sprintf("%s/embed/tv/%d/%d/%d", p.baseURL, media.TMDBID, media.Season, media.Episode)
	}
	return fmt.Sprintf("%s/embed/movie/%d", p.baseURL, media.TMDBID)
}

// resolveInnerURL fetches the embed wrapper, discovers its vs_src.php endpoint,
// calls it, and returns the inner landing URL.
func (p *Provider) resolveInnerURL(ctx context.Context, embedURL string) (string, error) {
	body, status, err := p.get(ctx, embedURL, map[string]string{
		"Accept":  "text/html,application/xhtml+xml",
		"Referer": p.baseURL + "/",
	}, maxHTMLBytes)
	if err != nil {
		return "", fmt.Errorf("vidsrc: embed request failed: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("vidsrc: embed returned HTTP %d", status)
	}
	m := dataAPIRE.FindSubmatch(body)
	if len(m) != 2 {
		return "", errors.New("vidsrc: embed player endpoint not found")
	}
	base, _ := url.Parse(p.baseURL + "/")
	ref, err := url.Parse(html.UnescapeString(string(m[1])))
	if err != nil {
		return "", fmt.Errorf("vidsrc: invalid embed endpoint: %w", err)
	}
	endpoint := base.ResolveReference(ref)
	if _, err := httpx.ValidateURL(endpoint.String()); err != nil {
		return "", fmt.Errorf("vidsrc: invalid embed endpoint: %w", err)
	}

	body, status, err = p.get(ctx, endpoint.String(), map[string]string{
		"Accept":  "application/json",
		"Referer": embedURL,
		"Origin":  p.baseURL,
	}, maxAPIBytes)
	if err != nil {
		return "", fmt.Errorf("vidsrc: embed API request failed: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("vidsrc: embed API returned HTTP %d", status)
	}
	var payload struct {
		Src string `json:"src"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("vidsrc: decode embed API response: %w", err)
	}
	if _, err := httpx.ValidateURL(payload.Src); err != nil {
		return "", fmt.Errorf("vidsrc: invalid inner URL: %w", err)
	}
	return payload.Src, nil
}

// resolvePlayer loads the inner landing page and its gate-bound player page to
// obtain the stream API endpoint and single-use API token.
func (p *Provider) resolvePlayer(ctx context.Context, innerURL, embedURL string) (string, *resolvedPlayer, error) {
	body, status, err := p.get(ctx, innerURL, map[string]string{
		"Accept":  "text/html,application/xhtml+xml",
		"Referer": embedURL,
	}, maxHTMLBytes)
	if err != nil {
		return "", nil, fmt.Errorf("vidsrc: inner page request failed: %w", err)
	}
	if status != http.StatusOK {
		return "", nil, fmt.Errorf("vidsrc: inner page returned HTTP %d", status)
	}
	rawCfg, ok := extractWindowJSON(body, "CFG")
	if !ok {
		return "", nil, errors.New("vidsrc: inner player config not found")
	}
	var cfg embedCFG
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return "", nil, fmt.Errorf("vidsrc: decode inner config: %w", err)
	}
	innerParsed, err := url.Parse(innerURL)
	if err != nil {
		return "", nil, err
	}
	playerRef, err := url.Parse(strings.TrimSpace(cfg.PlayerURL))
	if err != nil {
		return "", nil, fmt.Errorf("vidsrc: invalid player URL: %w", err)
	}
	playerURL := innerParsed.ResolveReference(playerRef).String()
	if _, err := httpx.ValidateURL(playerURL); err != nil {
		return "", nil, fmt.Errorf("vidsrc: invalid player URL: %w", err)
	}
	resolved, err := p.fetchPlayerConfig(ctx, playerURL, innerURL)
	if err != nil {
		return "", nil, err
	}
	return playerURL, resolved, nil
}

type resolvedPlayer struct {
	streamAPIURL string
	apiToken     string
	pageOrigin   string
}

func (p *Provider) fetchPlayerConfig(ctx context.Context, playerURL, innerURL string) (*resolvedPlayer, error) {
	body, status, err := p.get(ctx, playerURL, map[string]string{
		"Accept":  "text/html,application/xhtml+xml",
		"Referer": innerURL,
	}, maxHTMLBytes)
	if err != nil {
		return nil, fmt.Errorf("vidsrc: player page request failed: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("vidsrc: player page returned HTTP %d", status)
	}
	rawCfg, ok := extractWindowJSON(body, "CONFIG")
	if !ok {
		return nil, errors.New("vidsrc: player config not found")
	}
	var cfg playerConfig
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return nil, fmt.Errorf("vidsrc: decode player config: %w", err)
	}
	apiURL := strings.TrimSpace(cfg.API)
	if apiURL == "" {
		apiURL = strings.TrimSpace(cfg.MetaAPI)
	}
	if apiURL == "" {
		apiURL = strings.TrimSpace(cfg.StreamBase)
	}
	if apiURL == "" {
		return nil, errors.New("vidsrc: stream API URL missing")
	}
	parsedAPI, err := url.Parse(apiURL)
	if err != nil {
		return nil, fmt.Errorf("vidsrc: invalid stream API URL: %w", err)
	}
	playerParsed, err := url.Parse(playerURL)
	if err != nil {
		return nil, err
	}
	parsedAPI = playerParsed.ResolveReference(parsedAPI)
	if _, err := httpx.ValidateURL(parsedAPI.String()); err != nil {
		return nil, fmt.Errorf("vidsrc: invalid stream API URL: %w", err)
	}
	q := parsedAPI.Query()
	if q.Get("stream_urls") == "" {
		q.Set("stream_urls", "")
	}
	parsedAPI.RawQuery = q.Encode()
	if strings.TrimSpace(cfg.APIToken) == "" {
		return nil, errors.New("vidsrc: stream API token missing")
	}
	return &resolvedPlayer{
		streamAPIURL: parsedAPI.String(),
		apiToken:     cfg.APIToken,
		pageOrigin:   playerParsed.Scheme + "://" + playerParsed.Host,
	}, nil
}

// resolveStreams calls the stream API (with one token refresh retry on 403),
// decrypts the stream list with the served WASM decryptor, and returns the
// plaintext stream URLs plus the response's gen_token.
func (p *Provider) resolveStreams(ctx context.Context, playerURL, innerURL string, cfg *resolvedPlayer) ([]string, string, error) {
	var response streamAPIResponse
	cur := *cfg
	for attempt := 1; attempt <= 2; attempt++ {
		apiURL, err := withAPIToken(cur.streamAPIURL, cur.apiToken)
		if err != nil {
			return nil, "", err
		}
		body, status, err := p.get(ctx, apiURL, map[string]string{
			"Accept":  "application/json",
			"Referer": cur.pageOrigin + "/",
			"Origin":  cur.pageOrigin,
		}, maxAPIBytes)
		if err != nil {
			return nil, "", fmt.Errorf("vidsrc: stream API request failed: %w", err)
		}
		if status != http.StatusOK {
			return nil, "", fmt.Errorf("vidsrc: stream API returned HTTP %d", status)
		}
		response = streamAPIResponse{}
		if err := json.Unmarshal(body, &response); err != nil {
			return nil, "", fmt.Errorf("vidsrc: decode stream API response: %w", err)
		}
		if isStatusOK(response.StatusCode) {
			break
		}
		code := statusCodeString(response.StatusCode)
		if attempt == 1 && code == "403" && strings.Contains(strings.ToLower(response.Error), "api token") {
			fresh, err := p.fetchPlayerConfig(ctx, playerURL, innerURL)
			if err != nil {
				return nil, "", err
			}
			cur = *fresh
			continue
		}
		if code == "404" {
			return nil, "", provider.ErrNoSources
		}
		return nil, "", fmt.Errorf("vidsrc: stream API status %s: %s", code, strings.TrimSpace(response.Error))
	}

	if response.Data == nil || strings.TrimSpace(response.Data.StreamURLs) == "" {
		return nil, "", provider.ErrNoSources
	}
	if strings.TrimSpace(response.VS.WasmURL) == "" {
		return nil, "", errors.New("vidsrc: wasm decryptor URL missing")
	}
	wasmURL := response.VS.WasmURL
	if _, err := httpx.ValidateURL(wasmURL); err != nil {
		return nil, "", fmt.Errorf("vidsrc: invalid wasm URL: %w", err)
	}
	wasmBytes, status, err := p.get(ctx, wasmURL, map[string]string{
		"Accept": "*/*",
	}, maxWasmBytes)
	if err != nil {
		return nil, "", fmt.Errorf("vidsrc: wasm request failed: %w", err)
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("vidsrc: wasm returned HTTP %d", status)
	}
	ciphertext, err := decodeStreamURLs(response.Data.StreamURLs)
	if err != nil {
		return nil, "", err
	}
	plain, err := decryptFn(ctx, wasmBytes, ciphertext)
	if err != nil {
		return nil, "", err
	}
	streams := make([]string, 0, 4)
	for _, line := range strings.Split(string(plain), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, err := httpx.ValidateURL(line); err != nil {
			continue
		}
		streams = append(streams, line)
	}
	if len(streams) == 0 {
		return nil, "", provider.ErrNoSources
	}
	return streams, response.GenToken, nil
}

func (p *Provider) fetchHostToken(ctx context.Context, origin, genToken string) (string, error) {
	if strings.TrimSpace(genToken) == "" {
		return "", errors.New("vidsrc: generate token missing")
	}
	u, err := url.Parse(origin + "/generate.php")
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("api_token", genToken)
	u.RawQuery = q.Encode()
	body, status, err := p.get(ctx, u.String(), map[string]string{
		"Accept": "*/*",
	}, maxTokenBytes)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("vidsrc: generate.php returned HTTP %d", status)
	}
	return parseTokenText(string(body)), nil
}

// extractWindowJSON returns the balanced JSON object assigned by
// `window.<name> = {...}` in an HTML page. A regex cannot be used because the
// object contains nested objects and strings with braces.
func extractWindowJSON(body []byte, name string) ([]byte, bool) {
	needle := []byte("window." + name)
	idx := bytes.Index(body, needle)
	if idx < 0 {
		return nil, false
	}
	rest := body[idx+len(needle):]
	eq := bytes.IndexByte(rest, '=')
	if eq < 0 {
		return nil, false
	}
	rest = rest[eq+1:]
	start := bytes.IndexByte(rest, '{')
	if start < 0 {
		return nil, false
	}
	obj := rest[start:]
	depth := 0
	inString := false
	escaped := false
	for i, b := range obj {
		if inString {
			switch {
			case escaped:
				escaped = false
			case b == '\\':
				escaped = true
			case b == '"':
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return obj[:i+1], true
			}
		}
	}
	return nil, false
}

func parseTokenText(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	if t[0] == '"' || t[0] == '{' || t[0] == '[' {
		var v any
		if err := json.Unmarshal([]byte(t), &v); err == nil {
			switch x := v.(type) {
			case string:
				if s := strings.TrimSpace(x); s != "" {
					return s
				}
			case map[string]any:
				for _, key := range []string{"token", "data", "string", "result"} {
					if s, ok := x[key].(string); ok && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
			}
		}
	}
	return t
}

func withAPIToken(rawURL, token string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("api_token", token)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func isStatusOK(raw json.RawMessage) bool {
	return statusCodeString(raw) == "200"
}

func statusCodeString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if unquoted, err := strconv.Unquote(s); err == nil {
			return unquoted
		}
	}
	return s
}

func decodeStreamURLs(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("vidsrc: empty stream_urls")
	}
	enc, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		enc, err = base64.RawStdEncoding.DecodeString(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("vidsrc: decode stream_urls: %w", err)
	}
	if len(enc) <= 12 {
		return nil, errors.New("vidsrc: encrypted stream_urls too short")
	}
	return enc, nil
}

// decryptFn is a test seam for the per-response WASM decryptor.
var decryptFn = decryptWasm

func decryptWasm(ctx context.Context, wasmBytes, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) <= 12 {
		return nil, errors.New("vidsrc: encrypted stream_urls too short")
	}
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(ctx) }()
	mod, err := rt.InstantiateWithConfig(ctx, wasmBytes, wazero.NewModuleConfig().WithName("vidsrc"))
	if err != nil {
		return nil, fmt.Errorf("vidsrc: instantiate wasm decryptor: %w", err)
	}
	mem := mod.Memory()
	if mem == nil {
		return nil, errors.New("vidsrc: wasm decryptor has no memory export")
	}
	alloc := mod.ExportedFunction("alloc")
	decrypt := mod.ExportedFunction("decrypt")
	if alloc == nil || decrypt == nil {
		return nil, errors.New("vidsrc: wasm decryptor missing exports")
	}
	results, err := alloc.Call(ctx, uint64(len(ciphertext)))
	if err != nil || len(results) != 1 {
		return nil, fmt.Errorf("vidsrc: wasm alloc failed: %w", err)
	}
	ptr := uint32(results[0])
	if !mem.Write(ptr, ciphertext) {
		return nil, errors.New("vidsrc: wasm memory write failed")
	}
	results, err = decrypt.Call(ctx, uint64(ptr), uint64(len(ciphertext)))
	if err != nil || len(results) != 1 {
		return nil, fmt.Errorf("vidsrc: wasm decrypt failed: %w", err)
	}
	n := uint32(results[0])
	if n == 0 || n > uint32(len(ciphertext)) {
		return nil, errors.New("vidsrc: wasm decrypt returned invalid length")
	}
	plain, ok := mem.Read(ptr+12, n)
	if !ok {
		return nil, errors.New("vidsrc: wasm memory read failed")
	}
	return append([]byte(nil), plain...), nil
}

func (p *Provider) get(ctx context.Context, rawURL string, headers map[string]string, maxBytes int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", httpx.DefaultUserAgent)
	for name, value := range headers {
		if value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(body)) > maxBytes {
		return nil, resp.StatusCode, errors.New("vidsrc: response too large")
	}
	return body, resp.StatusCode, nil
}

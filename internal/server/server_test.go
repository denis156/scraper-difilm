package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denis156/scraper-difilm/internal/config"
	"github.com/denis156/scraper-difilm/internal/provider"
	"github.com/denis156/scraper-difilm/internal/stream"
)

const testAPIKey = "test-api-key-0123456789"

type fakeProvider struct {
	name  string
	calls atomic.Int32
	fetch func(ctx context.Context, media provider.Media) (*provider.Result, error)
}

func (f *fakeProvider) Name() string {
	if f.name == "" {
		return "fake"
	}
	return f.name
}

func (f *fakeProvider) Fetch(ctx context.Context, media provider.Media) (*provider.Result, error) {
	f.calls.Add(1)
	return f.fetch(ctx, media)
}

func newTestServer(t *testing.T, fp *fakeProvider, client *http.Client, origins ...string) *Server {
	t.Helper()
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	cfg := config.Config{
		Addr:            ":0",
		APIKey:          testAPIKey,
		SigningKey:      []byte("test-signing-key-0123456789"),
		AllowedOrigins:  origins,
		CacheTTL:        time.Minute,
		ProviderTimeout: time.Second,
		StreamURLTTL:    time.Hour,
	}
	signer := stream.NewSigner(cfg.SigningKey)
	linker := stream.NewLinker(signer, cfg.PublicBaseURL, cfg.StreamURLTTL)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg, []provider.Provider{fp}, fp.Name(), signer, linker, client, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func emptyResult(media provider.Media) *provider.Result {
	return &provider.Result{
		Provider:  "fake",
		Type:      media.Type,
		TMDBID:    media.TMDBID,
		Season:    media.Season,
		Episode:   media.Episode,
		SourceID:  "test",
		Sources:   []provider.Source{},
		Subtitles: []provider.Subtitle{},
		Embed:     &provider.Embed{Type: "iframe", URL: "https://embed.test/x"},
	}
}

func decodeError(t *testing.T, body []byte) string {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error body %q: %v", string(body), err)
	}
	return env.Error.Code
}

func TestHealth(t *testing.T) {
	s := newTestServer(t, &fakeProvider{fetch: func(context.Context, provider.Media) (*provider.Result, error) {
		t.Fatal("provider must not be called for health")
		return nil, nil
	}}, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["status"] != "ok" {
		t.Fatalf("body = %q (%v)", rec.Body.String(), err)
	}
}

func TestAuthValidationAndCache(t *testing.T) {
	var gotMedia []provider.Media
	fp := &fakeProvider{fetch: func(ctx context.Context, media provider.Media) (*provider.Result, error) {
		gotMedia = append(gotMedia, media)
		return emptyResult(media), nil
	}}
	s := newTestServer(t, fp, nil)
	h := s.Handler()

	do := func(method, path, headerName, headerValue string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if headerName != "" {
			req.Header.Set(headerName, headerValue)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := do(http.MethodGet, "/api/v1/movie/155", "", "")
	if rec.Code != http.StatusUnauthorized || decodeError(t, rec.Body.Bytes()) != "unauthorized" {
		t.Fatalf("missing key = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/movie/155", "Authorization", "Bearer wrong-key-0123456789")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key = %d", rec.Code)
	}
	if fp.calls.Load() != 0 {
		t.Fatalf("provider called %d times on rejected auth", fp.calls.Load())
	}

	rec = do(http.MethodGet, "/api/v1/movie/155", "X-API-Key", testAPIKey)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("first movie = %d X-Cache=%q body=%s", rec.Code, rec.Header().Get("X-Cache"), rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}

	// Same request using Authorization: Bearer should hit the cache.
	rec = do(http.MethodGet, "/api/v1/movie/155", "Authorization", "Bearer "+testAPIKey)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("cached movie = %d X-Cache=%q", rec.Code, rec.Header().Get("X-Cache"))
	}
	if fp.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1", fp.calls.Load())
	}

	rec = do(http.MethodGet, "/api/v1/tv/1396/seasons/1/episodes/2", "X-API-Key", testAPIKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("tv = %d %s", rec.Code, rec.Body.String())
	}
	if fp.calls.Load() != 2 || len(gotMedia) != 2 {
		t.Fatalf("provider calls = %d, media = %+v", fp.calls.Load(), gotMedia)
	}
	if gotMedia[0].Type != "movie" || gotMedia[0].TMDBID != 155 {
		t.Errorf("movie media = %+v", gotMedia[0])
	}
	if gotMedia[1] != (provider.Media{Type: "tv", TMDBID: 1396, Season: 1, Episode: 2}) {
		t.Errorf("tv media = %+v", gotMedia[1])
	}

	// Optional original language param is validated and passed to the provider.
	rec = do(http.MethodGet, "/api/v1/movie/155?lang=ja", "X-API-Key", testAPIKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("lang movie = %d %s", rec.Code, rec.Body.String())
	}
	if fp.calls.Load() != 3 || len(gotMedia) != 3 || gotMedia[2].Language != "ja" {
		t.Fatalf("lang media = %+v calls=%d", gotMedia, fp.calls.Load())
	}
	rec = do(http.MethodGet, "/api/v1/movie/155?lang=ja", "X-API-Key", testAPIKey)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != "HIT" || fp.calls.Load() != 3 {
		t.Fatalf("cached lang movie = %d X-Cache=%q calls=%d", rec.Code, rec.Header().Get("X-Cache"), fp.calls.Load())
	}
	rec = do(http.MethodGet, "/api/v1/movie/155?lang=INVALID!", "X-API-Key", testAPIKey)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("invalid lang should fall back to no-lang cache: %d X-Cache=%q", rec.Code, rec.Header().Get("X-Cache"))
	}
	if len(gotMedia) != 3 {
		t.Fatalf("invalid lang triggered provider calls: %+v", gotMedia)
	}

	validation := []struct {
		path string
		code string
	}{
		{"/api/v1/movie/abc", "invalid_id"},
		{"/api/v1/movie/0", "invalid_id"},
		{"/api/v1/tv/1396/seasons/-1/episodes/1", "invalid_season"},
		{"/api/v1/tv/1396/seasons/1/episodes/x", "invalid_episode"},
	}
	for _, tc := range validation {
		rec := do(http.MethodGet, tc.path, "X-API-Key", testAPIKey)
		if rec.Code != http.StatusBadRequest || decodeError(t, rec.Body.Bytes()) != tc.code {
			t.Errorf("%s = %d %s, want 400 %s", tc.path, rec.Code, rec.Body.String(), tc.code)
		}
	}
	if fp.calls.Load() != 3 {
		t.Errorf("validation triggered provider calls: %d", fp.calls.Load())
	}

	// TMDB Specials memakai season 0.
	rec = do(http.MethodGet, "/api/v1/tv/1396/seasons/0/episodes/1", "X-API-Key", testAPIKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("season 0 = %d %s", rec.Code, rec.Body.String())
	}
	if fp.calls.Load() != 4 || len(gotMedia) != 4 || gotMedia[3].Season != 0 || gotMedia[3].Episode != 1 {
		t.Fatalf("season 0 media = %+v calls=%d", gotMedia, fp.calls.Load())
	}
}

func TestProviderErrorMapping(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		status   int
		code     string
		wantCall int32
	}{
		{"no sources", provider.ErrNoSources, http.StatusNotFound, "no_sources", 2},
		{"generic failure", errors.New("upstream exploded"), http.StatusBadGateway, "provider_error", 2},
		{"timeout", context.DeadlineExceeded, http.StatusGatewayTimeout, "provider_timeout", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := &fakeProvider{fetch: func(context.Context, provider.Media) (*provider.Result, error) {
				return nil, tc.err
			}}
			s := newTestServer(t, fp, nil)
			for i := 0; i < 2; i++ {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/movie/155", nil)
				req.Header.Set("X-API-Key", testAPIKey)
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				if rec.Code != tc.status || decodeError(t, rec.Body.Bytes()) != tc.code {
					t.Fatalf("attempt %d = %d %s, want %d %s", i, rec.Code, rec.Body.String(), tc.status, tc.code)
				}
				if strings.Contains(rec.Body.String(), "upstream exploded") {
					t.Fatal("internal error text leaked to client")
				}
			}
			if fp.calls.Load() != tc.wantCall {
				t.Errorf("provider calls = %d, want %d (errors must not be cached)", fp.calls.Load(), tc.wantCall)
			}
		})
	}
}

func TestProviderSelection(t *testing.T) {
	primary := &fakeProvider{name: "primary", fetch: func(ctx context.Context, media provider.Media) (*provider.Result, error) {
		res := emptyResult(media)
		res.Provider = "primary"
		return res, nil
	}}
	secondary := &fakeProvider{name: "secondary", fetch: func(ctx context.Context, media provider.Media) (*provider.Result, error) {
		res := emptyResult(media)
		res.Provider = "secondary"
		return res, nil
	}}
	cfg := config.Config{
		APIKey:          testAPIKey,
		SigningKey:      []byte("test-signing-key-0123456789"),
		CacheTTL:        time.Minute,
		ProviderTimeout: time.Second,
		StreamURLTTL:    time.Hour,
	}
	signer := stream.NewSigner(cfg.SigningKey)
	linker := stream.NewLinker(signer, "", cfg.StreamURLTTL)
	s, err := New(cfg, []provider.Provider{primary, secondary}, "primary", signer, linker, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := s.Handler()

	get := func(path string) (*httptest.ResponseRecorder, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-API-Key", testAPIKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var body struct {
			Provider string `json:"provider"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec, body.Provider
	}

	rec, providerName := get("/api/v1/movie/155")
	if rec.Code != http.StatusOK || providerName != "primary" {
		t.Fatalf("default = %d provider=%q body=%s", rec.Code, providerName, rec.Body.String())
	}
	rec, providerName = get("/api/v1/movie/155?provider=secondary")
	if rec.Code != http.StatusOK || providerName != "secondary" {
		t.Fatalf("secondary = %d provider=%q body=%s", rec.Code, providerName, rec.Body.String())
	}
	// Each provider has its own cache entry.
	rec, providerName = get("/api/v1/movie/155")
	if rec.Code != http.StatusOK || providerName != "primary" || rec.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("primary cached = %d provider=%q X-Cache=%q", rec.Code, providerName, rec.Header().Get("X-Cache"))
	}
	rec, providerName = get("/api/v1/movie/155?provider=secondary")
	if rec.Code != http.StatusOK || providerName != "secondary" || rec.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("secondary cached = %d provider=%q X-Cache=%q", rec.Code, providerName, rec.Header().Get("X-Cache"))
	}

	rec, _ = get("/api/v1/movie/155?provider=unknown")
	if rec.Code != http.StatusBadRequest || decodeError(t, rec.Body.Bytes()) != "invalid_provider" {
		t.Fatalf("unknown provider = %d %s", rec.Code, rec.Body.String())
	}
	if primary.calls.Load() != 1 || secondary.calls.Load() != 1 {
		t.Fatalf("calls = primary %d secondary %d, want 1 each", primary.calls.Load(), secondary.calls.Load())
	}
}

func TestCORS(t *testing.T) {
	fp := &fakeProvider{fetch: func(ctx context.Context, m provider.Media) (*provider.Result, error) {
		return emptyResult(m), nil
	}}
	s := newTestServer(t, fp, nil, "https://difilm.test")
	h := s.Handler()

	req := httptest.NewRequest(http.MethodOptions, "/api/v1/movie/155", nil)
	req.Header.Set("Origin", "https://difilm.test")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://difilm.test" {
		t.Errorf("ACAO = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "X-API-Key") {
		t.Errorf("Allow-Headers = %q", rec.Header().Get("Access-Control-Allow-Headers"))
	}

	// 401 responses still carry CORS headers for allowed origins.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/movie/155", nil)
	req.Header.Set("Origin", "https://difilm.test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("Access-Control-Allow-Origin") != "https://difilm.test" {
		t.Errorf("allowed-origin 401 = %d ACAO=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	// Disallowed origins receive no CORS headers.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/movie/155", nil)
	req.Header.Set("Origin", "https://evil.test")
	req.Header.Set("X-API-Key", testAPIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("disallowed-origin = %d ACAO=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestEndToEndSignedStreamAndSubtitle(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video.mp4":
			if r.Header.Get("Referer") != "https://filmboom.top/" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = io.WriteString(w, "VIDEO-BYTES")
		case "/sub.srt":
			_, _ = io.WriteString(w, "1\r\n00:00:01,000 --> 00:00:02,000\r\nHello\r\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := config.Config{
		APIKey:          testAPIKey,
		SigningKey:      []byte("test-signing-key-0123456789"),
		CacheTTL:        time.Minute,
		ProviderTimeout: time.Second,
		StreamURLTTL:    time.Hour,
	}
	signer := stream.NewSigner(cfg.SigningKey)
	linker := stream.NewLinker(signer, "", cfg.StreamURLTTL)
	fp := &fakeProvider{fetch: func(ctx context.Context, m provider.Media) (*provider.Result, error) {
		streamURL, err := linker.StreamURL(upstream.URL+"/video.mp4", map[string]string{"referer": "https://filmboom.top/"})
		if err != nil {
			return nil, err
		}
		subURL, err := linker.SubtitleURL(upstream.URL + "/sub.srt")
		if err != nil {
			return nil, err
		}
		res := emptyResult(m)
		res.Sources = []provider.Source{{URL: streamURL, Type: "mp4", Quality: "1080p", Proxied: true}}
		res.Subtitles = []provider.Subtitle{{Language: "English", Label: "English", Format: "vtt", URL: subURL}}
		return res, nil
	}}
	s, err := New(cfg, []provider.Provider{fp}, fp.Name(), signer, linker, upstream.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := s.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/movie/155", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("api status = %d %s", rec.Code, rec.Body.String())
	}
	var api struct {
		Sources   []provider.Source   `json:"sources"`
		Subtitles []provider.Subtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &api); err != nil {
		t.Fatalf("decode api: %v", err)
	}
	if len(api.Sources) != 1 || !strings.HasPrefix(api.Sources[0].URL, "/stream/") || !api.Sources[0].Proxied {
		t.Fatalf("sources = %+v", api.Sources)
	}
	if len(api.Subtitles) != 1 || !strings.HasPrefix(api.Subtitles[0].URL, "/subtitle/") || api.Subtitles[0].Format != "vtt" {
		t.Fatalf("subtitles = %+v", api.Subtitles)
	}

	// The signed URLs work without an API key (video tags cannot send headers).
	req = httptest.NewRequest(http.MethodGet, api.Sources[0].URL, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "VIDEO-BYTES" {
		t.Fatalf("stream = %d %q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, api.Subtitles[0].URL, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subtitle = %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/vtt; charset=utf-8" {
		t.Errorf("subtitle Content-Type = %q", ct)
	}
	if !strings.HasPrefix(rec.Body.String(), "WEBVTT\n\n") || !strings.Contains(rec.Body.String(), "00:00:01.000 --> 00:00:02.000") {
		t.Errorf("subtitle body = %q", rec.Body.String())
	}
}

func TestNotFoundAndMethodNotAllowed(t *testing.T) {
	s := newTestServer(t, &fakeProvider{fetch: func(context.Context, provider.Media) (*provider.Result, error) {
		return nil, nil
	}}, nil)
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound || decodeError(t, rec.Body.Bytes()) != "not_found" {
		t.Fatalf("unknown route = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/movie/155", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST api = %d, want 405", rec.Code)
	}
}

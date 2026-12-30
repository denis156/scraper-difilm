package vidrock

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denis156/scraper-difilm/internal/provider"
	"github.com/denis156/scraper-difilm/internal/stream"
)

func encryptSourceURL(t *testing.T, plain string) string {
	t.Helper()
	block, err := aes.NewCipher(sourceKey)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := []byte("0123456789ab")
	sealed := gcm.Seal(nil, nonce, []byte(plain), nil)
	return base64.RawURLEncoding.EncodeToString(append(nonce, sealed...))
}

func newTestProvider(t *testing.T, handler http.HandlerFunc) (*Provider, *httptest.Server, *stream.Signer) {
	t.Helper()
	srv := httptest.NewServer(handler)
	signer := stream.NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	linker := stream.NewLinker(signer, "", time.Hour)
	p, err := New(Config{BaseURL: srv.URL, Client: srv.Client(), Linker: linker})
	if err != nil {
		srv.Close()
		t.Fatalf("New: %v", err)
	}
	return p, srv, signer
}

func TestDecryptSourceURL(t *testing.T) {
	plain := "https://media.test/hls/master.m3u8?token=abc"
	enc := encryptSourceURL(t, plain)
	got, err := decryptSourceURL(enc)
	if err != nil {
		t.Fatalf("decryptSourceURL: %v", err)
	}
	if got != plain {
		t.Fatalf("decrypted = %q, want %q", got, plain)
	}

	// Padded base64url is accepted too.
	if padded := enc + "="; strings.HasSuffix(enc, "=") {
		t.Fatal("test ciphertext unexpectedly padded")
	} else if got, err := decryptSourceURL(padded); err != nil || got != plain {
		t.Fatalf("padded decrypt = %q, %v", got, err)
	}

	for _, raw := range []string{"", "%%%", base64.RawURLEncoding.EncodeToString([]byte("short"))} {
		if _, err := decryptSourceURL(raw); err == nil {
			t.Errorf("decryptSourceURL(%q) succeeded, want error", raw)
		}
	}

	tampered := []byte(enc)
	if tampered[len(tampered)-1] == 'A' {
		tampered[len(tampered)-1] = 'B'
	} else {
		tampered[len(tampered)-1] = 'A'
	}
	if _, err := decryptSourceURL(string(tampered)); err == nil {
		t.Error("tampered ciphertext succeeded, want error")
	}
}

func TestFetchMovie(t *testing.T) {
	var apiOrigin, apiReferer, apiPath string
	var srvURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			apiOrigin = r.Header.Get("Origin")
			apiReferer = r.Header.Get("Referer")
			apiPath = r.URL.Path
		}
		if r.URL.Path != "/api/movie/550" {
			http.NotFound(w, r)
			return
		}
		enc := func(raw string) string { return encryptSourceURL(t, raw) }
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Zeta":  map[string]any{"url": enc(srvURL + "/hls/zeta.m3u8"), "type": "hls", "language": "English"},
			"Alpha": map[string]any{"url": enc(srvURL + "/hls/alpha.m3u8?x=1"), "type": "HLS"},
			"Movie": map[string]any{"url": enc(srvURL + "/files/movie.mp4"), "type": "mp4"},
			"Dup":   map[string]any{"url": enc(srvURL + "/hls/alpha.m3u8?x=1"), "type": "hls"},
			"Empty": map[string]any{"url": "", "type": "hls"},
			"Bad":   map[string]any{"url": "not-base64!", "type": "hls"},
			"Odd":   map[string]any{"url": enc("file:///etc/passwd"), "type": "hls"},
			"Dash":  map[string]any{"url": enc(srvURL + "/dash/manifest.mpd"), "type": "dash"},
		})
	})
	p, srv, signer := newTestProvider(t, handler)
	defer srv.Close()
	srvURL = srv.URL

	res, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 550})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if apiPath != "/api/movie/550" {
		t.Errorf("API path = %q", apiPath)
	}
	if apiOrigin != srv.URL || apiReferer != srv.URL+"/" {
		t.Errorf("API headers origin=%q referer=%q", apiOrigin, apiReferer)
	}
	if res.Provider != "vidrock" || res.Type != "movie" || res.TMDBID != 550 {
		t.Errorf("result = %+v", res)
	}
	if res.Embed == nil || res.Embed.URL != srv.URL+"/embed/movie/550" {
		t.Errorf("embed = %+v", res.Embed)
	}
	if len(res.Subtitles) != 0 {
		t.Errorf("subtitles = %+v, want empty", res.Subtitles)
	}
	if len(res.Sources) != 3 {
		t.Fatalf("sources = %+v, want 3", res.Sources)
	}
	// Sources are sorted by provider server name: Alpha (HLS), Movie (MP4), Zeta (HLS).
	// Duplicate URLs are deduplicated.
	want := []struct {
		typ      string
		quality  string
		urlPart  string
		playlist bool
	}{
		{"hls", "auto (Alpha)", "/hls/alpha.m3u8?x=1", true},
		{"mp4", "auto (Movie)", "/files/movie.mp4", false},
		{"hls", "auto (Zeta · English)", "/hls/zeta.m3u8", true},
	}
	for i, w := range want {
		src := res.Sources[i]
		if src.Type != w.typ || src.Quality != w.quality || !src.Proxied {
			t.Errorf("source[%d] = %+v", i, src)
		}
		if !strings.HasPrefix(src.URL, "/stream/") {
			t.Fatalf("source[%d] url = %q", i, src.URL)
		}
		claims, err := signer.Verify(strings.TrimPrefix(src.URL, "/stream/"), stream.KindStream)
		if err != nil {
			t.Fatalf("verify source token: %v", err)
		}
		if claims.Playlist != w.playlist || !strings.Contains(claims.URL, w.urlPart) {
			t.Errorf("claims[%d] = %+v", i, claims)
		}
		if claims.Headers["Origin"] != srv.URL {
			t.Errorf("claims[%d] Origin = %q", i, claims.Headers["Origin"])
		}
	}
}

func TestFetchPrefersOriginalLanguage(t *testing.T) {
	var srvURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/movie/129" {
			http.NotFound(w, r)
			return
		}
		enc := func(raw string) string { return encryptSourceURL(t, raw) }
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Astra": map[string]any{"url": enc(srvURL + "/hls/astra.m3u8"), "type": "hls", "language": "English"},
			"Elara": map[string]any{"url": enc(srvURL + "/hls/elara.m3u8"), "type": "hls", "language": "Hindi"},
			"Vega":  map[string]any{"url": enc(srvURL + "/hls/vega.m3u8"), "type": "hls", "language": "Japanese"},
		})
	})
	p, srv, _ := newTestProvider(t, handler)
	defer srv.Close()
	srvURL = srv.URL

	res, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 129, Language: "ja"})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Sources) != 3 {
		t.Fatalf("sources = %+v, want 3", res.Sources)
	}
	// Japanese (original) first, then the rest in name order.
	want := []string{
		"auto (Vega · Japanese)",
		"auto (Astra · English)",
		"auto (Elara · Hindi)",
	}
	for i, quality := range want {
		if res.Sources[i].Quality != quality {
			t.Errorf("source[%d].Quality = %q, want %q", i, res.Sources[i].Quality, quality)
		}
	}
	if res.Sources[0].Language != "Japanese" {
		t.Errorf("source[0].Language = %q", res.Sources[0].Language)
	}

	// Chinese aliases from TMDB ("cn") match Vidrock's "Chinese"/"Mandarin".
	if got := normalizeLanguageCode("cn"); got != "zh" {
		t.Errorf("normalizeLanguageCode(cn) = %q, want zh", got)
	}
	if languageCode("Mandarin") != "zh" {
		t.Errorf("languageCode(Mandarin) = %q, want zh", languageCode("Mandarin"))
	}
}

func TestFetchTVCallsEpisodeEndpoint(t *testing.T) {
	var gotPath string
	var srvURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			gotPath = r.URL.Path
		}
		if r.URL.Path != "/api/tv/1396/2/3" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Server": map[string]any{"url": encryptSourceURL(t, srvURL+"/tv/master.m3u8"), "type": "hls"},
		})
	})
	p, srv, _ := newTestProvider(t, handler)
	defer srv.Close()
	srvURL = srv.URL

	res, err := p.Fetch(context.Background(), provider.Media{Type: "tv", TMDBID: 1396, Season: 2, Episode: 3})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if gotPath != "/api/tv/1396/2/3" {
		t.Errorf("API path = %q", gotPath)
	}
	if res.Type != "tv" || res.Season != 2 || res.Episode != 3 {
		t.Errorf("result = %+v", res)
	}
	if res.Embed == nil || res.Embed.URL != srv.URL+"/embed/tv/1396/2/3" {
		t.Errorf("embed = %+v", res.Embed)
	}
	if len(res.Sources) != 1 {
		t.Fatalf("sources = %+v", res.Sources)
	}
}

func TestFetchNoSourcesAndErrors(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{"empty payload", http.StatusOK, `{}`, provider.ErrNoSources},
		{"all blank", http.StatusOK, `{"A":{"url":"","type":"hls"}}`, provider.ErrNoSources},
		{"not found", http.StatusNotFound, `{}`, provider.ErrNoSources},
		{"server error", http.StatusInternalServerError, `oops`, nil},
		{"invalid json", http.StatusOK, `{`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			p, srv, _ := newTestProvider(t, handler)
			defer srv.Close()
			_, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 1})
			if tc.wantErr != nil {
				if err != tc.wantErr {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err == nil {
				t.Fatal("Fetch succeeded, want error")
			}
		})
	}
}

func TestNewValidation(t *testing.T) {
	signer := stream.NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	linker := stream.NewLinker(signer, "", time.Hour)
	client := &http.Client{Timeout: time.Second}
	if _, err := New(Config{BaseURL: "https://example.com/path", Client: client, Linker: linker}); err == nil {
		t.Error("New accepted base URL with path")
	}
	if _, err := New(Config{BaseURL: "https://example.com", Linker: linker}); err == nil {
		t.Error("New accepted nil client")
	}
	if _, err := New(Config{BaseURL: "https://example.com", Client: client}); err == nil {
		t.Error("New accepted nil linker")
	}
	p, err := New(Config{Client: client, Linker: linker})
	if err != nil || p.Name() != "vidrock" {
		t.Errorf("New default = %+v, %v", p, err)
	}
}

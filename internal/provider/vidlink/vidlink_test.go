package vidlink

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/secretbox"

	"github.com/denis156/scraper-difilm/internal/provider"
	"github.com/denis156/scraper-difilm/internal/stream"
)

func TestEncodeTokenMatchesSecretboxFormat(t *testing.T) {
	fixed := time.Unix(1_800_000_000, 0)
	token := encodeToken("155", fixed)
	if strings.ContainsAny(token, "+/=") {
		t.Fatalf("token is not raw URL-safe base64: %q", token)
	}
	if token != encodeToken("155", fixed) {
		t.Fatal("token should be deterministic for the same timestamp")
	}

	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("decode token: %v", err)
	}
	if len(raw) < 24+secretbox.Overhead {
		t.Fatalf("token too short: %d bytes", len(raw))
	}
	var nonce [24]byte
	copy(nonce[:], raw[:24])
	if nonce != ([24]byte{}) {
		t.Fatal("nonce must be 24 zero bytes")
	}
	plain, ok := secretbox.Open(nil, raw[24:], &nonce, &tokenKey)
	if !ok {
		t.Fatal("secretbox.Open failed")
	}
	if string(plain[:len(plain)-8]) != "155" {
		t.Fatalf("id = %q, want 155", plain[:len(plain)-8])
	}
	gotExpiry := binary.BigEndian.Uint64(plain[len(plain)-8:])
	if want := uint64(fixed.Unix() + tokenTTLSeconds); gotExpiry != want {
		t.Fatalf("expiry = %d, want %d", gotExpiry, want)
	}
}

func newTestProvider(t *testing.T, handler http.HandlerFunc) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	signer := stream.NewSigner([]byte("test-signing-key-0123456789"))
	linker := stream.NewLinker(signer, "https://scraper.test", time.Hour)
	p, err := New(Config{BaseURL: srv.URL, Client: srv.Client(), Linker: linker})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	return p, srv
}

func TestFetchMovie(t *testing.T) {
	apiJSON := `{
	  "sourceId": "mwVault",
	  "stream": {
	    "id": "primary", "type": "file", "deliveryType": "file", "TTL": 3600,
	    "qualities": {
	      "480": {"type":"mp4","url":"https://www.fzmovies.net/movie-Test--hmp4.htm?s=1","codecName":"hevc","size":"100","requiresProxy":false,"headers":{}},
	      "426": {"type":"mp4","url":"https://ailok.pe/info/The Matrix-79767-480P-h265","codecName":"hevc","size":"100","requiresProxy":false,"headers":{}},
	      "1080": {"type":"mp4","url":"https://cdn.example.com/1080.mp4?sign=a&t=1","codecName":"h264","size":"971139320","requiresProxy":true,"headers":{"origin":"https://filmboom.top","referer":"https://filmboom.top/","cookie":"Edge-Cache-Cookie=secret"}},
	      "720": {"type":"mp4","url":"https://cdn.example.com/720.mp4?sign=b","codecName":"h264","size":500000,"requiresProxy":false,"headers":{}},
	      "360": {"type":"mp4","url":"https://www.fzmovies.cms/movie-Test_1080P-.html/season-0/episode-0-r480P","codecName":"hevc","size":"200","requiresProxy":false,"headers":{}},
	      "240": {"type":"dash","url":"https://cdn.example.com/240.mpd","requiresProxy":false,"headers":{}},
	      "144": {"type":"mp4","url":"javascript:alert(1)","requiresProxy":false,"headers":{}}
	    },
	    "captions": [
	      {"id":"1","url":"https://cacdn.example.com/en.srt?Policy=x","language":"English","type":"srt"},
	      {"id":"2","url":"https://cacdn.example.com/id.srt","language":"Indonesian","type":"srt"},
	      {"id":"3","url":"","language":"Empty","type":"srt"}
	    ]
	  }
	}`

	var gotPath, gotQuery string
	var gotHeaders http.Header
	p, _ := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotHeaders = r.URL.Path, r.URL.RawQuery, r.Header.Clone()
		_, _ = io.WriteString(w, apiJSON)
	})

	res, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 155})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !strings.HasPrefix(gotPath, "/api/b/movie/") || gotQuery != "multiLang=1" {
		t.Errorf("request = %s?%s", gotPath, gotQuery)
	}
	if got := gotHeaders.Get("X-Playback-Environment"); got != "dash-hevc" {
		t.Errorf("X-Playback-Environment = %q, want dash-hevc", got)
	}
	if !strings.HasPrefix(gotHeaders.Get("Origin"), "http://") || !strings.HasSuffix(gotHeaders.Get("Referer"), "/") {
		t.Errorf("Origin/Referer = %q / %q", gotHeaders.Get("Origin"), gotHeaders.Get("Referer"))
	}

	if res.Provider != "vidlink" || res.Type != "movie" || res.TMDBID != 155 || res.Season != 0 || res.Episode != 0 || res.SourceID != "mwVault" {
		t.Errorf("unexpected result header: %+v", res)
	}
	if res.Embed == nil || res.Embed.Type != "iframe" || res.Embed.URL != "https://vidlink.pro/movie/155" {
		// p.baseURL in tests is the httptest URL, not vidlink.pro; just verify shape.
		if res.Embed == nil || !strings.HasSuffix(res.Embed.URL, "/movie/155") {
			t.Errorf("Embed = %+v", res.Embed)
		}
	}
	if len(res.Sources) != 2 {
		t.Fatalf("Sources = %+v, want 2 (decoys/invalid filtered)", res.Sources)
	}
	if res.Sources[0].Quality != "1080p" || res.Sources[1].Quality != "720p" {
		t.Errorf("quality order = %s, %s", res.Sources[0].Quality, res.Sources[1].Quality)
	}
	src := res.Sources[0]
	if !src.Proxied || !strings.HasPrefix(src.URL, "https://scraper.test/stream/") || src.SizeBytes != 971139320 || src.Codec != "h264" {
		t.Errorf("1080p source = %+v", src)
	}
	token := strings.TrimPrefix(src.URL, "https://scraper.test/stream/")
	signer := stream.NewSigner([]byte("test-signing-key-0123456789"))
	claims, err := signer.Verify(token, stream.KindStream)
	if err != nil {
		t.Fatalf("verify stream token: %v", err)
	}
	if claims.URL != "https://cdn.example.com/1080.mp4?sign=a&t=1" {
		t.Errorf("claims URL = %q", claims.URL)
	}
	if claims.Headers["Origin"] != "https://filmboom.top" || claims.Headers["Referer"] != "https://filmboom.top/" {
		t.Errorf("claims headers = %v", claims.Headers)
	}
	if claims.Playlist {
		t.Error("plain MP4 stream token must not be a playlist token")
	}
	if _, hasCookie := claims.Headers["Cookie"]; hasCookie {
		t.Errorf("plain stream token must not carry Cookie: %v", claims.Headers)
	}

	direct := res.Sources[1]
	if direct.Proxied || direct.URL != "https://cdn.example.com/720.mp4?sign=b" || direct.SizeBytes != 500000 {
		t.Errorf("720p source = %+v", direct)
	}

	if len(res.Subtitles) != 2 {
		t.Fatalf("Subtitles = %+v, want 2", res.Subtitles)
	}
	sub := res.Subtitles[0]
	if sub.Language != "English" || sub.Format != "vtt" || !strings.HasPrefix(sub.URL, "https://scraper.test/subtitle/") {
		t.Errorf("subtitle = %+v", sub)
	}
	subClaims, err := signer.Verify(strings.TrimPrefix(sub.URL, "https://scraper.test/subtitle/"), stream.KindSubtitle)
	if err != nil || subClaims.URL != "https://cacdn.example.com/en.srt?Policy=x" {
		t.Errorf("subtitle claims = (%+v, %v)", subClaims, err)
	}
}

func TestFetchTVRequestAndEmbed(t *testing.T) {
	var gotPath string
	p, srv := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, `{"sourceId":"mwVault","stream":{"type":"hls","deliveryType":"hls","playlist":"https://cdn.example.com/master.m3u8","playlistHeaders":{"Cookie":"Edge-Cache-Cookie=abc","Referer":"https://cdn.example.com/","Origin":"https://cdn.example.com"},"requiresProxy":false,"playbackMetadata":{"format":"HLS","codecName":"h264","resolutions":["480"],"size":"574401339"},"captions":[]}}`)
	})

	res, err := p.Fetch(context.Background(), provider.Media{Type: "tv", TMDBID: 1396, Season: 1, Episode: 2})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !strings.HasPrefix(gotPath, "/api/b/tv/") || !strings.HasSuffix(gotPath, "/1/2") {
		t.Errorf("path = %q", gotPath)
	}
	if res.Type != "tv" || res.Season != 1 || res.Episode != 2 {
		t.Errorf("result header = %+v", res)
	}
	if res.Embed == nil || res.Embed.URL != srv.URL+"/tv/1396/1/2" {
		t.Errorf("Embed = %+v", res.Embed)
	}
	if len(res.Sources) != 1 {
		t.Fatalf("Sources = %+v, want 1", res.Sources)
	}
	src := res.Sources[0]
	if src.Type != "hls" || src.Quality != "480p" || src.Codec != "h264" || src.SizeBytes != 574401339 || !src.Proxied || !strings.HasPrefix(src.URL, "https://scraper.test/stream/") {
		t.Fatalf("source = %+v", src)
	}
	claims, err := stream.NewSigner([]byte("test-signing-key-0123456789")).Verify(
		strings.TrimPrefix(src.URL, "https://scraper.test/stream/"), stream.KindStream,
	)
	if err != nil {
		t.Fatalf("verify playlist token: %v", err)
	}
	if !claims.Playlist || claims.Headers["Cookie"] != "Edge-Cache-Cookie=abc" || claims.Headers["Referer"] != "https://cdn.example.com/" {
		t.Errorf("playlist claims = %+v", claims)
	}
}

func TestFetchDASHPlaylist(t *testing.T) {
	p, _ := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"sourceId":"mwVault","stream":{"id":"x","type":"dash","deliveryType":"dash","playlist":"https://sbcdn7.hakunaymatata.com/dash/123_0_0_480_h265/index_web.mpd","playlistHeaders":{"Cookie":"Edge-Cache-Cookie=abc"},"requiresProxy":true,"playbackMetadata":{"format":"DASH","codecName":"hevc","resolutions":["480"],"size":"506849465","duration":8348},"captions":[]}}`)
	})
	res, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 550})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Sources) != 1 {
		t.Fatalf("Sources = %+v, want 1 DASH source", res.Sources)
	}
	src := res.Sources[0]
	if src.Type != "dash" || src.Quality != "480p" || src.Codec != "hevc" || src.SizeBytes != 506849465 || !src.Proxied {
		t.Fatalf("source = %+v", src)
	}
	claims, err := stream.NewSigner([]byte("test-signing-key-0123456789")).Verify(
		strings.TrimPrefix(src.URL, "https://scraper.test/stream/"), stream.KindStream,
	)
	if err != nil || !claims.Playlist || claims.URL != "https://sbcdn7.hakunaymatata.com/dash/123_0_0_480_h265/index_web.mpd" || claims.Headers["Cookie"] != "Edge-Cache-Cookie=abc" {
		t.Errorf("claims = (%+v, %v)", claims, err)
	}
	if res.Embed == nil || !strings.HasSuffix(res.Embed.URL, "/movie/550") {
		t.Errorf("Embed = %+v", res.Embed)
	}
}

func TestFetchNoStream(t *testing.T) {
	p, _ := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"sourceId":"","stream":null}`)
	})
	_, err := p.Fetch(context.Background(), provider.Media{Type: "tv", TMDBID: 76600, Season: 1, Episode: 1})
	if !errors.Is(err, provider.ErrNoSources) {
		t.Fatalf("err = %v, want ErrNoSources", err)
	}
}

func TestFetchRetriesServerErrors(t *testing.T) {
	var calls atomic.Int32
	p, _ := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "upstream down", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"sourceId":"mwVault","stream":{"qualities":{},"captions":[]}}`)
	})
	res, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 550})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if calls.Load() != 2 || res == nil {
		t.Fatalf("calls = %d, res = %v", calls.Load(), res)
	}
}

func TestFetchDoesNotRetryClientErrors(t *testing.T) {
	var calls atomic.Int32
	p, _ := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	if _, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 550}); err == nil {
		t.Fatal("expected error")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestFlexInt64Unmarshal(t *testing.T) {
	var v struct {
		A flexInt64 `json:"a"`
		B flexInt64 `json:"b"`
		C flexInt64 `json:"c"`
	}
	if err := json.Unmarshal([]byte(`{"a":"123","b":456,"c":null}`), &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v.A != 123 || v.B != 456 || v.C != 0 {
		t.Fatalf("values = %+v", v)
	}
	if err := json.Unmarshal(bytes.Repeat([]byte("x"), 1), &v); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

package vidsrc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denis156/scraper-difilm/internal/provider"
	"github.com/denis156/scraper-difilm/internal/stream"
)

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

func TestExtractWindowJSON(t *testing.T) {
	html := []byte(`<script>window.CFG = {"a":{"b":1},"s":"brace } in \"string\"","playerUrl":"/p"};</script>`)
	got, ok := extractWindowJSON(html, "CFG")
	if !ok {
		t.Fatal("CFG not extracted")
	}
	var v struct {
		A struct {
			B int `json:"b"`
		} `json:"a"`
		S string `json:"s"`
	}
	if err := json.Unmarshal(got, &v); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, got)
	}
	if v.A.B != 1 || v.S != `brace } in "string"` {
		t.Fatalf("decoded = %+v", v)
	}
	if _, ok := extractWindowJSON(html, "MISSING"); ok {
		t.Fatal("missing window object reported found")
	}
	if _, ok := extractWindowJSON([]byte(`window.CFG = {"unterminated":`), "CFG"); ok {
		t.Fatal("unterminated object reported found")
	}
}

func TestParseTokenText(t *testing.T) {
	cases := map[string]string{
		"  header.payload.sig\n":    "header.payload.sig",
		`"quoted-token"`:            "quoted-token",
		`{"token":"json-token"}`:    "json-token",
		`{"data":"data-token"}`:     "data-token",
		`{"result":"result-token"}`: "result-token",
		`{"unknown":"nope"}`:        `{"unknown":"nope"}`,
	}
	for raw, want := range cases {
		if got := parseTokenText(raw); got != want {
			t.Errorf("parseTokenText(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestStatusCodeString(t *testing.T) {
	if got := statusCodeString(json.RawMessage(`"403"`)); got != "403" {
		t.Errorf("quoted status = %q", got)
	}
	if got := statusCodeString(json.RawMessage(`404`)); got != "404" {
		t.Errorf("numeric status = %q", got)
	}
}

func TestFetchMovieChain(t *testing.T) {
	var (
		mu           sync.Mutex
		seenReferers = map[string]string{}
		apiToken     string
	)
	var srvURL string
	var handler http.HandlerFunc = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/embed/movie/550":
			if got := r.Header.Get("Referer"); got != srvURL+"/" {
				t.Errorf("embed referer = %q", got)
			}
			fmt.Fprint(w, `<iframe data-api="/vs_src.php?type=movie&id=550"></iframe>`)
		case "/vs_src.php":
			seenReferers["api"] = r.Header.Get("Referer")
			if r.Header.Get("Origin") != srvURL {
				t.Errorf("embed API origin = %q", r.Header.Get("Origin"))
			}
			if r.URL.Query().Get("type") != "movie" || r.URL.Query().Get("id") != "550" {
				t.Errorf("embed API query = %q", r.URL.RawQuery)
			}
			fmt.Fprintf(w, `{"src":%q}`, srvURL+"/inner/movie/550?vs=abc")
		case "/inner/movie/550":
			seenReferers["inner"] = r.Header.Get("Referer")
			fmt.Fprint(w, `<script>window.CFG = {"metaApi":"https://data.test/api.php?type=movie&tmdb=550","playerUrl":"/player/movie/550?vs=xyz","nested":{"a":1}};</script>`)
		case "/player/movie/550":
			seenReferers["player"] = r.Header.Get("Referer")
			fmt.Fprintf(w, `<script>window.CONFIG = {"api":%q,"metaApi":"https://data.test/meta","apiToken":"api-token-1","tv":{"n":1},"episode":null};</script>`, srvURL+"/api.php?type=movie&tmdb=550&stream_urls")
		case "/api.php":
			apiToken = r.URL.Query().Get("api_token")
			if r.URL.Query().Get("type") != "movie" || r.URL.Query().Get("tmdb") != "550" {
				t.Errorf("stream API query = %q", r.URL.RawQuery)
			}
			if _, ok := r.URL.Query()["stream_urls"]; !ok {
				t.Errorf("stream_urls missing from %q", r.URL.RawQuery)
			}
			if r.Header.Get("Origin") != srvURL || r.Header.Get("Referer") != srvURL+"/" {
				t.Errorf("stream API headers origin=%q referer=%q", r.Header.Get("Origin"), r.Header.Get("Referer"))
			}
			if apiToken != "api-token-1" {
				http.Error(w, "bad token", http.StatusForbidden)
				return
			}
			cipher := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef-ciphertext"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": "200",
				"gen_token":   "gen-token-1",
				"vs":          map[string]any{"w": 7, "wasm_url": srvURL + "/wasm.php?w=7"},
				"data": map[string]any{
					"stream_urls":          cipher,
					"stream_urls_api_host": "media.test",
				},
			})
		case "/wasm.php":
			_, _ = io.WriteString(w, "fake-wasm")
		case "/generate.php":
			if r.URL.Query().Get("api_token") != "gen-token-1" {
				http.Error(w, "bad gen token", http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, "jwt-token-123\n")
		default:
			http.NotFound(w, r)
		}
	}
	p, srv, signer := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) { handler(w, r) })
	defer srv.Close()
	srvURL = srv.URL

	oldDecrypt := decryptFn
	decryptFn = func(_ context.Context, wasm, ciphertext []byte) ([]byte, error) {
		if string(wasm) != "fake-wasm" {
			t.Errorf("wasm bytes = %q", wasm)
		}
		if string(ciphertext) != "0123456789abcdef-ciphertext" {
			t.Errorf("ciphertext = %q", ciphertext)
		}
		return []byte(srvURL + "/plp/first\n" + srvURL + "/plp/second\n"), nil
	}
	defer func() { decryptFn = oldDecrypt }()

	res, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 550})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Provider != "vidsrc" || res.Type != "movie" || res.TMDBID != 550 {
		t.Errorf("result = %+v", res)
	}
	if res.Embed == nil || res.Embed.URL != srvURL+"/embed/movie/550" {
		t.Errorf("embed = %+v", res.Embed)
	}
	if len(res.Subtitles) != 0 {
		t.Errorf("subtitles = %+v, want empty", res.Subtitles)
	}
	if seenReferers["api"] != srvURL+"/embed/movie/550" {
		t.Errorf("vs_src referer = %q", seenReferers["api"])
	}
	if seenReferers["inner"] != srvURL+"/embed/movie/550" {
		t.Errorf("inner referer = %q", seenReferers["inner"])
	}
	if seenReferers["player"] != srvURL+"/inner/movie/550?vs=abc" {
		t.Errorf("player referer = %q", seenReferers["player"])
	}
	if len(res.Sources) != 2 {
		t.Fatalf("sources = %+v", res.Sources)
	}
	for i, wantPath := range []string{"/plp/first", "/plp/second"} {
		src := res.Sources[i]
		if src.Type != "hls" || src.Quality != "auto" || !src.Proxied {
			t.Errorf("source[%d] = %+v", i, src)
		}
		if !strings.HasPrefix(src.URL, "/stream/") {
			t.Fatalf("source[%d] url = %q", i, src.URL)
		}
		token := strings.TrimPrefix(src.URL, "/stream/")
		claims, err := signer.Verify(token, stream.KindStream)
		if err != nil {
			t.Fatalf("verify source token: %v", err)
		}
		if !claims.Playlist || !strings.HasPrefix(claims.URL, srvURL+wantPath+"?") {
			t.Errorf("claims[%d] = %+v", i, claims)
		}
		u, _ := url.Parse(claims.URL)
		if u.Query().Get("token") != "jwt-token-123" {
			t.Errorf("source token query = %q", u.RawQuery)
		}
	}
}

func TestFetchTVTokenRefresh(t *testing.T) {
	playerCalls := 0
	apiCalls := 0
	var srvURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/embed/tv/1396/1/1":
			fmt.Fprint(w, `<div data-api="/vs_src.php?type=tv&id=1396&season=1&episode=1"></div>`)
		case "/vs_src.php":
			fmt.Fprintf(w, `{"src":%q}`, srvURL+"/inner")
		case "/inner":
			fmt.Fprint(w, `<script>window.CFG = {"metaApi":"https://data.test/api","playerUrl":"/player"};</script>`)
		case "/player":
			playerCalls++
			fmt.Fprintf(w, `<script>window.CONFIG = {"streamBase":%q,"metaApi":%q,"apiToken":"api-token-%d","season":1,"episode":1};</script>`,
				srvURL+"/api.php?type=tv&tmdb=1396", srvURL+"/api.php?type=tv&tmdb=1396&season=1&episode=1", playerCalls)
		case "/api.php":
			apiCalls++
			q := r.URL.Query()
			if q.Get("season") != "1" || q.Get("episode") != "1" || q.Get("type") != "tv" || q.Get("tmdb") != "1396" {
				t.Errorf("TV stream API query = %q", r.URL.RawQuery)
			}
			if apiCalls == 1 {
				fmt.Fprint(w, `{"status_code":"403","error":"invalid api token"}`)
				return
			}
			if q.Get("api_token") != "api-token-2" {
				t.Errorf("refreshed token = %q", q.Get("api_token"))
			}
			cipher := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef-ciphertext"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": "200",
				"gen_token":   "gen-token-tv",
				"vs":          map[string]any{"w": 8, "wasm_url": srvURL + "/wasm.php"},
				"data":        map[string]any{"stream_urls": cipher},
			})
		case "/wasm.php":
			_, _ = io.WriteString(w, "wasm")
		case "/generate.php":
			if r.URL.Query().Get("api_token") != "gen-token-tv" {
				t.Errorf("generate token = %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, "jwt-tv")
		default:
			http.NotFound(w, r)
		}
	})
	p, srv, _ := newTestProvider(t, handler)
	defer srv.Close()
	srvURL = srv.URL

	oldDecrypt := decryptFn
	decryptFn = func(context.Context, []byte, []byte) ([]byte, error) {
		return []byte(srvURL + "/plp/tv\n"), nil
	}
	defer func() { decryptFn = oldDecrypt }()

	res, err := p.Fetch(context.Background(), provider.Media{Type: "tv", TMDBID: 1396, Season: 1, Episode: 1})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if playerCalls != 2 || apiCalls != 2 {
		t.Errorf("playerCalls=%d apiCalls=%d, want 2 each", playerCalls, apiCalls)
	}
	if len(res.Sources) != 1 {
		t.Fatalf("sources = %+v", res.Sources)
	}
	if res.Embed == nil || res.Embed.URL != srvURL+"/embed/tv/1396/1/1" {
		t.Errorf("embed = %+v", res.Embed)
	}
}

func TestFetchNoSources(t *testing.T) {
	var srvURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/embed/movie/9":
			fmt.Fprint(w, `<div data-api="/vs_src.php"></div>`)
		case "/vs_src.php":
			fmt.Fprintf(w, `{"src":%q}`, srvURL+"/inner")
		case "/inner":
			fmt.Fprint(w, `<script>window.CFG = {"metaApi":"https://data.test/api","playerUrl":"/player"};</script>`)
		case "/player":
			fmt.Fprintf(w, `<script>window.CONFIG = {"api":%q,"apiToken":"tok"};</script>`, srvURL+"/api.php?type=movie&tmdb=9&stream_urls")
		case "/api.php":
			fmt.Fprint(w, `{"status_code":"404","error":"not found"}`)
		default:
			http.NotFound(w, r)
		}
	})
	p, srv, _ := newTestProvider(t, handler)
	defer srv.Close()
	srvURL = srv.URL

	_, err := p.Fetch(context.Background(), provider.Media{Type: "movie", TMDBID: 9})
	if err != provider.ErrNoSources {
		t.Fatalf("err = %v, want ErrNoSources", err)
	}
}

func TestDecryptWasmFixture(t *testing.T) {
	wasmBytes, err := os.ReadFile("testdata/live.wasm")
	if err != nil {
		t.Fatalf("read wasm fixture: %v", err)
	}
	raw, err := os.ReadFile("testdata/live_resp.json")
	if err != nil {
		t.Fatalf("read response fixture: %v", err)
	}
	var resp struct {
		Data struct {
			StreamURLs string `json:"stream_urls"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode response fixture: %v", err)
	}
	ciphertext, err := decodeStreamURLs(resp.Data.StreamURLs)
	if err != nil {
		t.Fatalf("decode stream_urls: %v", err)
	}
	plain, err := decryptWasm(context.Background(), wasmBytes, ciphertext)
	if err != nil {
		t.Fatalf("decryptWasm: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(plain)), "\n")
	if len(lines) != 2 {
		t.Fatalf("decrypted lines = %q", plain)
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "https://littlecometlab.space/plp/") {
			t.Errorf("unexpected stream URL %q", line)
		}
	}
}

package stream

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testSigningKey = "0123456789abcdef0123456789abcdef"

type testProxy struct {
	proxy  *Proxy
	signer *Signer
	now    time.Time
}

func newTestProxy(t *testing.T, upstream *httptest.Server) *testProxy {
	t.Helper()
	fixed := time.Unix(1_800_000_000, 0)
	signer := NewSigner([]byte(testSigningKey))
	signer.now = func() time.Time { return fixed }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy := NewProxy(upstream.Client(), signer, time.Hour, logger)
	proxy.now = func() time.Time { return fixed }
	return &testProxy{proxy: proxy, signer: signer, now: fixed}
}

func (tp *testProxy) streamToken(t *testing.T, rawURL string, headers map[string]string) string {
	t.Helper()
	token, err := tp.signer.Sign(KindStream, rawURL, headers, tp.now.Add(time.Hour))
	if err != nil {
		t.Fatalf("sign stream: %v", err)
	}
	return token
}

func (tp *testProxy) subtitleToken(t *testing.T, rawURL string) string {
	t.Helper()
	token, err := tp.signer.Sign(KindSubtitle, rawURL, nil, tp.now.Add(time.Hour))
	if err != nil {
		t.Fatalf("sign subtitle: %v", err)
	}
	return token
}

func TestServeStreamForwardsRangeAndHeaders(t *testing.T) {
	var gotRange, gotOrigin, gotReferer string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		gotOrigin = r.Header.Get("Origin")
		gotReferer = r.Header.Get("Referer")
		if gotRange == "bytes=0-3" {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-3/10")
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("abcd"))
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)

	token := tp.streamToken(t, upstream.URL+"/video.mp4", map[string]string{
		"origin":  "https://filmboom.top",
		"referer": "https://filmboom.top/",
	})
	req := httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
	req.Header.Set("Range", "bytes=0-3")
	rec := httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206; body=%s", rec.Code, rec.Body.String())
	}
	if gotRange != "bytes=0-3" || gotOrigin != "https://filmboom.top" || gotReferer != "https://filmboom.top/" {
		t.Errorf("upstream headers = range %q origin %q referer %q", gotRange, gotOrigin, gotReferer)
	}
	if rec.Header().Get("Content-Range") != "bytes 0-3/10" || rec.Body.String() != "abcd" {
		t.Errorf("response = %q, Content-Range=%q", rec.Body.String(), rec.Header().Get("Content-Range"))
	}

	// Full request without Range returns 200 and the whole body.
	req = httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Fatalf("full response = %d %q", rec.Code, rec.Body.String())
	}
	if gotRange != "" {
		t.Errorf("Range leaked on full request: %q", gotRange)
	}
}

func TestServeStreamRewritesHLSPlaylist(t *testing.T) {
	var sawHeaders bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hls/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"English\",URI=\"audio/en.m3u8\"\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=800000,AUDIO=\"aud\"\n"+
				"v1/index.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1600000\n"+
				"https://cdn.other.example/v2/index.m3u8?x=1\n")
		case "/hls/v1/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://keys.example/k\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg-1.ts\n#EXT-X-ENDLIST\n")
		case "/hls/v1/seg-1.ts":
			sawHeaders = r.Header.Get("Origin") == "https://filmboom.top" && r.Header.Get("Referer") == "https://filmboom.top/"
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "SEGMENT-1")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)
	headers := map[string]string{"origin": "https://filmboom.top", "referer": "https://filmboom.top/"}

	fetch := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
		rec := httptest.NewRecorder()
		tp.proxy.ServeStream(rec, req, token)
		return rec
	}

	masterTok := tp.streamToken(t, upstream.URL+"/hls/master.m3u8", headers)
	rec := fetch(masterTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("master status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "mpegurl") {
		t.Errorf("master Content-Type = %q", ct)
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(lines) < 6 {
		t.Fatalf("master body = %q", rec.Body.String())
	}
	audioToken := tokenFromURIAttr(t, lines[1])
	audioClaims, err := tp.signer.Verify(audioToken, KindStream)
	if err != nil {
		t.Fatalf("audio token: %v", err)
	}
	if want := upstream.URL + "/hls/audio/en.m3u8"; audioClaims.URL != want {
		t.Errorf("audio URL = %q, want %q", audioClaims.URL, want)
	}
	if audioClaims.Headers["Origin"] != "https://filmboom.top" || audioClaims.Headers["Referer"] != "https://filmboom.top/" {
		t.Errorf("audio headers = %v", audioClaims.Headers)
	}

	variantToken := strings.TrimPrefix(lines[3], "/stream/")
	variantClaims, err := tp.signer.Verify(variantToken, KindStream)
	if err != nil {
		t.Fatalf("variant token: %v", err)
	}
	if want := upstream.URL + "/hls/v1/index.m3u8"; variantClaims.URL != want {
		t.Errorf("variant URL = %q, want %q", variantClaims.URL, want)
	}

	absToken := strings.TrimPrefix(lines[5], "/stream/")
	absClaims, err := tp.signer.Verify(absToken, KindStream)
	if err != nil {
		t.Fatalf("absolute token: %v", err)
	}
	if absClaims.URL != "https://cdn.other.example/v2/index.m3u8?x=1" {
		t.Errorf("absolute URL = %q", absClaims.URL)
	}

	// Follow the variant playlist and verify key/map/segment rewriting.
	mediaRec := fetch(variantToken)
	if mediaRec.Code != http.StatusOK {
		t.Fatalf("media status = %d body=%s", mediaRec.Code, mediaRec.Body.String())
	}
	mediaLines := strings.Split(strings.TrimSpace(mediaRec.Body.String()), "\n")
	var keyToken, mapToken string
	var segmentLine string
	for _, line := range mediaLines {
		if strings.HasPrefix(line, "#EXT-X-KEY:") {
			keyToken = tokenFromURIAttr(t, line)
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			mapToken = tokenFromURIAttr(t, line)
		}
		if strings.HasPrefix(line, "/stream/") {
			segmentLine = strings.TrimPrefix(line, "/stream/")
		}
	}
	keyClaims, err := tp.signer.Verify(keyToken, KindStream)
	if err != nil || keyClaims.URL != "https://keys.example/k" {
		t.Errorf("key claims = (%+v, %v)", keyClaims, err)
	}
	mapClaims, err := tp.signer.Verify(mapToken, KindStream)
	if err != nil || mapClaims.URL != upstream.URL+"/hls/v1/init.mp4" {
		t.Errorf("map claims = (%+v, %v)", mapClaims, err)
	}
	segClaims, err := tp.signer.Verify(segmentLine, KindStream)
	if err != nil || segClaims.URL != upstream.URL+"/hls/v1/seg-1.ts" {
		t.Fatalf("segment claims = (%+v, %v)", segClaims, err)
	}

	segRec := fetch(segmentLine)
	if segRec.Code != http.StatusOK || segRec.Body.String() != "SEGMENT-1" {
		t.Fatalf("segment response = %d %q", segRec.Code, segRec.Body.String())
	}
	if !sawHeaders {
		t.Error("upstream segment request did not receive Origin/Referer from claims")
	}
}

func tokenFromURIAttr(t *testing.T, line string) string {
	t.Helper()
	const marker = `URI="/stream/`
	i := strings.Index(line, marker)
	if i < 0 {
		t.Fatalf("no proxied URI attribute in %q", line)
	}
	rest := line[i+len(marker):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		t.Fatalf("unterminated URI attribute in %q", line)
	}
	return rest[:j]
}

func TestServeStreamRejectsInvalidTokenAndUpstreamErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)

	req := httptest.NewRequest(http.MethodGet, "/stream/bogus", nil)
	rec := httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, "bogus")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid token status = %d, want 403", rec.Code)
	}

	token := tp.streamToken(t, upstream.URL+"/missing.mp4", nil)
	req = httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("upstream 404 status = %d, want 502", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Errorf("error Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Code != "upstream_error" {
		t.Errorf("error body = %q (%v)", rec.Body.String(), err)
	}
}

func TestServeSubtitleConvertsSRTToVTT(t *testing.T) {
	const srt = "\xef\xbb\xbf1\r\n00:00:01,000 --> 00:00:04,000\r\nHello\r\nworld\r\n\r\n2\r\n00:00:05,500 --> 00:00:07,250\r\nBye\r\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, srt)
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)

	token := tp.subtitleToken(t, upstream.URL+"/sub.srt")
	req := httptest.NewRequest(http.MethodGet, "/subtitle/"+token, nil)
	rec := httptest.NewRecorder()
	tp.proxy.ServeSubtitle(rec, req, token)

	want := "WEBVTT\n\n00:00:01.000 --> 00:00:04.000\nHello\nworld\n\n00:00:05.500 --> 00:00:07.250\nBye\n"
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("response = %d %q, want %q", rec.Code, rec.Body.String(), want)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/vtt; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestServeSubtitlePassesThroughVTTAndRejectsGarbage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.vtt":
			_, _ = io.WriteString(w, "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n")
		default:
			_, _ = io.WriteString(w, "<html>not a subtitle</html>")
		}
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)

	token := tp.subtitleToken(t, upstream.URL+"/ok.vtt")
	rec := httptest.NewRecorder()
	tp.proxy.ServeSubtitle(rec, httptest.NewRequest(http.MethodGet, "/subtitle/"+token, nil), token)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "WEBVTT\n\n") {
		t.Fatalf("vtt response = %d %q", rec.Code, rec.Body.String())
	}

	token = tp.subtitleToken(t, upstream.URL+"/bad.srt")
	rec = httptest.NewRecorder()
	tp.proxy.ServeSubtitle(rec, httptest.NewRequest(http.MethodGet, "/subtitle/"+token, nil), token)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("garbage status = %d, want 502", rec.Code)
	}

	rec = httptest.NewRecorder()
	tp.proxy.ServeSubtitle(rec, httptest.NewRequest(http.MethodGet, "/subtitle/bad", nil), "bad")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid subtitle token status = %d, want 403", rec.Code)
	}
}

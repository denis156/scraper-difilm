package stream

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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

func (tp *testProxy) playlistToken(t *testing.T, rawURL string, headers map[string]string) string {
	t.Helper()
	token, err := tp.signer.SignPlaylist(rawURL, headers, tp.now.Add(time.Hour))
	if err != nil {
		t.Fatalf("sign playlist: %v", err)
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

func TestServePlaylistTokenUsesSameTokenForChildrenWithCookie(t *testing.T) {
	var gotCookie, gotQuery, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotQuery = r.URL.RawQuery
		gotPath = r.URL.Path
		switch r.URL.Path {
		case "/hls/local.m3u8":
			if r.Header.Get("Cookie") != "Edge-Cache-Cookie=abc" {
				http.Error(w, "missing cookie", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:10.0,\n3356-seg_00001.ts\n#EXT-X-ENDLIST\n")
		case "/hls/3356-seg_00001.ts":
			if r.Header.Get("Cookie") != "Edge-Cache-Cookie=abc" {
				http.Error(w, "missing cookie", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "SEGMENT")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)
	headers := map[string]string{
		"Cookie":  "Edge-Cache-Cookie=abc",
		"Referer": "https://cdn.example/",
	}
	token := tp.playlistToken(t, upstream.URL+"/hls/local.m3u8", headers)

	req := httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
	rec := httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d body=%s", rec.Code, rec.Body.String())
	}
	if gotCookie != "Edge-Cache-Cookie=abc" {
		t.Errorf("manifest upstream Cookie = %q", gotCookie)
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(lines) < 4 {
		t.Fatalf("manifest body = %q", rec.Body.String())
	}
	segPath := lines[2]
	wantPrefix := "/stream/" + token + "/"
	if !strings.HasPrefix(segPath, wantPrefix) {
		t.Fatalf("segment path = %q, want same-token prefix %q", segPath, wantPrefix)
	}

	// Fetch the child without the original query; cookie must be forwarded.
	req = httptest.NewRequest(http.MethodGet, segPath+"?x=1", nil)
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusOK || rec.Body.String() != "SEGMENT" {
		t.Fatalf("segment response = %d %q", rec.Code, rec.Body.String())
	}
	if gotPath != "/hls/3356-seg_00001.ts" || gotQuery != "x=1" || gotCookie != "Edge-Cache-Cookie=abc" {
		t.Errorf("child upstream = path %q query %q cookie %q", gotPath, gotQuery, gotCookie)
	}

	// Plain stream tokens must not allow child paths.
	plain := tp.streamToken(t, upstream.URL+"/video.mp4", nil)
	req = httptest.NewRequest(http.MethodGet, "/stream/"+plain+"/anything.ts", nil)
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, plain)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-playlist child status = %d, want 403", rec.Code)
	}

	// Path traversal is rejected.
	req = httptest.NewRequest(http.MethodGet, "/stream/"+token+"/../secret", nil)
	req.URL.RawPath = "/stream/" + token + "/%2e%2e/secret"
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusForbidden {
		t.Errorf("traversal status = %d, want 403", rec.Code)
	}
}

func TestServeStreamVidsrcPlaylistTokenAndPhotoSegments(t *testing.T) {
	const (
		ck     = "9b89149ba49152f4189ae65924249c65"
		q      = "6a909f4727881a3469bd52fa9b42122c"
		segHex = "9bab0e3"
		cut    = 139162
	)
	tsBytes := []byte("\x47\x40\x00\x30\xa6\x00\xff\xff")
	segmentBody := append([]byte(strings.Repeat("P", cut)), tsBytes...)

	var (
		masterQuery, variantQuery, segQuery, segRange string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plp/master":
			masterQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\n/plp/master/low\n")
		case "/plp/master/low":
			variantQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:5.0,\n/staticp/"+ck+"/"+q+"/gikJRH85ehIPn4b-2OaSRA-"+segHex+".jpg\n")
		case "/staticp/" + ck + "/" + q + "/gikJRH85ehIPn4b-2OaSRA-" + segHex + ".jpg":
			segQuery = r.URL.RawQuery
			segRange = r.Header.Get("Range")
			w.Header().Set("Content-Type", "image/jpeg; charset=UTF-8")
			_, _ = w.Write(segmentBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)
	token := tp.playlistToken(t, upstream.URL+"/plp/master?token=JWT", nil)

	req := httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
	rec := httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("master status = %d body=%s", rec.Code, rec.Body.String())
	}
	if masterQuery != "token=JWT" {
		t.Errorf("master upstream query = %q", masterQuery)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.apple.mpegurl; charset=utf-8" {
		t.Errorf("master Content-Type = %q", ct)
	}
	wantVariant := "/stream/" + token + "/master/low?token=JWT"
	if !strings.Contains(rec.Body.String(), wantVariant) {
		t.Fatalf("master body = %q, want variant %q", rec.Body.String(), wantVariant)
	}

	// The variant is a child under the playlist directory and inherits the
	// master's upstream token query.
	variantURL, err := url.Parse(wantVariant)
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, variantURL.RequestURI(), nil)
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("variant status = %d body=%s", rec.Code, rec.Body.String())
	}
	if variantQuery != "token=JWT" {
		t.Errorf("variant upstream query = %q", variantQuery)
	}
	var segPath string
	for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			segPath = line
			break
		}
	}
	if !strings.HasPrefix(segPath, "/stream/") {
		t.Fatalf("segment path = %q", segPath)
	}
	segToken := strings.TrimPrefix(segPath, "/stream/")
	segClaims, err := tp.signer.Verify(segToken, KindStream)
	if err != nil {
		t.Fatalf("verify segment token: %v", err)
	}
	if !strings.Contains(segClaims.URL, "/staticp/"+ck+"/") || !strings.HasSuffix(segClaims.URL, "?token=JWT") {
		t.Fatalf("segment claims URL = %q", segClaims.URL)
	}

	// Range requests are ignored for photo-prepended segments; the prefix is
	// stripped and the response is served as MPEG-TS.
	req = httptest.NewRequest(http.MethodGet, segPath, nil)
	req.Header.Set("Range", "bytes=0-1")
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, segToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("segment status = %d body=%q", rec.Code, rec.Body.String())
	}
	if segQuery != "token=JWT" || segRange != "" {
		t.Errorf("segment upstream query=%q range=%q", segQuery, segRange)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp2t" {
		t.Errorf("segment Content-Type = %q", ct)
	}
	if got := rec.Body.Bytes(); !strings.HasPrefix(string(got), "\x47\x40\x00\x30\xa6") {
		t.Errorf("segment body prefix not stripped: % x", got[:min(len(got), 8)])
	}
	if rec.Body.Len() != len(tsBytes) {
		t.Errorf("segment length = %d, want %d", rec.Body.Len(), len(tsBytes))
	}

	// HEAD on a segment reports the stripped length and TS type.
	req = httptest.NewRequest(http.MethodHead, segPath, nil)
	rec = httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, segToken)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "video/mp2t" {
		t.Errorf("segment HEAD = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Length") != "" && rec.Header().Get("Content-Length") != "8" {
		t.Errorf("segment HEAD Content-Length = %q", rec.Header().Get("Content-Length"))
	}
}

func TestServeStreamExtractsVidrockImageWrappedTS(t *testing.T) {
	tsBytes := []byte(strings.Repeat("\x47\x40\x00\x30", 100))
	// Animated-PNG skeleton with a custom tsDa chunk holding the MPEG-TS bytes.
	pngBody := append([]byte{}, pngSignature...)
	pngBody = append(pngBody, 0, 0, 0, 13, 'I', 'H', 'D', 'R')
	pngBody = append(pngBody, make([]byte, 13+4)...)
	tsLen := len(tsBytes)
	pngBody = append(pngBody,
		byte(tsLen>>24), byte(tsLen>>16), byte(tsLen>>8), byte(tsLen),
		't', 's', 'D', 'a',
	)
	pngBody = append(pngBody, tsBytes...)
	pngBody = append(pngBody, 0, 0, 0, 0)             // tsDa CRC
	pngBody = append(pngBody, 0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seg.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBody)
		case "/seg.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(tsBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)

	for _, path := range []string{"/seg.png", "/seg.jpg"} {
		token := tp.streamToken(t, upstream.URL+path, map[string]string{"Origin": "https://vidrock.to"})
		req := httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
		rec := httptest.NewRecorder()
		tp.proxy.ServeStream(rec, req, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", path, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "video/mp2t" {
			t.Errorf("%s Content-Type = %q", path, ct)
		}
		if got := rec.Body.Bytes(); string(got) != string(tsBytes) {
			t.Errorf("%s body = %d bytes, want %d TS bytes", path, len(got), len(tsBytes))
		}
		if want := strconv.Itoa(len(tsBytes)); rec.Header().Get("Content-Length") != want {
			t.Errorf("%s Content-Length = %q, want %s", path, rec.Header().Get("Content-Length"), want)
		}
	}
}

func TestPhotoOffset(t *testing.T) {
	const path = "https://media.test/staticp/9b89149ba49152f4189ae65924249c65/6a909f4727881a3469bd52fa9b42122c/gikJRH85ehIPn4b-2OaSRA-9bab0e3.jpg"
	cut, ok := photoOffset(path)
	if !ok || cut != 139162 {
		t.Fatalf("photoOffset = %d %v, want 139162 true", cut, ok)
	}
	for _, raw := range []string{
		"https://media.test/plp/abc",
		"https://media.test/staticp/short/6a909f4727881a3469bd52fa9b42122c/gikJRH85ehIPn4b-2OaSRA-9bab0e3.jpg",
		"https://media.test/staticp/9b89149ba49152f4189ae65924249c65/6a909f4727881a3469bd52fa9b42122c/gikJRH85ehIPn4b-2OaSRA-0.jpg",
	} {
		if _, ok := photoOffset(raw); ok {
			t.Errorf("photoOffset(%q) = ok, want false", raw)
		}
	}
}

func TestServeStreamRewritesDASHMPDAndChildren(t *testing.T) {
	const mpd = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static">
  <Period id="0" start="PT0.0S">
    <AdaptationSet id="0" contentType="video" bitstreamSwitching="true">
      <Representation id="0" mimeType="video/mp4" codecs="hev1.1.6.L93.90" width="1154" height="480">
        <SegmentTemplate timescale="1000000" duration="5000000" initialization="init-stream$RepresentationID$.m4s" media="chunk-stream$RepresentationID$-$Number%05d$.m4s" startNumber="1"></SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	var gotCookie string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		if r.Header.Get("Cookie") != "Edge-Cache-Cookie=dash" {
			http.Error(w, "missing cookie", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/dash/index_web.mpd":
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = io.WriteString(w, mpd)
		case "/dash/init-stream0.m4s", "/dash/chunk-stream0-00001.m4s":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, "DATA:"+r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	tp := newTestProxy(t, upstream)
	token := tp.playlistToken(t, upstream.URL+"/dash/index_web.mpd", map[string]string{"Cookie": "Edge-Cache-Cookie=dash"})

	req := httptest.NewRequest(http.MethodGet, "/stream/"+token, nil)
	rec := httptest.NewRecorder()
	tp.proxy.ServeStream(rec, req, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("MPD status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != dashXMLContentType {
		t.Errorf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	wantInit := `initialization="/stream/` + token + `/init-stream$RepresentationID$.m4s"`
	wantMedia := `media="/stream/` + token + `/chunk-stream$RepresentationID$-$Number%05d$.m4s"`
	if !strings.Contains(body, wantInit) || !strings.Contains(body, wantMedia) {
		t.Errorf("rewritten MPD missing proxied templates:\n%s", body)
	}
	if !strings.Contains(body, `bitstreamSwitching="true"`) {
		t.Errorf("non-URL attribute was rewritten:\n%s", body)
	}

	for _, child := range []string{"init-stream0.m4s", "chunk-stream0-00001.m4s"} {
		req = httptest.NewRequest(http.MethodGet, "/stream/"+token+"/"+child, nil)
		rec = httptest.NewRecorder()
		tp.proxy.ServeStream(rec, req, token)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "DATA:/dash/") {
			t.Fatalf("child %s response = %d %q", child, rec.Code, rec.Body.String())
		}
		if gotCookie != "Edge-Cache-Cookie=dash" {
			t.Errorf("child cookie = %q", gotCookie)
		}
	}
}

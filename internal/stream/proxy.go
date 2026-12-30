package stream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/denis156/scraper-difilm/internal/httpx"
)

const (
	maxPlaylistBytes = 4 << 20
	maxSubtitleBytes = 4 << 20
	subtitleTimeout  = 15 * time.Second
)

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

// vidsrcStaticpRE matches vidsrc's photo-prepended MPEG-TS segments:
// /staticp/<ck>/<Q>/<code>-<hex>.jpg where the number of leading image bytes is
// parseInt(hex, 16) - parseInt(ck[:7], 16).
var vidsrcStaticpRE = regexp.MustCompile(`^/staticp/([0-9a-f]{32})/[0-9a-f]{32}/[A-Za-z0-9_-]{22}-([0-9a-f]{1,10})\.jpg$`)

// pngSignature identifies PNG-wrapped segments used by some Vidrock sources.
var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// Proxy serves signed stream and subtitle tokens. It streams media bodies
// without buffering, rewrites HLS playlists so every child URI is signed, and
// converts SRT subtitles to WebVTT.
type Proxy struct {
	client    *http.Client
	signer    *Signer
	logger    *slog.Logger
	streamTTL time.Duration
	now       func() time.Time
}

// NewProxy returns a Proxy. client should be httpx.NewClient() in production;
// tests may pass a client that can reach httptest servers.
func NewProxy(client *http.Client, signer *Signer, streamTTL time.Duration, logger *slog.Logger) *Proxy {
	if client == nil {
		client = httpx.NewClient()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Proxy{
		client:    client,
		signer:    signer,
		logger:    logger,
		streamTTL: streamTTL,
		now:       time.Now,
	}
}

// ServeStream handles GET/HEAD /stream/{token} and /stream/{token}/{path...}:
// it verifies the signed claims and proxies the upstream response. Range
// requests are forwarded for media segments/MP4; HLS and DASH manifests are
// rewritten so every child resource goes through this proxy.
func (p *Proxy) ServeStream(w http.ResponseWriter, r *http.Request, token string) {
	claims, err := p.signer.Verify(token, KindStream)
	if err != nil {
		code := "invalid_token"
		if errors.Is(err, ErrExpiredToken) {
			code = "expired_token"
		}
		writeProxyError(w, http.StatusForbidden, code, "stream link is invalid or expired")
		return
	}
	upstreamURL, err := streamRequestURL(r, token, claims)
	if err != nil {
		writeProxyError(w, http.StatusForbidden, "invalid_token", "stream link is invalid or expired")
		return
	}
	p.serveStream(w, r, claims, token, upstreamURL)
}

// streamRequestURL resolves either the token's own URL or, for playlist
// tokens, a relative child path under the playlist's directory.
func streamRequestURL(r *http.Request, token string, claims Claims) (string, error) {
	prefix := "/stream/" + token
	escaped := r.URL.EscapedPath()
	if escaped == prefix || escaped == prefix+"/" {
		return claims.URL, nil
	}
	if !strings.HasPrefix(escaped, prefix+"/") {
		return "", errors.New("request path does not match token")
	}
	if !claims.Playlist {
		return "", errors.New("token does not allow child resources")
	}
	relEsc := strings.TrimPrefix(escaped, prefix+"/")
	if relEsc == "" {
		return claims.URL, nil
	}
	if strings.ContainsAny(relEsc, "\\\r\n\x00") {
		return "", errors.New("invalid child path")
	}
	rel, err := url.Parse(relEsc)
	if err != nil || rel.Scheme != "" || rel.Host != "" || rel.User != nil || rel.Opaque != "" {
		return "", errors.New("invalid child path")
	}
	if strings.HasPrefix(rel.Path, "/") {
		return "", errors.New("invalid child path")
	}
	for _, seg := range strings.Split(rel.Path, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\\\x00\r\n") {
			return "", errors.New("invalid child path")
		}
	}
	tokenURL, err := url.Parse(claims.URL)
	if err != nil {
		return "", errors.New("invalid token url")
	}
	rel.RawQuery = r.URL.RawQuery
	if rel.RawQuery == "" && tokenURL.RawQuery != "" {
		rel.RawQuery = tokenURL.RawQuery
	}
	rel.Fragment = ""
	rel.RawFragment = ""
	resolved := baseDirURL(tokenURL).ResolveReference(rel).String()
	if _, err := httpx.ValidateURL(resolved); err != nil {
		return "", errors.New("invalid child url")
	}
	return resolved, nil
}

func (p *Proxy) serveStream(w http.ResponseWriter, r *http.Request, claims Claims, token, upstreamURL string) {
	method := http.MethodGet
	if r.Method == http.MethodHead {
		method = http.MethodHead
	}
	cut, _ := photoOffset(upstreamURL)
	upReq, err := http.NewRequestWithContext(r.Context(), method, upstreamURL, nil)
	if err != nil {
		writeProxyError(w, http.StatusBadGateway, "upstream_error", "upstream media request failed")
		return
	}
	applyUpstreamHeaders(upReq, claims.Headers)
	if upReq.Header.Get("User-Agent") == "" {
		upReq.Header.Set("User-Agent", httpx.DefaultUserAgent)
	}
	if upReq.Header.Get("Accept") == "" {
		upReq.Header.Set("Accept", "*/*")
	}

	rangeHeader := ""
	if method == http.MethodGet && cut == 0 {
		rangeHeader = strings.TrimSpace(r.Header.Get("Range"))
		if rangeHeader != "" {
			upReq.Header.Set("Range", rangeHeader)
		}
	}

	resp, err := p.client.Do(upReq)
	if err != nil {
		p.logger.Warn("stream upstream request failed", "host", hostOnly(upstreamURL), "error", err)
		writeProxyError(w, http.StatusBadGateway, "upstream_unavailable", "upstream media is unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		p.logger.Warn("stream upstream returned error", "host", hostOnly(upstreamURL), "status", resp.StatusCode)
		writeProxyError(w, http.StatusBadGateway, "upstream_error", "upstream media request failed")
		return
	}

	finalURL := resp.Request.URL
	if c, ok := photoOffset(finalURL.String()); ok {
		cut = c
	}
	if method == http.MethodHead {
		copyStreamHeaders(w.Header(), resp.Header)
		if cut > 0 {
			w.Header().Set("Content-Type", "video/mp2t")
			if resp.ContentLength >= cut {
				w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength-cut, 10))
			} else {
				w.Header().Del("Content-Length")
			}
			w.Header().Del("Content-Range")
			w.Header().Del("Accept-Ranges")
		}
		w.WriteHeader(resp.StatusCode)
		return
	}

	if isPlaylistCandidate(resp.Header.Get("Content-Type"), finalURL, rangeHeader) {
		body, err := readLimited(resp.Body, maxPlaylistBytes)
		if err != nil {
			p.logger.Warn("read playlist failed", "host", finalURL.Host, "error", err)
			writeProxyError(w, http.StatusBadGateway, "upstream_error", "failed to read upstream playlist")
			return
		}
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
		if bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
			rewritten, err := p.rewritePlaylist(body, finalURL, token, claims)
			if err != nil {
				p.logger.Warn("rewrite playlist failed", "host", finalURL.Host, "error", err)
				writeProxyError(w, http.StatusBadGateway, "upstream_error", "failed to rewrite upstream playlist")
				return
			}
			writeManifest(w, "application/vnd.apple.mpegurl; charset=utf-8", rewritten)
			return
		}
		if looksLikeMPD(trimmed) {
			rewritten, err := p.rewriteMPD(body, finalURL, token, claims)
			if err != nil {
				p.logger.Warn("rewrite MPD failed", "host", finalURL.Host, "error", err)
				writeProxyError(w, http.StatusBadGateway, "upstream_error", "failed to rewrite upstream manifest")
				return
			}
			writeManifest(w, dashXMLContentType, rewritten)
			return
		}
		// Upstream declared a manifest path but returned something else; pass
		// the already-buffered body through untouched.
		copyStreamHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}

	if cut > 0 {
		// vidsrc prepends a "photo" to each MPEG-TS segment; strip it before
		// handing the bytes to the player.
		if _, err := io.CopyN(io.Discard, resp.Body, cut); err != nil {
			p.logger.Warn("strip photo prefix failed", "host", finalURL.Host, "error", err)
			writeProxyError(w, http.StatusBadGateway, "upstream_error", "upstream media request failed")
			return
		}
		copyStreamHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Type", "video/mp2t")
		if resp.ContentLength >= cut {
			w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength-cut, 10))
		} else {
			w.Header().Del("Content-Length")
		}
		w.Header().Del("Content-Range")
		w.Header().Del("Accept-Ranges")
		w.WriteHeader(http.StatusOK)
		if err := copyBody(w, resp.Body); err != nil && !errors.Is(err, context.Canceled) {
			p.logger.Debug("stream copy ended", "host", finalURL.Host, "error", err)
		}
		return
	}

	if shouldSniffSegment(resp.Header.Get("Content-Type"), finalURL, method, rangeHeader) {
		reader := bufio.NewReaderSize(resp.Body, 4096)
		prefix, _ := reader.Peek(256)
		if offset, length, ok := pngTSChunk(prefix); ok {
			if _, err := reader.Discard(int(offset)); err != nil {
				p.logger.Warn("skip png prefix failed", "host", finalURL.Host, "error", err)
				writeProxyError(w, http.StatusBadGateway, "upstream_error", "upstream media request failed")
				return
			}
			copyStreamHeaders(w.Header(), resp.Header)
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
			w.Header().Del("Content-Range")
			w.Header().Del("Accept-Ranges")
			w.Header().Del("ETag")
			w.WriteHeader(http.StatusOK)
			if _, err := io.CopyN(w, reader, length); err != nil && !errors.Is(err, context.Canceled) {
				p.logger.Debug("stream copy ended", "host", finalURL.Host, "error", err)
			}
			return
		}
		if len(prefix) > 0 && prefix[0] == 0x47 {
			copyStreamHeaders(w.Header(), resp.Header)
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(resp.StatusCode)
			if err := copyBody(w, reader); err != nil && !errors.Is(err, context.Canceled) {
				p.logger.Debug("stream copy ended", "host", finalURL.Host, "error", err)
			}
			return
		}
		copyStreamHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		if err := copyBody(w, reader); err != nil && !errors.Is(err, context.Canceled) {
			p.logger.Debug("stream copy ended", "host", finalURL.Host, "error", err)
		}
		return
	}

	copyStreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if err := copyBody(w, resp.Body); err != nil && !errors.Is(err, context.Canceled) {
		p.logger.Debug("stream copy ended", "host", finalURL.Host, "error", err)
	}
}

// shouldSniffSegment reports whether a media response may be an image-wrapped
// MPEG-TS segment (Vidrock uses .png/.jpg URLs and image MIME types for TS).
func shouldSniffSegment(contentType string, finalURL *url.URL, method, rangeHeader string) bool {
	if method != http.MethodGet || rangeHeader != "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "image/") {
		return true
	}
	if finalURL == nil {
		return false
	}
	path := strings.ToLower(finalURL.Path)
	return strings.HasSuffix(path, ".jpg") || strings.HasSuffix(path, ".jpeg") || strings.HasSuffix(path, ".png")
}

// pngTSChunk extracts the TS payload range from Vidrock's PNG wrapper: a small
// animated-PNG skeleton whose custom tsDa chunk contains the MPEG-TS bytes.
func pngTSChunk(prefix []byte) (int64, int64, bool) {
	if len(prefix) < len(pngSignature) || !bytes.Equal(prefix[:len(pngSignature)], pngSignature) {
		return 0, 0, false
	}
	offset := int64(len(pngSignature))
	for offset+8 <= int64(len(prefix)) && offset <= 1<<20 {
		i := int(offset)
		length := int64(binary.BigEndian.Uint32(prefix[i : i+4]))
		chunkType := string(prefix[i+4 : i+8])
		dataStart := offset + 8
		if chunkType == "tsDa" {
			if length <= 0 || length > 1<<30 {
				return 0, 0, false
			}
			return dataStart, length, true
		}
		offset = dataStart + length + 4 // data + CRC
	}
	return 0, 0, false
}

// photoOffset returns the number of leading image bytes to strip from a
// vidsrc /staticp/ segment URL, or 0 when the URL is not such a segment.
func photoOffset(rawURL string) (int64, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, false
	}
	m := vidsrcStaticpRE.FindStringSubmatch(u.Path)
	if len(m) != 3 {
		return 0, false
	}
	prefix, err := strconv.ParseInt(m[1][:7], 16, 64)
	if err != nil {
		return 0, false
	}
	suffix, err := strconv.ParseInt(m[2], 16, 64)
	if err != nil {
		return 0, false
	}
	cut := suffix - prefix
	if cut <= 0 || cut >= 50_000_000 {
		return 0, false
	}
	return cut, true
}

// ServeSubtitle handles GET/HEAD /subtitle/{token}: it fetches the upstream
// subtitle (SRT or VTT) and always responds with WebVTT.
func (p *Proxy) ServeSubtitle(w http.ResponseWriter, r *http.Request, token string) {
	claims, err := p.signer.Verify(token, KindSubtitle)
	if err != nil {
		code := "invalid_token"
		if errors.Is(err, ErrExpiredToken) {
			code = "expired_token"
		}
		writeProxyError(w, http.StatusForbidden, code, "subtitle link is invalid or expired")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), subtitleTimeout)
	defer cancel()
	method := http.MethodGet
	if r.Method == http.MethodHead {
		method = http.MethodHead
	}
	req, err := http.NewRequestWithContext(ctx, method, claims.URL, nil)
	if err != nil {
		writeProxyError(w, http.StatusBadGateway, "upstream_error", "upstream subtitle request failed")
		return
	}
	applyUpstreamHeaders(req, claims.Headers)
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", httpx.DefaultUserAgent)
	}
	req.Header.Set("Accept", "*/*")

	resp, err := p.client.Do(req)
	if err != nil {
		p.logger.Warn("subtitle upstream request failed", "host", hostOnly(claims.URL), "error", err)
		writeProxyError(w, http.StatusBadGateway, "upstream_unavailable", "upstream subtitle is unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		p.logger.Warn("subtitle upstream returned error", "host", hostOnly(claims.URL), "status", resp.StatusCode)
		writeProxyError(w, http.StatusBadGateway, "upstream_error", "upstream subtitle request failed")
		return
	}
	body, err := readLimited(resp.Body, maxSubtitleBytes)
	if err != nil {
		p.logger.Warn("read subtitle failed", "host", hostOnly(claims.URL), "error", err)
		writeProxyError(w, http.StatusBadGateway, "upstream_error", "failed to read upstream subtitle")
		return
	}
	vtt, ok := toWebVTT(body)
	if !ok {
		writeProxyError(w, http.StatusBadGateway, "invalid_subtitle", "upstream subtitle is not SRT or WebVTT")
		return
	}

	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(vtt)))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if method != http.MethodHead {
		_, _ = w.Write(vtt)
	}
}

func applyUpstreamHeaders(req *http.Request, headers map[string]string) {
	for name, value := range headers {
		if IsDeniedHeader(name) {
			continue
		}
		req.Header.Set(name, value)
	}
}

var forwardedResponseHeaders = []string{
	"Content-Type",
	"Content-Length",
	"Content-Range",
	"Accept-Ranges",
	"Last-Modified",
	"ETag",
	"Cache-Control",
}

func copyStreamHeaders(dst, src http.Header) {
	for _, name := range forwardedResponseHeaders {
		if value := src.Get(name); value != "" {
			dst.Set(name, value)
		}
	}
}

func copyBody(dst io.Writer, src io.Reader) error {
	buf := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(buf)
	_, err := io.CopyBuffer(dst, src, *buf)
	return err
}

func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, errors.New("upstream response too large")
	}
	return body, nil
}

func isPlaylistCandidate(contentType string, finalURL *url.URL, rangeHeader string) bool {
	if rangeHeader != "" {
		return false
	}
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "mpegurl") || strings.Contains(ct, "dash+xml") || strings.Contains(ct, "text/plain") {
		return true
	}
	if finalURL == nil {
		return false
	}
	path := strings.ToLower(finalURL.Path)
	return strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u") || strings.HasSuffix(path, ".mpd")
}

func looksLikeMPD(body []byte) bool {
	if len(body) > 1024 {
		body = body[:1024]
	}
	return bytes.Contains(bytes.ToLower(body), []byte("<mpd"))
}

func writeManifest(w http.ResponseWriter, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func hostOnly(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Hostname()
	}
	return ""
}

func writeProxyError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

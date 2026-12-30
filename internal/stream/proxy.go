package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/denis156/scraper-difilm/internal/httpx"
)

const (
	maxPlaylistBytes = 2 << 20
	maxSubtitleBytes = 4 << 20
	subtitleTimeout  = 15 * time.Second
)

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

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

// ServeStream handles GET/HEAD /stream/{token}: it verifies the signed claims
// and proxies the upstream response. Range requests are forwarded for MP4;
// HLS playlists are rewritten with fresh signed child URLs.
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
	p.serveStream(w, r, claims)
}

func (p *Proxy) serveStream(w http.ResponseWriter, r *http.Request, claims Claims) {
	method := http.MethodGet
	if r.Method == http.MethodHead {
		method = http.MethodHead
	}
	upReq, err := http.NewRequestWithContext(r.Context(), method, claims.URL, nil)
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
	if method == http.MethodGet {
		rangeHeader = strings.TrimSpace(r.Header.Get("Range"))
		if rangeHeader != "" {
			upReq.Header.Set("Range", rangeHeader)
		}
	}

	resp, err := p.client.Do(upReq)
	if err != nil {
		p.logger.Warn("stream upstream request failed", "host", hostOnly(claims.URL), "error", err)
		writeProxyError(w, http.StatusBadGateway, "upstream_unavailable", "upstream media is unavailable")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		p.logger.Warn("stream upstream returned error", "host", hostOnly(claims.URL), "status", resp.StatusCode)
		writeProxyError(w, http.StatusBadGateway, "upstream_error", "upstream media request failed")
		return
	}

	finalURL := resp.Request.URL
	if method == http.MethodHead {
		copyStreamHeaders(w.Header(), resp.Header)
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
		trimmed := bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
		if bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
			rewritten, err := p.rewritePlaylist(body, finalURL, claims.Headers)
			if err != nil {
				p.logger.Warn("rewrite playlist failed", "host", finalURL.Host, "error", err)
				writeProxyError(w, http.StatusBadGateway, "upstream_error", "failed to rewrite upstream playlist")
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(rewritten)
			return
		}
		// Upstream declared a playlist but returned something else; pass the
		// already-buffered body through untouched.
		copyStreamHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}

	copyStreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if err := copyBody(w, resp.Body); err != nil && !errors.Is(err, context.Canceled) {
		p.logger.Debug("stream copy ended", "host", finalURL.Host, "error", err)
	}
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
	if strings.Contains(strings.ToLower(contentType), "mpegurl") {
		return true
	}
	if finalURL == nil {
		return false
	}
	path := strings.ToLower(finalURL.Path)
	return strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u")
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

// Package stream implements signed, expiring stream/subtitle URLs and the
// proxy that fetches upstream media, rewrites HLS playlists, and converts SRT
// subtitles to WebVTT.
package stream

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/denis156/scraper-difilm/internal/httpx"
)

// Kind identifies what a signed token may be used for.
type Kind string

const (
	// KindStream authorizes GET /stream/{token}.
	KindStream Kind = "stream"
	// KindSubtitle authorizes GET /subtitle/{token}.
	KindSubtitle Kind = "subtitle"
)

var (
	// ErrInvalidToken is returned for malformed, tampered, or wrong-kind tokens.
	ErrInvalidToken = errors.New("invalid token")
	// ErrExpiredToken is returned for tokens past their expiry.
	ErrExpiredToken = errors.New("expired token")
)

const maxTokenLength = 8192

// Claims is the signed payload inside a stream/subtitle token.
type Claims struct {
	Kind     Kind              `json:"k"`
	URL      string            `json:"u"`
	Headers  map[string]string `json:"h,omitempty"`
	Expires  int64             `json:"e"`
	Playlist bool              `json:"pl,omitempty"`
}

// Signer creates and verifies HMAC-SHA256 signed tokens.
type Signer struct {
	key []byte
	now func() time.Time
}

// NewSigner returns a signer using key for HMAC-SHA256.
func NewSigner(key []byte) *Signer {
	k := make([]byte, len(key))
	copy(k, key)
	return &Signer{key: k, now: time.Now}
}

// Sign validates the URL/headers and returns a URL-safe token
// "<base64url(payload)>.<base64url(hmac)>".
func (s *Signer) Sign(kind Kind, rawURL string, headers map[string]string, expires time.Time) (string, error) {
	return s.sign(kind, rawURL, headers, expires, false)
}

// SignPlaylist signs a stream token that may reference relative child
// resources under the playlist's directory (rewritten HLS/DASH playlists).
// Only playlist tokens may carry an upstream Cookie header (Vidlink's CDN
// requires its short-lived edge-cache cookie for playlists and segments).
func (s *Signer) SignPlaylist(rawURL string, headers map[string]string, expires time.Time) (string, error) {
	return s.sign(KindStream, rawURL, headers, expires, true)
}

func (s *Signer) sign(kind Kind, rawURL string, headers map[string]string, expires time.Time, playlist bool) (string, error) {
	if kind != KindStream && kind != KindSubtitle {
		return "", fmt.Errorf("stream: unsupported token kind %q", kind)
	}
	if playlist && kind != KindStream {
		return "", errors.New("stream: playlist tokens must be stream tokens")
	}
	if _, err := httpx.ValidateURL(rawURL); err != nil {
		return "", fmt.Errorf("stream: %w", err)
	}
	if !expires.After(s.now()) {
		return "", errors.New("stream: token expiry must be in the future")
	}
	safeHeaders, err := sanitizeHeaders(headers, playlist)
	if err != nil {
		return "", fmt.Errorf("stream: %w", err)
	}
	payload, err := json.Marshal(Claims{
		Kind:     kind,
		URL:      rawURL,
		Headers:  safeHeaders,
		Expires:  expires.Unix(),
		Playlist: playlist,
	})
	if err != nil {
		return "", fmt.Errorf("stream: encode claims: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

// Verify checks the token signature, kind, expiry, and embedded URL/headers.
func (s *Signer) Verify(token string, want Kind) (Claims, error) {
	if token == "" || len(token) > maxTokenLength {
		return Claims{}, ErrInvalidToken
	}
	encoded, sig, ok := strings.Cut(token, ".")
	if !ok || encoded == "" || sig == "" || strings.Contains(sig, ".") {
		return Claims{}, ErrInvalidToken
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(gotSig) != sha256.Size {
		return Claims{}, ErrInvalidToken
	}
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return Claims{}, ErrInvalidToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Claims{}, ErrInvalidToken
	}
	if claims.Kind != want {
		return Claims{}, ErrInvalidToken
	}
	if claims.Playlist && claims.Kind != KindStream {
		return Claims{}, ErrInvalidToken
	}
	if claims.Expires <= s.now().Unix() {
		return Claims{}, ErrExpiredToken
	}
	if _, err := httpx.ValidateURL(claims.URL); err != nil {
		return Claims{}, ErrInvalidToken
	}
	headers, err := sanitizeHeaders(claims.Headers, claims.Playlist)
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	claims.Headers = headers
	return claims, nil
}

// deniedHeaders are never embedded in tokens or forwarded upstream. The proxy
// controls Range and framing headers itself, and credentials must not appear
// in URLs (claims are signed, not encrypted). Cookie is handled separately:
// only signed playlist tokens may carry it, because Vidlink's CDN requires its
// short-lived edge-cache cookie for HLS/DASH playlists and segments.
var deniedHeaders = map[string]struct{}{
	"Host":                {},
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
	"Content-Length":      {},
	"Range":               {},
	"Accept-Encoding":     {},
	"Authorization":       {},
}

func sanitizeHeaders(in map[string]string, allowCookie bool) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(in))
	for name, value := range in {
		if !validHeaderName(name) {
			return nil, fmt.Errorf("invalid header name %q", name)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return nil, fmt.Errorf("invalid header value for %q", name)
		}
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if _, denied := deniedHeaders[canonical]; denied {
			continue
		}
		if canonical == "Cookie" && !allowCookie {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		out[canonical] = value
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)):
		default:
			return false
		}
	}
	return true
}

// IsDeniedHeader reports whether name is on the proxy's deny list.
func IsDeniedHeader(name string) bool {
	_, ok := deniedHeaders[http.CanonicalHeaderKey(name)]
	return ok
}

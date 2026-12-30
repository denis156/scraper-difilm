package stream

import (
	"net/url"
	"regexp"
	"strings"
	"time"
)

var playlistURIAttr = regexp.MustCompile(`URI="([^"]+)"`)

// rewritePlaylist rewrites every segment, variant, key, and map URI in an HLS
// playlist. References that stay inside the signed playlist's base directory
// become relative paths under the same token; other references get their own
// signed token. Relative references are resolved against base (the final
// upstream playlist URL after redirects).
func (p *Proxy) rewritePlaylist(body []byte, base *url.URL, token string, claims Claims) ([]byte, error) {
	text := strings.TrimPrefix(string(body), "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	expires := p.now().Add(p.streamTTL)

	for i, line := range lines {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if !strings.Contains(line, `URI="`) {
				continue
			}
			lines[i] = playlistURIAttr.ReplaceAllStringFunc(line, func(match string) string {
				parts := playlistURIAttr.FindStringSubmatch(match)
				if len(parts) != 2 {
					return match
				}
				signed, ok := p.proxyRef(parts[1], base, token, claims, expires)
				if !ok {
					return match
				}
				return `URI="` + signed + `"`
			})
			continue
		}
		if signed, ok := p.proxyRef(line, base, token, claims, expires); ok {
			lines[i] = signed
		}
	}

	out := strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
	return []byte(out), nil
}

// proxyRef turns one playlist reference into a proxy URL. Same-origin
// references inside the token's base directory reuse the playlist token
// (keeping tokens small even when every segment needs the CDN cookie); other
// references are signed as their own token.
func (p *Proxy) proxyRef(ref string, base *url.URL, token string, claims Claims, expires time.Time) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", false
	}
	parsed, err := url.Parse(ref)
	if err != nil {
		return "", false
	}
	absolute := base.ResolveReference(parsed)
	if absolute.Scheme != "http" && absolute.Scheme != "https" {
		return "", false
	}
	absolute.Fragment = ""
	absolute.RawFragment = ""
	if tokenURL, err := url.Parse(claims.URL); err == nil && absolute.RawQuery == "" && tokenURL.RawQuery != "" &&
		strings.EqualFold(tokenURL.Scheme, absolute.Scheme) && strings.EqualFold(tokenURL.Host, absolute.Host) {
		absolute.RawQuery = tokenURL.RawQuery
	}

	if claims.Playlist {
		if rel, ok := relativeUnderBase(claims.URL, absolute); ok {
			out := "/stream/" + token + "/" + rel
			if absolute.RawQuery != "" {
				out += "?" + absolute.RawQuery
			}
			return out, true
		}
	}

	childToken, err := p.signer.sign(KindStream, absolute.String(), claims.Headers, expires, claims.Playlist)
	if err != nil {
		return "", false
	}
	return "/stream/" + childToken, true
}

// relativeUnderBase returns abs's path relative to the directory of tokenURL
// when both share scheme/host and abs stays inside that directory.
func relativeUnderBase(tokenRawURL string, abs *url.URL) (string, bool) {
	tokenURL, err := url.Parse(tokenRawURL)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(tokenURL.Scheme, abs.Scheme) || !strings.EqualFold(tokenURL.Host, abs.Host) {
		return "", false
	}
	baseEsc := baseDirURL(tokenURL).EscapedPath()
	absEsc := abs.EscapedPath()
	if !strings.HasPrefix(absEsc, baseEsc) || len(absEsc) <= len(baseEsc) {
		return "", false
	}
	rel := strings.TrimPrefix(absEsc, baseEsc)
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return rel, true
}

// baseDirURL returns the directory URL of u (path ending in "/", no query).
func baseDirURL(u *url.URL) *url.URL {
	dir := *u
	dir.RawQuery = ""
	dir.ForceQuery = false
	dir.Fragment = ""
	dir.RawFragment = ""
	if !strings.HasSuffix(dir.Path, "/") {
		if i := strings.LastIndex(dir.Path, "/"); i >= 0 {
			dir.Path = dir.Path[:i+1]
		} else {
			dir.Path = "/"
		}
	}
	dir.RawPath = ""
	return &dir
}

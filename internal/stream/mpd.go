package stream

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// mpdURLAttr matches URL-bearing MPD attributes and keeps their quote style in
// the submatch. Vidlink's DASH manifests use SegmentTemplate with relative
// initialization/media templates.
var mpdURLAttr = regexp.MustCompile(`(?i)(\b(?:media|initialization|sourceURL|index)\s*=\s*)("([^"]*)"|'([^']*)')`)

const dashXMLContentType = "application/dash+xml; charset=utf-8"

// rewriteMPD rewrites URL references in a DASH MPD so the browser fetches the
// manifest's init/media resources through this proxy with the playlist token.
// Relative SegmentTemplate attributes (including $RepresentationID$ and
// $Number%05d$ placeholders) become relative paths under /stream/{token}/ so
// dash.js can expand them client-side.
func (p *Proxy) rewriteMPD(body []byte, base *url.URL, token string, claims Claims) ([]byte, error) {
	relDir, ok := relativeBaseDir(claims.URL, base)
	if !ok {
		return nil, errors.New("mpd: manifest is outside the signed playlist directory")
	}
	expires := p.now().Add(p.streamTTL)
	prefix := "/stream/" + token + "/" + relDir

	var rewriteErr error
	rewriteValue := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" || rewriteErr != nil {
			return raw
		}
		if strings.Contains(raw, "$") {
			// Template variable; keep it untouched for dash.js to expand.
			if strings.HasPrefix(raw, "/") || strings.Contains(raw, "://") || strings.Contains(raw, "\\") || containsDotSegment(raw) {
				rewriteErr = errors.New("mpd: unsupported template URL")
				return raw
			}
			return xmlEscapeAttr(prefix + raw)
		}
		proxied, ok := p.proxyRef(raw, base, token, claims, expires)
		if !ok {
			return raw
		}
		return xmlEscapeAttr(proxied)
	}

	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		lines[i] = mpdURLAttr.ReplaceAllStringFunc(line, func(match string) string {
			parts := mpdURLAttr.FindStringSubmatch(match)
			if len(parts) < 5 {
				return match
			}
			attrPrefix := parts[1]
			value := parts[3]
			if value == "" {
				value = parts[4]
			}
			value = xmlUnescapeAttr(value)
			return attrPrefix + `"` + rewriteValue(value) + `"`
		})
	}
	if rewriteErr != nil {
		return nil, rewriteErr
	}
	out := strings.Join(lines, "\n")
	return []byte(out), nil
}

// relativeBaseDir returns the directory of base relative to the directory of
// tokenRawURL (both same origin and inside the token directory).
func relativeBaseDir(tokenRawURL string, base *url.URL) (string, bool) {
	tokenURL, err := url.Parse(tokenRawURL)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(tokenURL.Scheme, base.Scheme) || !strings.EqualFold(tokenURL.Host, base.Host) {
		return "", false
	}
	baseEsc := baseDirURL(tokenURL).EscapedPath()
	currentEsc := baseDirURL(base).EscapedPath()
	if !strings.HasPrefix(currentEsc, baseEsc) {
		return "", false
	}
	return strings.TrimPrefix(currentEsc, baseEsc), true
}

func containsDotSegment(raw string) bool {
	rawPath := raw
	if i := strings.IndexAny(rawPath, "?#"); i >= 0 {
		rawPath = rawPath[:i]
	}
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func xmlEscapeAttr(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, `"`, "&quot;")
	return s
}

func xmlUnescapeAttr(s string) string {
	r := strings.NewReplacer(
		"&quot;", `"`,
		"&apos;", "'",
		"&lt;", "<",
		"&gt;", ">",
		"&amp;", "&",
	)
	return r.Replace(s)
}

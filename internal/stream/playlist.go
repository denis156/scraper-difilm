package stream

import (
	"net/url"
	"regexp"
	"strings"
	"time"
)

var playlistURIAttr = regexp.MustCompile(`URI="([^"]+)"`)

// rewritePlaylist rewrites every segment, variant, key, and map URI in an HLS
// playlist to a signed /stream/{token} path. Relative references are resolved
// against base (the final upstream playlist URL after redirects).
func (p *Proxy) rewritePlaylist(body []byte, base *url.URL, headers map[string]string) ([]byte, error) {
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
				signed, ok := p.signPlaylistRef(parts[1], base, headers, expires)
				if !ok {
					return match
				}
				return `URI="` + signed + `"`
			})
			continue
		}
		if signed, ok := p.signPlaylistRef(line, base, headers, expires); ok {
			lines[i] = signed
		}
	}

	out := strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
	return []byte(out), nil
}

func (p *Proxy) signPlaylistRef(ref string, base *url.URL, headers map[string]string, expires time.Time) (string, bool) {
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
	token, err := p.signer.Sign(KindStream, absolute.String(), headers, expires)
	if err != nil {
		return "", false
	}
	return "/stream/" + token, true
}

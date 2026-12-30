package stream

import (
	"errors"
	"strings"
	"time"
)

// Linker signs provider URLs and returns public paths/URLs for them.
type Linker struct {
	signer  *Signer
	baseURL string
	ttl     time.Duration
}

// NewLinker returns a Linker that signs URLs valid for ttl. baseURL may be
// empty, in which case relative paths such as /stream/<token> are returned.
func NewLinker(signer *Signer, baseURL string, ttl time.Duration) *Linker {
	return &Linker{
		signer:  signer,
		baseURL: strings.TrimRight(baseURL, "/"),
		ttl:     ttl,
	}
}

// StreamURL returns a signed URL that proxies rawURL with the given upstream
// request headers.
func (l *Linker) StreamURL(rawURL string, headers map[string]string) (string, error) {
	return l.sign(KindStream, "stream", rawURL, headers)
}

// SubtitleURL returns a signed URL that serves rawURL as WebVTT.
func (l *Linker) SubtitleURL(rawURL string) (string, error) {
	return l.sign(KindSubtitle, "subtitle", rawURL, nil)
}

func (l *Linker) sign(kind Kind, route, rawURL string, headers map[string]string) (string, error) {
	if l.ttl <= 0 {
		return "", errors.New("stream: link ttl must be positive")
	}
	expires := l.signer.now().Add(l.ttl)
	token, err := l.signer.Sign(kind, rawURL, headers, expires)
	if err != nil {
		return "", err
	}
	return l.baseURL + "/" + route + "/" + token, nil
}

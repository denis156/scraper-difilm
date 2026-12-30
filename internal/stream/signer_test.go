package stream

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	s := NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	fixed := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return fixed }
	expires := fixed.Add(time.Hour)

	token, err := s.Sign(KindStream, "https://cdn.example.com/video.mp4?sign=abc", map[string]string{
		"origin":  "https://filmboom.top",
		"referer": "https://filmboom.top/",
		"cookie":  "secret=1",  // denied
		"range":   "bytes=0-1", // denied
	}, expires)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	claims, err := s.Verify(token, KindStream)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.URL != "https://cdn.example.com/video.mp4?sign=abc" {
		t.Errorf("URL = %q", claims.URL)
	}
	if claims.Expires != expires.Unix() {
		t.Errorf("Expires = %d, want %d", claims.Expires, expires.Unix())
	}
	if len(claims.Headers) != 2 || claims.Headers["Origin"] != "https://filmboom.top" || claims.Headers["Referer"] != "https://filmboom.top/" {
		t.Errorf("Headers = %v", claims.Headers)
	}

	if _, err := s.Verify(token, KindSubtitle); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("wrong kind err = %v, want ErrInvalidToken", err)
	}
	tampered := token[:len(token)-1] + "A"
	if _, err := s.Verify(tampered, KindStream); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("tampered err = %v, want ErrInvalidToken", err)
	}
	if _, err := s.Verify("not-a-token", KindStream); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("malformed err = %v, want ErrInvalidToken", err)
	}

	s.now = func() time.Time { return expires }
	if _, err := s.Verify(token, KindStream); !errors.Is(err, ErrExpiredToken) {
		t.Errorf("expired err = %v, want ErrExpiredToken", err)
	}
}

func TestSignPlaylistAllowsCookie(t *testing.T) {
	s := NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	fixed := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return fixed }

	token, err := s.SignPlaylist("https://cdn.example.com/hls/index.m3u8", map[string]string{
		"cookie":  "Edge-Cache-Cookie=abc",
		"referer": "https://cdn.example.com/",
		"range":   "bytes=0-1", // denied
	}, fixed.Add(time.Hour))
	if err != nil {
		t.Fatalf("SignPlaylist: %v", err)
	}
	claims, err := s.Verify(token, KindStream)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !claims.Playlist || claims.Headers["Cookie"] != "Edge-Cache-Cookie=abc" || claims.Headers["Referer"] != "https://cdn.example.com/" {
		t.Errorf("claims = %+v", claims)
	}
	if _, ok := claims.Headers["Range"]; ok {
		t.Errorf("Range header must be denied: %v", claims.Headers)
	}

	// Subtitle tokens can never carry playlist privileges/Cookie.
	if _, err := s.Sign(KindSubtitle, "https://cdn.example.com/sub.srt", map[string]string{"cookie": "x=1"}, fixed.Add(time.Hour)); err != nil {
		t.Fatalf("Sign subtitle: %v", err)
	}
}

func TestSignRejectsInvalidInput(t *testing.T) {
	s := NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	future := time.Now().Add(time.Hour)
	cases := []struct {
		name    string
		url     string
		headers map[string]string
		expires time.Time
	}{
		{"bad scheme", "ftp://example.com/a.mp4", nil, future},
		{"credentials", "https://user:pass@example.com/a.mp4", nil, future},
		{"fragment", "https://example.com/a.mp4#x", nil, future},
		{"localhost", "http://localhost/a.mp4", nil, future},
		{"header injection", "https://example.com/a.mp4", map[string]string{"X-Test": "ok\r\nEvil: 1"}, future},
		{"invalid header name", "https://example.com/a.mp4", map[string]string{"Bad Name": "v"}, future},
		{"past expiry", "https://example.com/a.mp4", nil, time.Now().Add(-time.Second)},
		{"bad kind", "https://example.com/a.mp4", nil, future},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind := KindStream
			if tc.name == "bad kind" {
				kind = Kind("other")
			}
			if _, err := s.Sign(kind, tc.url, tc.headers, tc.expires); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestLinker(t *testing.T) {
	s := NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	fixed := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return fixed }

	linker := NewLinker(s, "https://scraper.example.com/", time.Hour)
	link, err := linker.StreamURL("https://cdn.example.com/a.mp4", map[string]string{"referer": "https://x.test/"})
	if err != nil {
		t.Fatalf("StreamURL: %v", err)
	}
	if !strings.HasPrefix(link, "https://scraper.example.com/stream/") {
		t.Fatalf("link = %q", link)
	}
	claims, err := s.Verify(strings.TrimPrefix(link, "https://scraper.example.com/stream/"), KindStream)
	if err != nil || claims.URL != "https://cdn.example.com/a.mp4" || claims.Expires != fixed.Add(time.Hour).Unix() {
		t.Fatalf("claims = (%+v, %v)", claims, err)
	}

	link, err = linker.SubtitleURL("https://cdn.example.com/sub.srt")
	if err != nil || !strings.HasPrefix(link, "https://scraper.example.com/subtitle/") {
		t.Fatalf("SubtitleURL = (%q, %v)", link, err)
	}

	relative := NewLinker(s, "", time.Hour)
	link, err = relative.StreamURL("https://cdn.example.com/a.mp4", nil)
	if err != nil || !strings.HasPrefix(link, "/stream/") {
		t.Fatalf("relative StreamURL = (%q, %v)", link, err)
	}
}

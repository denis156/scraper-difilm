package httpx

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsPublicIP(t *testing.T) {
	public := []string{"1.1.1.1", "8.8.8.8", "151.101.1.69", "2606:4700:4700::1111", "2a00:1450:4001:828::200e"}
	for _, raw := range public {
		if !IsPublicIP(parseIP(t, raw)) {
			t.Errorf("IsPublicIP(%s) = false, want true", raw)
		}
	}
	blocked := []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.1.1", "100.64.0.1",
		"0.0.0.0", "255.255.255.255", "192.0.2.1", "198.51.100.1", "203.0.113.1", "198.18.0.1",
		"::1", "fc00::1", "fd12::1", "fe80::1", "::", "::ffff:127.0.0.1", "2001:db8::1",
	}
	for _, raw := range blocked {
		if IsPublicIP(parseIP(t, raw)) {
			t.Errorf("IsPublicIP(%s) = true, want false", raw)
		}
	}
}

func parseIP(t *testing.T, raw string) net.IP {
	t.Helper()
	ip := net.ParseIP(raw)
	if ip == nil {
		t.Fatalf("bad test IP %q", raw)
	}
	return ip
}

func TestValidateURL(t *testing.T) {
	valid := []string{
		"https://cdn.example.com/path/master.m3u8?sign=abc",
		"http://example.com/video.mp4",
	}
	for _, raw := range valid {
		if _, err := ValidateURL(raw); err != nil {
			t.Errorf("ValidateURL(%q) error = %v", raw, err)
		}
	}
	invalid := []string{
		"",
		"ftp://example.com/file.mp4",
		"file:///etc/passwd",
		"https://user:pass@example.com/file.mp4",
		"https://example.com/file.mp4#frag",
		"https:///missing-host",
		"http://localhost:8080/secret",
		"http://foo.localhost/secret",
		"javascript:alert(1)",
	}
	for _, raw := range invalid {
		if _, err := ValidateURL(raw); err == nil {
			t.Errorf("ValidateURL(%q) error = nil, want error", raw)
		}
	}
}

func TestNewClientBlocksLoopback(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("should not be reachable"))
	}))
	defer upstream.Close()

	_, err := NewClient().Get(upstream.URL)
	if err == nil {
		t.Fatal("expected loopback request to be blocked")
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("error = %v, want ErrBlockedAddress", err)
	}
}

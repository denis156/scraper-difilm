// Package httpx provides the outbound HTTP client used by providers and the
// stream proxy. It blocks connections to private/link-local addresses (SSRF
// protection) while still honoring the standard proxy environment variables.
package httpx

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// DefaultUserAgent is sent to upstream hosts when a request does not specify
// its own User-Agent.
const DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/137.0.0.0 Safari/537.36"

// ErrBlockedAddress is returned when an outbound dial targets an address that
// is not publicly routable.
var ErrBlockedAddress = errors.New("outbound connection to non-public address blocked")

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("2001:db8::/32"), // documentation
	netip.MustParsePrefix("100::/64"),      // discard-only
	netip.MustParsePrefix("64:ff9b::/96"),  // NAT64 well-known (could map private v4)
}

// ValidateURL checks that raw is an absolute http(s) URL with a host, no
// credentials, and no fragment. It does not resolve DNS; the dialer enforces
// the public-address policy at connection time.
func ValidateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("url scheme must be http or https")
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("url host is required")
	}
	if u.User != nil {
		return nil, errors.New("url credentials are not allowed")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("url fragments are not allowed")
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, ErrBlockedAddress
	}
	return u, nil
}

// IsPublicIP reports whether ip is a publicly routable unicast address.
func IsPublicIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return isPublicAddr(addr.Unmap())
}

func isPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	if addr.Is4() {
		b := addr.As4()
		switch {
		case b[0] == 0: // 0.0.0.0/8
			return false
		case b[0] == 100 && b[1]&0xc0 == 64: // 100.64.0.0/10 CGNAT
			return false
		case b[0] == 192 && b[1] == 0 && b[2] == 0: // 192.0.0.0/24
			return false
		case b[0] == 192 && b[1] == 0 && b[2] == 2: // TEST-NET-1
			return false
		case b[0] == 198 && (b[1] == 18 || b[1] == 19): // benchmarking
			return false
		case b[0] == 198 && b[1] == 51 && b[2] == 100: // TEST-NET-2
			return false
		case b[0] == 203 && b[1] == 0 && b[2] == 113: // TEST-NET-3
			return false
		case b[0] >= 240: // reserved / broadcast
			return false
		}
		return true
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func dialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBlockedAddress, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !IsPublicIP(ip) {
		return ErrBlockedAddress
	}
	return nil
}

// NewClient returns the outbound client used in production. It has no overall
// timeout so media responses can stream for hours, but applies strict dial, TLS,
// and response-header timeouts. Redirects are limited to 5 hops and must stay on
// http(s).
func NewClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   dialControl,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("redirect to non-http(s) scheme blocked")
			}
			return nil
		},
	}
}

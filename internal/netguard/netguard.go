// Package netguard builds HTTP clients for calling addresses that clients
// give us (their OTP endpoints and webhook URLs). Those addresses are
// untrusted, so the client refuses to connect to private, loopback,
// link-local (including the cloud metadata service at 169.254.169.254),
// multicast and other special-purpose ranges.
//
// The check runs on the resolved IP at connection time, inside the dialer,
// so DNS tricks (a public name that resolves to a private address, or that
// changes between check and connect) cannot get around it. Redirects are
// not followed.
package netguard

import (
	"context"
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

// ErrBlockedAddress is returned when a target resolves to a forbidden range.
var ErrBlockedAddress = errors.New("target address is not allowed")

// ErrBadURL is returned for URLs that fail validation before any connection.
var ErrBadURL = errors.New("target URL is not allowed")

// Options control the guard. The zero value is the safe production setting.
type Options struct {
	// AllowPrivate permits private and loopback targets and plain http.
	// Only for local development and tests; never set it in production.
	AllowPrivate bool
	// Timeout for the whole request. Defaults to 10 seconds.
	Timeout time.Duration
}

var blocked = mustPrefixes(
	"0.0.0.0/8",       // "this network"
	"10.0.0.0/8",      // private
	"100.64.0.0/10",   // carrier-grade NAT
	"127.0.0.0/8",     // loopback
	"169.254.0.0/16",  // link-local, cloud metadata
	"172.16.0.0/12",   // private
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // documentation
	"192.88.99.0/24",  // deprecated 6to4 relay anycast
	"192.168.0.0/16",  // private
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"224.0.0.0/4",     // multicast
	"240.0.0.0/4",     // reserved, broadcast
	"::/128",          // unspecified
	"::1/128",         // loopback
	"::/96",           // deprecated IPv4-compatible (::a.b.c.d)
	"::ffff:0:0:0/96", // IPv4-translated
	"64:ff9b::/96",    // NAT64, can map to private IPv4
	"64:ff9b:1::/48",  // local-use NAT64
	"100::/64",        // discard
	"2001::/23",       // IETF protocol assignments (incl. Teredo)
	"2001:db8::/32",   // documentation
	"2002::/16",       // 6to4, can embed private IPv4
	"fc00::/7",        // unique local
	"fe80::/10",       // link-local
	"ff00::/8",        // multicast
)

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(cidrs))
	for i, c := range cidrs {
		out[i] = netip.MustParsePrefix(c)
	}
	return out
}

// IsBlocked reports whether an IP address is in a forbidden range.
func IsBlocked(ip netip.Addr) bool {
	ip = ip.Unmap() // treat ::ffff:10.0.0.1 as 10.0.0.1
	if !ip.IsValid() {
		return true
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// ValidateURL checks a URL before it is stored. It does not resolve DNS;
// the dialer enforces addresses at connection time.
func ValidateURL(raw string, opts Options) (*url.URL, error) {
	if len(raw) > 2048 {
		return nil, fmt.Errorf("%w: too long", ErrBadURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadURL, err)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && opts.AllowPrivate:
	default:
		return nil, fmt.Errorf("%w: scheme must be https", ErrBadURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: credentials in URL", ErrBadURL)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrBadURL)
	}
	if p := u.Port(); p != "" && p != "443" && p != "8443" && !opts.AllowPrivate {
		return nil, fmt.Errorf("%w: only ports 443 and 8443 are allowed", ErrBadURL)
	}
	if !opts.AllowPrivate {
		if ip, err := netip.ParseAddr(host); err == nil && IsBlocked(ip) {
			return nil, ErrBlockedAddress
		}
		lower := strings.ToLower(host)
		if lower == "localhost" || strings.HasSuffix(lower, ".localhost") ||
			strings.HasSuffix(lower, ".internal") || strings.HasSuffix(lower, ".local") {
			return nil, ErrBlockedAddress
		}
	}
	return u, nil
}

// NewClient returns an HTTP client that enforces the guard on every
// connection and never follows redirects.
func NewClient(opts Options) *http.Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialer := &net.Dialer{
		Timeout: 5 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			if opts.AllowPrivate {
				return nil
			}
			ap, err := netip.ParseAddrPort(address)
			if err != nil || IsBlocked(ap.Addr()) {
				return ErrBlockedAddress
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil, // never route untrusted targets through a proxy
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          50,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Do validates the request URL and sends it with the guarded client.
func Do(ctx context.Context, c *http.Client, req *http.Request, opts Options) (*http.Response, error) {
	if _, err := ValidateURL(req.URL.String(), opts); err != nil {
		return nil, err
	}
	// The URL was validated above and the client's dialer blocks internal
	// addresses, which is exactly the protection the linter asks for.
	return c.Do(req.WithContext(ctx)) //nolint:gosec // guarded client, see package doc
}

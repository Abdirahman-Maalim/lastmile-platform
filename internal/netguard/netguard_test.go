package netguard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestIsBlocked(t *testing.T) {
	blockedAddrs := []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "::1", "fe80::1", "fd00::1", "::ffff:10.0.0.1",
		"::ffff:169.254.169.254", "224.0.0.1", "2002:a00:1::", "::7f00:1", "::ffff:0:a00:1", "192.88.99.1",
	}
	for _, s := range blockedAddrs {
		if !IsBlocked(netip.MustParseAddr(s)) {
			t.Errorf("%s should be blocked", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "41.90.64.1", "2a00:1450:4001::1"} {
		if IsBlocked(netip.MustParseAddr(s)) {
			t.Errorf("%s should be allowed", s)
		}
	}
}

func TestValidateURL(t *testing.T) {
	bad := []string{
		"http://example.com/otp",
		"https://user:pass@example.com/",
		"https://127.0.0.1/",
		"https://[::1]/",
		"https://169.254.169.254/latest/meta-data/",
		"https://localhost/",
		"https://metadata.google.internal/",
		"https://example.com:22/",
		"ftp://example.com/",
		"https:///nohost",
	}
	for _, u := range bad {
		if _, err := ValidateURL(u, Options{}); err == nil {
			t.Errorf("%q should be rejected", u)
		}
	}
	for _, u := range []string{"https://api.example.co.ke/otp", "https://example.com:8443/hook"} {
		if _, err := ValidateURL(u, Options{}); err != nil {
			t.Errorf("%q should be accepted: %v", u, err)
		}
	}
}

// A guarded client must refuse to connect to a loopback server even when
// the URL check is skipped (as with a DNS name resolving to 127.0.0.1).
func TestClientRefusesLoopbackAtDial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	c := NewClient(Options{})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected the dial to be blocked")
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress, got %v", err)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
	}))
	defer srv.Close()
	c := NewClient(Options{AllowPrivate: true})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect was followed: status %d", resp.StatusCode)
	}
}

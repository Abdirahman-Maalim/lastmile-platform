package httpx

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestClientIPIgnoresHeadersFromUntrustedPeers(t *testing.T) {
	res := IPResolver{Trusted: []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")}}

	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.9:5555"
	r.Header.Set("CF-Connecting-IP", "1.2.3.4")
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := res.ClientIP(r).String(); got != "203.0.113.9" {
		t.Fatalf("forged header trusted from untrusted peer: %s", got)
	}

	r.RemoteAddr = "172.18.0.5:5555"
	if got := res.ClientIP(r).String(); got != "1.2.3.4" {
		t.Fatalf("CF-Connecting-IP from our proxy not used: %s", got)
	}

	r.Header.Del("CF-Connecting-IP")
	r.Header.Set("X-Forwarded-For", "9.9.9.9, 5.6.7.8, 172.18.0.7")
	if got := res.ClientIP(r).String(); got != "5.6.7.8" {
		t.Fatalf("X-Forwarded-For walk wrong: %s", got)
	}
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(60) // 1 per second, burst 15
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	for i := 0; i < 15; i++ {
		if !l.Allow("k") {
			t.Fatalf("request %d should pass", i)
		}
	}
	if l.Allow("k") {
		t.Fatal("burst exceeded but allowed")
	}
	if !l.Allow("other") {
		t.Fatal("keys are not independent")
	}
	now = now.Add(2 * time.Second)
	first, second, third := l.Allow("k"), l.Allow("k"), l.Allow("k")
	if !first || !second || third {
		t.Fatal("refill rate wrong")
	}
}

func TestDecodeJSONIsStrict(t *testing.T) {
	type in struct {
		Name string `json:"name"`
	}
	cases := map[string]bool{
		`{"name":"a"}`:         true,
		`{"name":"a","x":1}`:   false,
		`{"name":"a"} {"x":1}`: false,
		`not json`:             false,
		`{"name":"` + strings.Repeat("a", MaxBodyBytes) + `"}`: false,
	}
	for body, ok := range cases {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		var v in
		err := DecodeJSON(httptest.NewRecorder(), r, &v)
		if (err == nil) != ok {
			t.Errorf("body %.30q: err=%v, want ok=%v", body, err, ok)
		}
	}
}

func TestBearerToken(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	if _, ok := BearerToken(r); ok {
		t.Fatal("no header should fail")
	}
	r.Header.Set("Authorization", "bearer abc")
	if tok, ok := BearerToken(r); !ok || tok != "abc" {
		t.Fatal("case-insensitive scheme not accepted")
	}
}

func TestRecover(t *testing.T) {
	h := Recover(discardLogger(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("panic not hidden: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLimiterIsBounded(t *testing.T) {
	l := NewLimiter(60)
	l.maxKeys = 3
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	for _, k := range []string{"a", "b", "c"} {
		l.Allow(k)
	}
	if l.Allow("d") {
		t.Fatal("new key admitted beyond the cap")
	}
	// After the buckets refill and a sweep runs, room returns.
	now = now.Add(2 * time.Minute)
	if !l.Allow("d") {
		t.Fatal("cap not released after sweep")
	}
}

func TestIPKey(t *testing.T) {
	a := IPKey(netip.MustParseAddr("2001:db8:1:2:aaaa::1"))
	b := IPKey(netip.MustParseAddr("2001:db8:1:2:bbbb::9"))
	if a != b || a != "2001:db8:1:2::/64" {
		t.Fatalf("IPv6 not grouped by /64: %s %s", a, b)
	}
	if IPKey(netip.MustParseAddr("::ffff:1.2.3.4")) != "1.2.3.4" {
		t.Fatal("IPv4-mapped not unmapped")
	}
}

func TestXFFJoinsHeaderLines(t *testing.T) {
	res := IPResolver{Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.2:1"
	r.Header.Add("X-Forwarded-For", "6.6.6.6") // spoofed by the caller
	r.Header.Add("X-Forwarded-For", "5.5.5.5") // added by our proxy
	if got := res.ClientIP(r).String(); got != "5.5.5.5" {
		t.Fatalf("got %s, want 5.5.5.5", got)
	}
}

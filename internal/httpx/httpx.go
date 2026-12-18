// Package httpx has the shared HTTP plumbing: strict JSON in and out,
// consistent error bodies, the real client IP behind Cloudflare, rate
// limiting, security headers and access logs.
package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// MaxBodyBytes caps every request body.
const MaxBodyBytes = 1 << 20 // 1 MiB

// ErrContentType is returned when a request body is not labelled as JSON.
var ErrContentType = errors.New("send the body as JSON with the header Content-Type: application/json")

// DecodeJSON reads a JSON body strictly: unknown fields and trailing data
// are rejected, and the body size is capped.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		return ErrContentType
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errors.New("request body too large")
		}
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON: unexpected data after the object")
	}
	return nil
}

// WriteJSON writes v with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Error is the body of every error response.
type Error struct {
	Error string `json:"error"`
}

// WriteError writes a JSON error. Messages must be safe to show a caller:
// never pass internal error text here.
func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, Error{Error: msg})
}

// Internal logs the real error and returns a generic 500 to the caller.
func Internal(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	log.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "err", err)
	WriteError(w, http.StatusInternalServerError, "internal error")
}

// Real client IP -------------------------------------------------------

// IPResolver finds the caller's address. Proxy headers are trusted only
// when the direct peer is one of our own proxies (for example the
// cloudflared container); otherwise anyone could forge them.
type IPResolver struct {
	Trusted []netip.Prefix
}

// ClientIP returns the caller's IP address.
func (res IPResolver) ClientIP(r *http.Request) netip.Addr {
	peer := peerAddr(r)
	if !res.trusted(peer) {
		return peer
	}
	if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); v != "" {
		if ip, err := netip.ParseAddr(v); err == nil {
			return ip.Unmap()
		}
	}
	// Walk X-Forwarded-For from the right, skipping our own proxies. All
	// header lines are joined, in case a proxy added a line of its own.
	if xff := strings.Join(r.Header.Values("X-Forwarded-For"), ","); xff != "" {
		hops := strings.Split(xff, ",")
		for i := len(hops) - 1; i >= 0; i-- {
			ip, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
				break
			}
			ip = ip.Unmap()
			if !res.trusted(ip) {
				return ip
			}
		}
	}
	return peer
}

func (res IPResolver) trusted(ip netip.Addr) bool {
	for _, p := range res.Trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func peerAddr(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return ip.Unmap()
}

// Rate limiting --------------------------------------------------------

// Limiter is an in-memory token bucket per key. It suits a single server;
// several servers would each allow the full rate.
//
// Memory is bounded: idle buckets are swept at most once a minute, and when
// MaxKeys buckets are live, new keys are refused until the next sweep. Keys
// that come from client IPs should go through IPKey, so one IPv6 network
// cannot fill the table by rotating addresses.
type Limiter struct {
	mu        sync.Mutex
	rate      float64 // tokens per second
	burst     float64
	buckets   map[string]*bucket
	lastSweep time.Time
	maxKeys   int
	now       func() time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// DefaultMaxKeys bounds the bucket table.
const DefaultMaxKeys = 50000

// NewLimiter allows perMinute requests per key, with bursts up to perMinute/4
// (at least 5).
func NewLimiter(perMinute int) *Limiter {
	burst := float64(perMinute) / 4
	if burst < 5 {
		burst = 5
	}
	return &Limiter{
		rate:    float64(perMinute) / 60,
		burst:   burst,
		buckets: map[string]*bucket{},
		maxKeys: DefaultMaxKeys,
		now:     time.Now,
	}
}

// Allow reports whether a request for key may proceed.
func (l *Limiter) Allow(key string) bool { return l.AllowN(key, 1) }

// Exhausted reports, without using a token, whether key is out of tokens.
// It lets callers refuse early, before doing expensive work.
func (l *Limiter) Exhausted(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		return false
	}
	return b.tokens+l.now().Sub(b.last).Seconds()*l.rate < 1
}

// AllowN reports whether n units for key may proceed, and uses them if so.
func (l *Limiter) AllowN(key string, n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastSweep) > time.Minute {
		l.sweepLocked(now)
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys {
			return false
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * l.rate
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < float64(n) {
		return false
	}
	b.tokens -= float64(n)
	return true
}

// NewLimiterBurst is NewLimiter with an explicit burst size.
func NewLimiterBurst(perMinute, burst int) *Limiter {
	l := NewLimiter(perMinute)
	l.burst = float64(burst)
	return l
}

// sweepLocked drops buckets that have fully refilled; they hold no state.
func (l *Limiter) sweepLocked(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// IPKey turns a client IP into a rate-limit key: the address itself for
// IPv4, and its /64 network for IPv6 (one customer usually has a whole /64).
func IPKey(ip netip.Addr) string {
	ip = ip.Unmap()
	if ip.Is6() {
		p, err := ip.Prefix(64)
		if err == nil {
			return p.String()
		}
	}
	return ip.String()
}

// Middleware -----------------------------------------------------------

// SecurityHeaders adds headers suitable for a JSON API.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("Cache-Control", "no-store")
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// AccessLog logs one line per request. It records the path pattern, not
// the raw URL, so query strings never reach the logs.
func AccessLog(log *slog.Logger, ips IPResolver, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		pattern := r.Pattern
		if pattern == "" {
			pattern = "unmatched"
		}
		log.InfoContext(r.Context(), "http",
			"method", r.Method,
			"route", pattern,
			"status", rec.status,
			"ms", time.Since(start).Milliseconds(),
			"ip", ips.ClientIP(r).String(),
		)
	})
}

// Recover turns a panic into a 500 instead of killing the connection.
func Recover(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				log.ErrorContext(r.Context(), "panic in handler", "path", r.URL.Path, "panic", fmt.Sprint(v))
				WriteError(w, http.StatusInternalServerError, "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// BearerToken extracts the token from an Authorization header.
func BearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if len(h) <= len(p) || !strings.EqualFold(h[:len(p)], p) {
		return "", false
	}
	return strings.TrimSpace(h[len(p):]), true
}

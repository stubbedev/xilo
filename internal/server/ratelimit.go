package server

import (
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/xilo/internal/api"
)

// attemptLimiter throttles password attempts per key: the client's network
// for a sign-in, the account for a step-up inside a session. bcrypt costs
// ~100ms of CPU per attempt, so an unthrottled /admin/login is a free
// CPU-exhaustion vector (and a brute-force one). Token bucket: burst of 5,
// one token back every 10s, entries pruned lazily.
type attemptLimiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	now     func() time.Time // test seam
}

type bucket struct {
	tokens float64
	last   time.Time
}

const (
	attemptBurst  = 10
	attemptRefill = 10 * time.Second // one attempt back per this interval
)

func newAttemptLimiter() *attemptLimiter {
	return &attemptLimiter{buckets: map[string]*bucket{}, now: time.Now}
}

// allow reports whether key may make an attempt now, consuming a token if so.
func (l *attemptLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	// Lazy prune: full buckets carry no state worth keeping.
	if len(l.buckets) > 4096 {
		for k, b := range l.buckets {
			if now.Sub(b.last) > attemptBurst*attemptRefill {
				delete(l.buckets, k)
			}
		}
	}

	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: attemptBurst, last: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Seconds() / attemptRefill.Seconds()
	if b.tokens > attemptBurst {
		b.tokens = attemptBurst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (s *Server) allowLogin(r *http.Request) bool {
	if s.logins.allow(limiterKey(s.clientIP(r))) {
		return true
	}
	s.metrics.authFailures.Add(1)
	return false
}

// limiterKey folds an IPv6 address into its /64, the smallest block a single
// subscriber is handed: per address, one client would own 2^64 buckets.
func limiterKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
}

// clientIP extracts the real client IP for rate limiting and activities.
// Forwarding headers are honored only when the direct peer is in one of the
// proxy networks (trusted_proxies, by default every local one: a reverse proxy
// colocated with xilo). A client connecting directly from elsewhere can't forge
// its IP: its headers are ignored and rate limiting keys on the socket peer.
//
// The trusted proxy APPENDS the real client as the Nth-from-last entry of
// X-Forwarded-For (nginx's proxy_add_x_forwarded_for and equivalents), so we
// index from the right by TrustedProxyHops. The leftmost entries are
// client-supplied and MUST NOT be trusted — reading them lets an attacker set
// X-Forwarded-For: <random> per request and rotate past the rate limiter.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	hops := s.cfg.TrustedProxyHops
	if hops < 0 {
		return host // proxy trust disabled: always key on the socket peer
	}
	if hops == 0 {
		hops = 1 // default: one colocated reverse proxy
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !slices.ContainsFunc(s.cfg.ProxyNetworks(), func(p netip.Prefix) bool { return p.Contains(peer.Unmap().WithZone("")) }) {
		return host
	}
	if xff := r.Header.Get(api.HeaderForwardedFor); xff != "" {
		parts := strings.Split(xff, ",")
		// The entry our own proxy wrote sits hops from the right.
		if idx := len(parts) - hops; idx >= 0 && idx < len(parts) {
			if ip, ok := forwardedAddr(parts[idx]); ok {
				return ip
			}
		}
	}
	// Fallback: X-Real-IP, which the trusted proxy must OVERWRITE (not pass
	// through) for this to be safe. Single-valued, so it can't be hop-indexed.
	if ip, ok := forwardedAddr(r.Header.Get(api.HeaderRealIP)); ok {
		return ip
	}
	return host
}

// forwardedAddr reads one forwarded entry, which some proxies write with a port.
func forwardedAddr(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if addr, err := netip.ParseAddr(v); err == nil {
		return addr.String(), true
	}
	if ap, err := netip.ParseAddrPort(v); err == nil {
		return ap.Addr().String(), true
	}
	return "", false
}

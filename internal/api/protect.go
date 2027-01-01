package api

import (
	"container/list"
	"crypto/subtle"
	"errors"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	apiResponse "github.com/ky0ryu/video-upload-service/internal/response"
)

// ingestBurst is how many uploads one client may start at once before
// INGEST_RATE_RPS takes over as the sustained rate.
const ingestBurst = 5

// maxTrackedClients caps the throttle table, so spraying source addresses cannot
// turn the table itself into the outage.
const maxTrackedClients = 10_000

// requireToken guards the one endpoint that spends disk and a worker lane. An
// unconfigured token fails closed: 503 rather than anonymous ingest.
func requireToken(token string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if token == "" {
			c.Error(apiResponse.ServiceUnavailable(errors.New("INGEST_TOKEN is not set")))
			c.Abort()
			return
		}

		scheme, provided, ok := strings.Cut(c.GetHeader("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") ||
			subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			c.Header("WWW-Authenticate", `Bearer realm="upload"`)
			c.Error(apiResponse.Unauthorized(errors.New("a bearer token is required")))
			c.Abort()
			return
		}

		c.Next()
	}
}

// rateLimit caps ingest at rps requests per second per client, with a burst.
func rateLimit(rps float64) gin.HandlerFunc {
	lim := newLimiter(rps, ingestBurst, maxTrackedClients)

	return func(c *gin.Context) {
		allowed, retryAfter := lim.allow(clientKey(c.ClientIP()), time.Now())
		if allowed {
			c.Next()
			return
		}

		c.Header("Retry-After", strconv.Itoa(int(math.Ceil(retryAfter.Seconds()))))
		c.Error(apiResponse.TooManyRequests(errors.New("ingest rate limit exceeded")))
		c.Abort()
	}
}

// limiter holds one token bucket per client key. The table is capped and evicted
// least-recently-seen first.
type limiter struct {
	mu      sync.Mutex
	rps     float64
	burst   float64
	max     int
	buckets map[string]*bucket
	seen    *list.List // most recently seen first
}

type bucket struct {
	key    string
	tokens float64
	at     time.Time
	elem   *list.Element
}

func newLimiter(rps float64, burst, max int) *limiter {
	return &limiter{
		rps:     rps,
		burst:   float64(burst),
		max:     max,
		buckets: make(map[string]*bucket),
		seen:    list.New(),
	}
}

// allow spends one token for key, reporting how long to wait for the next one.
func (l *limiter) allow(key string, now time.Time) (bool, time.Duration) {
	if l.rps <= 0 {
		return true, 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		for len(l.buckets) >= l.max {
			oldest := l.seen.Back()
			if oldest == nil {
				break
			}
			l.seen.Remove(oldest)
			delete(l.buckets, oldest.Value.(*bucket).key)
		}

		b = &bucket{key: key, tokens: l.burst, at: now}
		b.elem = l.seen.PushFront(b)
		l.buckets[key] = b
	} else {
		b.tokens = min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.rps)
		b.at = now
		l.seen.MoveToFront(b.elem)
	}

	if b.tokens < 1 {
		return false, time.Duration((1 - b.tokens) / l.rps * float64(time.Second))
	}
	b.tokens--
	return true, 0
}

// clientKey folds an address to what the throttle charges: an IPv4 address, or the
// /64 an IPv6 address sits in, so a client handed a whole subnet cannot buy a fresh
// bucket per address.
func clientKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}

	addr = addr.Unmap()
	if !addr.Is6() {
		return addr.String()
	}

	parts := addr.As16()
	for i := 8; i < 16; i++ {
		parts[i] = 0
	}
	return netip.PrefixFrom(netip.AddrFrom16(parts), 64).Masked().Addr().String()
}

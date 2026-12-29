package engine

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// IsRetryableHTTPStatus reports whether an HTTP status code represents a transient failure
// eligible for retry (408 Request Timeout, 429 Too Many Requests, or 5xx Server Error).
func IsRetryableHTTPStatus(statusCode int) bool {
	return statusCode == http.StatusRequestTimeout ||
		statusCode == http.StatusTooManyRequests ||
		statusCode >= 500
}

// ParseRetryAfter parses an RFC 9110 Retry-After header (delta-seconds or HTTP-date)
// and clamps it to [0, 30s] so a hostile server cannot stall workers indefinitely.
func ParseRetryAfter(h http.Header) (time.Duration, bool) {
	if h == nil {
		return 0, false
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0, false
	}
	const maxRetryAfter = 30 * time.Second
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0, true
		}
		// Clamp before multiplying by time.Second to prevent signed int64 overflow on large values (R14-17).
		if secs >= 30 {
			return maxRetryAfter, true
		}
		return time.Duration(secs) * time.Second, true
	} else if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(raw, "-") {
			return 0, true
		}
		return maxRetryAfter, true
	}
	if ts, err := http.ParseTime(raw); err == nil {
		d := time.Until(ts)
		if d <= 0 {
			return 0, true
		}
		if d > maxRetryAfter {
			d = maxRetryAfter
		}
		return d, true
	}
	return 0, false
}

// BackoffSleep sleeps for a jittered exponential backoff duration (or Retry-After if larger)
// and aborts promptly if ctx is canceled.
func BackoffSleep(ctx context.Context, attempt int, retryAfter time.Duration) error {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 4 {
		attempt = 4
	}
	base := time.Duration(500*(1<<attempt)) * time.Millisecond // 0.5s, 1s, 2s, 4s, 8s
	// Apply +/-20% jitter to prevent thundering herd across concurrent workers.
	jitterSpan := int64(base / 5)
	if jitterSpan > 0 {
		delta := rand.Int64N(jitterSpan*2+1) - jitterSpan
		base += time.Duration(delta)
	}
	wait := base
	if retryAfter > wait {
		wait = retryAfter
	}
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

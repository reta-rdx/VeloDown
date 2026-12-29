package engine

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// MinSharedLimiterBurst guarantees any *rate.Limiter shared with anacrolix/torrent maintains
// a burst >= 1 MiB (matching MaxAllocPeerRequestDataPerConn = 1<<20 and exceeding 128 KiB peer/webseed
// read buffers) so ReserveN never returns !OK() or panics when rate limits are lowered mid-transfer (R14-01).
const MinSharedLimiterBurst = 1 << 20

// ComputeLimiterBurst returns the canonical token-bucket burst size (>= 1 MiB) for a bytes/sec rate limit.
func ComputeLimiterBurst(bytesPerSec int64) int {
	if bytesPerSec <= 0 {
		return MinSharedLimiterBurst
	}
	const maxBurst = 4 * 1024 * 1024
	div := bytesPerSec / 4
	if div < MinSharedLimiterBurst {
		return MinSharedLimiterBurst
	}
	if div > maxBurst {
		return maxBurst
	}
	return int(div)
}

// ComputeWaitSlice returns the per-WaitN pacing slice size used by HTTP and HLS stream workers
// so low speed limits pace smoothly even while the underlying *rate.Limiter burst stays >= 1 MiB.
func ComputeWaitSlice(bytesPerSec int64) int {
	if bytesPerSec <= 0 {
		return MinSharedLimiterBurst
	}
	const (
		minSlice = 16 * 1024
		maxSlice = 4 * 1024 * 1024
	)
	div := bytesPerSec / 4
	if div < minSlice {
		return minSlice
	}
	if div > maxSlice {
		return maxSlice
	}
	return int(div)
}

func clampPositiveTokensToSlice(l *rate.Limiter, bytesPerSec int64, now time.Time) {
	if l == nil || bytesPerSec <= 0 {
		return
	}
	target := ComputeWaitSlice(bytesPerSec)
	if cur := int(l.TokensAt(now)); cur > target {
		// Drain excess pre-filled tokens down to one pacing slice via AllowN without lowering Burst()
		// (preserving Burst >= 1 MiB for anacrolix/torrent while preventing a free 1..4 MiB initial spike).
		l.AllowN(now, cur-target)
	}
}

// ApplyRateLimit applies a bytes/sec limit (<= 0 means unlimited) to a *rate.Limiter while
// preserving Burst >= MinSharedLimiterBurst and ordering burst increases before limit reductions.
func ApplyRateLimit(l *rate.Limiter, bytesPerSec int64) {
	if l == nil {
		return
	}
	if bytesPerSec <= 0 {
		if l.Burst() < MinSharedLimiterBurst {
			l.SetBurst(MinSharedLimiterBurst)
		}
		l.SetLimit(rate.Inf)
		l.SetBurst(MinSharedLimiterBurst)
		return
	}
	now := time.Now()
	nextBurst := ComputeLimiterBurst(bytesPerSec)
	if nextBurst > l.Burst() {
		l.SetBurstAt(now, nextBurst)
		l.SetLimitAt(now, rate.Limit(bytesPerSec))
	} else {
		l.SetLimitAt(now, rate.Limit(bytesPerSec))
		l.SetBurstAt(now, nextBurst)
	}
	clampPositiveTokensToSlice(l, bytesPerSec, now)
}

// resetRateLimitDebtLocked clears accumulated negative token debt in-place (preserving the shared
// *rate.Limiter pointer) whenever a limit is raised or removed, avoiding LIFO Reservation.Cancel()
// zero-refund debt compounding across concurrent workers (R14-11).
func resetRateLimitDebtLocked(l *rate.Limiter, bytesPerSec int64) {
	if l == nil {
		return
	}
	now := time.Now()
	t0 := now.Add(-time.Millisecond)
	if bytesPerSec <= 0 {
		l.SetBurstAt(t0, MinSharedLimiterBurst)
		l.SetLimitAt(t0, rate.Inf)
		l.SetLimitAt(now, rate.Inf)
		return
	}
	nextBurst := ComputeLimiterBurst(bytesPerSec)
	l.SetBurstAt(t0, nextBurst)
	l.SetLimitAt(t0, rate.Inf)
	l.SetLimitAt(now, rate.Limit(bytesPerSec))
	clampPositiveTokensToSlice(l, bytesPerSec, now)
}

// UpdateRateLimit updates a *rate.Limiter from prevBytesPerSec to nextBytesPerSec while
// preserving Burst >= MinSharedLimiterBurst and resetting negative token debt in-place
// whenever the limit is raised or removed (R15-07).
func UpdateRateLimit(l *rate.Limiter, prevBytesPerSec, nextBytesPerSec int64) {
	if l == nil {
		return
	}
	raisedOrRemoved := nextBytesPerSec <= 0 || (prevBytesPerSec > 0 && nextBytesPerSec > prevBytesPerSec)
	if raisedOrRemoved {
		resetRateLimitDebtLocked(l, nextBytesPerSec)
		return
	}
	ApplyRateLimit(l, nextBytesPerSec)
}

// SpeedLimiter implements a dynamically adjustable token-bucket rate limiter (bytes/sec).
// A limit <= 0 means unlimited. Its underlying *rate.Limiter is persistent so HTTP, HLS,
// and BitTorrent engines can share a single global download token bucket.
type SpeedLimiter struct {
	mu       sync.RWMutex
	limit    int64
	limiter  *rate.Limiter
	notifyCh chan struct{}
}

func NewSpeedLimiter(bytesPerSec int64) *SpeedLimiter {
	sl := &SpeedLimiter{
		limiter:  rate.NewLimiter(rate.Inf, MinSharedLimiterBurst),
		notifyCh: make(chan struct{}),
	}
	sl.SetLimit(bytesPerSec)
	return sl
}

func (s *SpeedLimiter) SetLimit(bytesPerSec int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.limit
	s.limit = bytesPerSec
	if s.limiter == nil {
		s.limiter = rate.NewLimiter(rate.Inf, MinSharedLimiterBurst)
	}
	if s.notifyCh == nil {
		s.notifyCh = make(chan struct{})
	}
	raisedOrRemoved := bytesPerSec <= 0 || (prev > 0 && bytesPerSec > prev)
	if raisedOrRemoved {
		resetRateLimitDebtLocked(s.limiter, bytesPerSec)
		close(s.notifyCh)
		s.notifyCh = make(chan struct{})
		return
	}
	ApplyRateLimit(s.limiter, bytesPerSec)
}

func (s *SpeedLimiter) Limit() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.limit
}

// RateLimiter returns the shared *rate.Limiter instance for integration with engines
// like anacrolix/torrent that require a *rate.Limiter directly.
func (s *SpeedLimiter) RateLimiter() *rate.Limiter {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.limiter
}

func (s *SpeedLimiter) WaitN(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	remaining := n
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.RLock()
		lim := s.limiter
		curLimit := s.limit
		notify := s.notifyCh
		s.mu.RUnlock()
		if curLimit <= 0 || lim == nil {
			return nil
		}

		maxChunk := ComputeWaitSlice(curLimit)
		burst := lim.Burst()
		if burst > 0 && maxChunk > burst {
			maxChunk = burst
		}
		chunk := remaining
		if chunk > maxChunk {
			chunk = maxChunk
		}

		res := lim.ReserveN(time.Now(), chunk)
		if !res.OK() {
			// Retry with updated burst/slice bounds.
			continue
		}
		delay := res.Delay()
		if delay <= 0 {
			remaining -= chunk
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			res.Cancel()
			return ctx.Err()
		case <-notify:
			timer.Stop()
			// SetLimit already reset token debt in-place; do NOT call res.Cancel() on a stale epoch reservation.
		case <-timer.C:
			remaining -= chunk
		}
	}
	return nil
}

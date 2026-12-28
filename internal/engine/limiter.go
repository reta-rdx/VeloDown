package engine

import (
	"context"
	"sync"

	"golang.org/x/time/rate"
)

// SpeedLimiter implements a dynamically adjustable token-bucket rate limiter (bytes/sec).
// A limit <= 0 means unlimited. Its underlying *rate.Limiter is persistent so HTTP, HLS,
// and BitTorrent engines can share a single global download token bucket.
type SpeedLimiter struct {
	mu      sync.RWMutex
	limit   int64
	limiter *rate.Limiter
}

func NewSpeedLimiter(bytesPerSec int64) *SpeedLimiter {
	sl := &SpeedLimiter{
		limiter: rate.NewLimiter(rate.Inf, 1024*1024),
	}
	sl.SetLimit(bytesPerSec)
	return sl
}

func (s *SpeedLimiter) SetLimit(bytesPerSec int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limit = bytesPerSec
	if s.limiter == nil {
		s.limiter = rate.NewLimiter(rate.Inf, 1024*1024)
	}
	if bytesPerSec <= 0 {
		s.limiter.SetLimit(rate.Inf)
		s.limiter.SetBurst(1024 * 1024)
		return
	}
	burst := int(bytesPerSec / 4)
	if burst < 64*1024 {
		burst = 64 * 1024
	}
	if burst > 4*1024*1024 {
		burst = 4 * 1024 * 1024
	}
	s.limiter.SetLimit(rate.Limit(bytesPerSec))
	s.limiter.SetBurst(burst)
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
	s.mu.RLock()
	lim := s.limiter
	limited := s.limit > 0
	s.mu.RUnlock()
	if !limited || lim == nil {
		return nil
	}
	burst := lim.Burst()
	if burst <= 0 {
		burst = 64 * 1024
	}
	remaining := n
	for remaining > 0 {
		chunk := remaining
		if chunk > burst {
			chunk = burst
		}
		if err := lim.WaitN(ctx, chunk); err != nil {
			return err
		}
		remaining -= chunk
	}
	return nil
}

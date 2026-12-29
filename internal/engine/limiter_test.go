package engine

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestRound14SharedLimiterBurstAndSetLimitDebtReset(t *testing.T) {
	// R14-01: Under a low 10 KB/s global limit, shared *rate.Limiter burst must remain >= 1 MiB
	// so anacrolix/torrent 128 KiB reads and up to 1 MiB peer upload chunks never error or panic.
	sl := NewSpeedLimiter(10 * 1024)
	rl := sl.RateLimiter()
	if rl.Burst() < MinSharedLimiterBurst {
		t.Fatalf("expected shared limiter burst >= %d, got %d", MinSharedLimiterBurst, rl.Burst())
	}
	// Self-Audit Defect 1A: Positive tokens must be clamped to ComputeWaitSlice(10*1024)=16 KiB, NOT pre-filled to +1 MiB.
	if tok := rl.Tokens(); tok > float64(ComputeWaitSlice(10*1024)+1024) {
		t.Fatalf("expected initial positive tokens clamped near 16 KiB slice, got %.0f bytes", tok)
	}
	res := rl.ReserveN(time.Now(), 256*1024)
	if !res.OK() {
		t.Fatal("expected 256 KiB reservation on 10 KB/s shared limiter to succeed without burst failure")
	}
	res.Cancel()

	// R14-11: Raising or clearing speed limit while many workers hold queued future reservations
	// must reset accumulated negative token debt instead of compounding LIFO non-refunded debt.
	tight := NewSpeedLimiter(4 * 1024) // 4 KB/s
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tight.WaitN(ctx, 64*1024); err != nil {
				errs <- err
			}
		}()
	}

	// Give workers time to queue deep future reservations under 4 KB/s.
	time.Sleep(40 * time.Millisecond)
	tight.SetLimit(8 * 1024)
	time.Sleep(15 * time.Millisecond)
	tight.SetLimit(16 * 1024)
	time.Sleep(15 * time.Millisecond)
	// Now lift limit to 200 MiB/s: all workers must drain promptly without multi-minute debt freeze.
	startLift := time.Now()
	tight.SetLimit(200 * 1024 * 1024)

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("WaitN failed after raising speed limit: %v", err)
	}
	if elapsed := time.Since(startLift); elapsed > 800*time.Millisecond {
		t.Fatalf("expected workers to unblock immediately after limit increase, took %v", elapsed)
	}
}

func TestRound14ParseRetryAfterOverflowGuard(t *testing.T) {
	for _, raw := range []string{"999999999999999999999999999", "9223372036854775807", "99999999999", "300"} {
		d, ok := ParseRetryAfter(http.Header{"Retry-After": []string{raw}})
		if !ok || d != 30*time.Second {
			t.Fatalf("ParseRetryAfter(%q) = (%v, %v), want (30s, true)", raw, d, ok)
		}
	}
	if d, ok := ParseRetryAfter(http.Header{"Retry-After": []string{"-999999999999999999999999"}}); !ok || d != 0 {
		t.Fatalf("ParseRetryAfter(negative overflow) = (%v, %v), want (0, true)", d, ok)
	}
	if d, ok := ParseRetryAfter(http.Header{"Retry-After": []string{"5"}}); !ok || d != 5*time.Second {
		t.Fatalf("ParseRetryAfter(\"5\") = (%v, %v), want (5s, true)", d, ok)
	}
}

func TestRound15UpdateRateLimitResetsDebt(t *testing.T) {
	// R15-07: Raising or removing a raw *rate.Limiter's limit (used by BT upload limiter)
	// must reset accumulated negative token debt in-place while keeping Burst >= MinSharedLimiterBurst.
	sl := NewSpeedLimiter(4 * 1024)
	rl := sl.RateLimiter()
	// Accumulate ~512 KiB of negative token debt (~128 seconds at 4 KB/s).
	res := rl.ReserveN(time.Now(), 512*1024)
	if !res.OK() {
		t.Fatal("expected 512 KiB reservation on shared-burst limiter to succeed")
	}
	if delay := res.Delay(); delay < 30*time.Second {
		t.Fatalf("expected large initial debt delay, got %v", delay)
	}
	// Raise limit from 4 KB/s to 200 KB/s via UpdateRateLimit: debt must be cleared immediately.
	UpdateRateLimit(rl, 4*1024, 200*1024)
	if rl.Burst() < MinSharedLimiterBurst {
		t.Fatalf("expected burst >= %d after raise, got %d", MinSharedLimiterBurst, rl.Burst())
	}
	nextRes := rl.ReserveN(time.Now(), 16*1024)
	if !nextRes.OK() {
		t.Fatal("expected post-raise reservation to succeed")
	}
	if d := nextRes.Delay(); d > 200*time.Millisecond {
		t.Fatalf("expected negative debt cleared after UpdateRateLimit raise, got delay %v", d)
	}
}

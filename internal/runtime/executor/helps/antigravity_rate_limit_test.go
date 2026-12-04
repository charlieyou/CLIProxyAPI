package helps

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRateLimitTimer struct {
	deadline time.Time
	ch       chan time.Time
	stopped  bool
}

type fakeRateLimitClock struct {
	mu           sync.Mutex
	now          time.Time
	timers       []*fakeRateLimitTimer
	timerCreated chan time.Duration
	stoppedCount atomic.Int32
}

func newFakeRateLimitClock(start time.Time) *fakeRateLimitClock {
	return &fakeRateLimitClock{
		now:          start,
		timerCreated: make(chan time.Duration, 16),
	}
}

func (c *fakeRateLimitClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeRateLimitClock) NewTimer(d time.Duration) (<-chan time.Time, func()) {
	c.mu.Lock()
	timer := &fakeRateLimitTimer{
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	if !timer.deadline.After(c.now) {
		timer.ch <- c.now
	} else {
		c.timers = append(c.timers, timer)
	}
	c.mu.Unlock()

	c.timerCreated <- d

	stop := func() {
		c.mu.Lock()
		if !timer.stopped {
			timer.stopped = true
			c.stoppedCount.Add(1)
		}
		c.mu.Unlock()
	}
	return timer.ch, stop
}

func (c *fakeRateLimitClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	remaining := c.timers[:0]
	for _, timer := range c.timers {
		if timer.stopped {
			continue
		}
		if !timer.deadline.After(now) {
			select {
			case timer.ch <- now:
			default:
			}
			continue
		}
		remaining = append(remaining, timer)
	}
	c.timers = remaining
	c.mu.Unlock()
}

type acquireOutcome struct {
	release func()
	err     error
}

func TestAcquireAntigravityRateLimit_DisabledNoOp(t *testing.T) {
	ResetAntigravityRateLimiters()
	t.Cleanup(ResetAntigravityRateLimiters)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name      string
		ctx       context.Context
		credScope string
		limits    AntigravityRateLimits
	}{
		{name: "empty credScope", ctx: context.Background(), credScope: "", limits: AntigravityRateLimits{MaxConcurrent: 2, MaxRPM: 10, MaxRPD: 100, MinRequestInterval: time.Second}},
		{name: "zero limits", ctx: context.Background(), credScope: "cred-1", limits: AntigravityRateLimits{}},
		{name: "negative limits", ctx: context.Background(), credScope: "cred-1", limits: AntigravityRateLimits{MaxConcurrent: -1, MaxRPM: -5, MaxRPD: -10, MinRequestInterval: -time.Second}},
		{name: "disabled with canceled ctx", ctx: canceledCtx, credScope: "cred-1", limits: AntigravityRateLimits{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release, err := AcquireAntigravityRateLimit(tc.ctx, tc.credScope, tc.limits)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if release == nil {
				t.Fatal("expected non-nil release function")
			}
			release()
			release()
		})
	}

	defaultAntigravityRateLimiter.mu.Lock()
	entryCount := len(defaultAntigravityRateLimiter.entries)
	defaultAntigravityRateLimiter.mu.Unlock()
	if entryCount != 0 {
		t.Fatalf("expected 0 entries for disabled calls, got %d", entryCount)
	}

	allocs := testing.AllocsPerRun(100, func() {
		release, err := AcquireAntigravityRateLimit(context.Background(), "cred-1", AntigravityRateLimits{})
		if err != nil || release == nil {
			t.Fatal("unexpected disabled acquire failure")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocations on disabled fast path, got %v", allocs)
	}
}

func TestAntigravityRateLimiter_ConcurrencyCapAndIdempotentRelease(t *testing.T) {
	blocked := make(chan struct{}, 8)
	limiter := NewAntigravityRateLimiter()
	limiter.onBlock = func() {
		blocked <- struct{}{}
	}
	limits := AntigravityRateLimits{MaxConcurrent: 2}

	rel1, err := limiter.Acquire(context.Background(), "cred-a", limits)
	if err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}
	rel2, err := limiter.Acquire(context.Background(), "cred-a", limits)
	if err != nil {
		t.Fatalf("second acquire failed: %v", err)
	}

	ch3 := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-a", limits)
		ch3 <- acquireOutcome{release: rel, err: errAcq}
	}()
	<-blocked

	ch4 := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-a", limits)
		ch4 <- acquireOutcome{release: rel, err: errAcq}
	}()
	<-blocked

	// Ensure neither waiter acquired while both slots are held.
	select {
	case out := <-ch3:
		t.Fatalf("third acquire should still be blocked, got %+v", out)
	case out := <-ch4:
		t.Fatalf("fourth acquire should still be blocked, got %+v", out)
	default:
	}

	// Double-releasing rel1 must free only ONE slot, not two.
	rel1()
	rel1()

	var firstUnblocked acquireOutcome
	var remainingCh chan acquireOutcome
	select {
	case firstUnblocked = <-ch3:
		remainingCh = ch4
	case firstUnblocked = <-ch4:
		remainingCh = ch3
	}
	if firstUnblocked.err != nil {
		t.Fatalf("unblocked waiter failed: %v", firstUnblocked.err)
	}

	// Wait for the other waiter to re-block after broadcast wake.
	<-blocked
	select {
	case out := <-remainingCh:
		t.Fatalf("second waiter should remain blocked after double release of single lease, got %+v", out)
	default:
	}

	// Now releasing rel2 frees the slot for the remaining waiter.
	rel2()
	secondUnblocked := <-remainingCh
	if secondUnblocked.err != nil {
		t.Fatalf("second waiter failed: %v", secondUnblocked.err)
	}

	// Concurrent idempotent releases must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			firstUnblocked.release()
		}()
		go func() {
			defer wg.Done()
			secondUnblocked.release()
		}()
	}
	wg.Wait()

	entry := limiter.entries["cred-a"]
	entry.mu.Lock()
	inFlight := entry.inFlight
	pending := entry.pending
	entry.mu.Unlock()
	if inFlight != 0 || pending != 0 {
		t.Fatalf("expected inFlight=0 pending=0 after releases, got inFlight=%d pending=%d", inFlight, pending)
	}
}

func TestAntigravityRateLimiter_ContextCancelWhileWaitingConcurrency(t *testing.T) {
	blocked := make(chan struct{}, 4)
	limiter := NewAntigravityRateLimiter()
	limiter.onBlock = func() {
		blocked <- struct{}{}
	}

	// Pre-canceled context returns immediately without taking a slot or recording RPM.
	preCanceled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	if rel, err := limiter.Acquire(preCanceled, "cred-cancel", AntigravityRateLimits{MaxConcurrent: 1, MaxRPM: 1}); !errors.Is(err, context.Canceled) || rel != nil {
		t.Fatalf("expected (nil, context.Canceled), got (nonNil=%v, %v)", rel != nil, err)
	}

	limits := AntigravityRateLimits{MaxConcurrent: 1, MaxRPM: 5}
	rel1, err := limiter.Acquire(context.Background(), "cred-cancel", limits)
	if err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}

	waitCtx, cancelWait := context.WithCancel(context.Background())
	resultCh := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(waitCtx, "cred-cancel", limits)
		resultCh <- acquireOutcome{release: rel, err: errAcq}
	}()

	<-blocked
	cancelWait()

	out := <-resultCh
	if !errors.Is(out.err, context.Canceled) || out.release != nil {
		t.Fatalf("expected (nil, context.Canceled), got (nonNil=%v, %v)", out.release != nil, out.err)
	}

	entry := limiter.entries["cred-cancel"]
	entry.mu.Lock()
	inFlight := entry.inFlight
	pending := entry.pending
	tsCount := len(entry.timestamps)
	entry.mu.Unlock()
	if inFlight != 1 || pending != 0 || tsCount != 1 {
		t.Fatalf("unexpected state after canceled concurrency wait: inFlight=%d pending=%d timestamps=%d", inFlight, pending, tsCount)
	}

	rel1()
	rel2, err := limiter.Acquire(context.Background(), "cred-cancel", limits)
	if err != nil {
		t.Fatalf("subsequent acquire after release failed: %v", err)
	}
	rel2()
}

func TestAntigravityRateLimiter_ContextCancelWhileWaitingRPM(t *testing.T) {
	start := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)

	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.window = time.Minute
	limits := AntigravityRateLimits{MaxRPM: 1}

	rel1, err := limiter.Acquire(context.Background(), "cred-rpm-cancel", limits)
	if err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}
	rel1()

	clock.Advance(10 * time.Second)

	waitCtx, cancelWait := context.WithCancel(context.Background())
	resultCh := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(waitCtx, "cred-rpm-cancel", limits)
		resultCh <- acquireOutcome{release: rel, err: errAcq}
	}()

	waitDur := <-clock.timerCreated
	if waitDur != 50*time.Second {
		t.Fatalf("expected 50s wait duration, got %v", waitDur)
	}

	cancelWait()
	out := <-resultCh
	if !errors.Is(out.err, context.Canceled) || out.release != nil {
		t.Fatalf("expected (nil, context.Canceled), got (nonNil=%v, %v)", out.release != nil, out.err)
	}
	if clock.stoppedCount.Load() != 1 {
		t.Fatalf("expected timer to be stopped on cancel, stoppedCount=%d", clock.stoppedCount.Load())
	}

	entry := limiter.entries["cred-rpm-cancel"]
	entry.mu.Lock()
	tsCount := len(entry.timestamps)
	pending := entry.pending
	entry.mu.Unlock()
	if tsCount != 1 || pending != 0 {
		t.Fatalf("expected no phantom RPM hit and pending=0, got timestamps=%d pending=%d", tsCount, pending)
	}

	// Once original timestamp expires, a new acquire succeeds without waiting.
	clock.Advance(50 * time.Second)
	rel2, err := limiter.Acquire(context.Background(), "cred-rpm-cancel", limits)
	if err != nil {
		t.Fatalf("acquire after window expiry failed: %v", err)
	}
	rel2()
}

func TestAntigravityRateLimiter_SlidingWindowRPM(t *testing.T) {
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)

	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.window = time.Minute
	limits := AntigravityRateLimits{MaxRPM: 2}

	// Request 1 at t=0s.
	rel1, err := limiter.Acquire(context.Background(), "cred-rpm", limits)
	if err != nil {
		t.Fatalf("req 1 failed: %v", err)
	}
	rel1()

	// Request 2 at t=15s.
	clock.Advance(15 * time.Second)
	rel2, err := limiter.Acquire(context.Background(), "cred-rpm", limits)
	if err != nil {
		t.Fatalf("req 2 failed: %v", err)
	}
	rel2()

	// Request 3 at t=25s must wait 35s until t=60s (when req 1 ages out).
	clock.Advance(10 * time.Second)
	ch3 := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-rpm", limits)
		ch3 <- acquireOutcome{release: rel, err: errAcq}
	}()

	if gotWait := <-clock.timerCreated; gotWait != 35*time.Second {
		t.Fatalf("req 3 wait duration = %v, want 35s", gotWait)
	}

	// Advancing to t=59s is not enough.
	clock.Advance(34 * time.Second)
	select {
	case out := <-ch3:
		t.Fatalf("req 3 unblocked too early at t=59s: %+v", out)
	default:
	}

	// Advancing 1s more to t=60s expires req 1 and unblocks req 3.
	clock.Advance(1 * time.Second)
	out3 := <-ch3
	if out3.err != nil {
		t.Fatalf("req 3 failed: %v", out3.err)
	}
	out3.release()

	// Request 4 at t=60s must wait 15s until t=75s (when req 2 at t=15s ages out).
	ch4 := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-rpm", limits)
		ch4 <- acquireOutcome{release: rel, err: errAcq}
	}()

	if gotWait := <-clock.timerCreated; gotWait != 15*time.Second {
		t.Fatalf("req 4 wait duration = %v, want 15s", gotWait)
	}

	clock.Advance(15 * time.Second)
	out4 := <-ch4
	if out4.err != nil {
		t.Fatalf("req 4 failed: %v", out4.err)
	}
	out4.release()
}

func TestAntigravityRateLimiter_CombinedConcurrencyAndRPM(t *testing.T) {
	start := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)
	blocked := make(chan struct{}, 8)

	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.window = time.Minute
	limiter.onBlock = func() {
		blocked <- struct{}{}
	}
	limits := AntigravityRateLimits{MaxConcurrent: 1, MaxRPM: 1}

	// Req 1 acquires both concurrency (1/1) and RPM (1/1) at t=0s.
	rel1, err := limiter.Acquire(context.Background(), "cred-both", limits)
	if err != nil {
		t.Fatalf("req 1 failed: %v", err)
	}

	// Req 2 arrives at t=20s; blocked by both concurrency and RPM.
	clock.Advance(20 * time.Second)
	ch2 := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-both", limits)
		ch2 <- acquireOutcome{release: rel, err: errAcq}
	}()

	// First waits 40s for RPM window to clear at t=60s.
	if gotWait := <-clock.timerCreated; gotWait != 40*time.Second {
		t.Fatalf("req 2 initial RPM wait = %v, want 40s", gotWait)
	}
	<-blocked

	// Advance to t=60s while req 1 STILL holds the concurrency slot.
	clock.Advance(40 * time.Second)
	// Req 2 wakes from timer, sees RPM cleared but concurrency still full, and blocks on notify.
	<-blocked

	select {
	case out := <-ch2:
		t.Fatalf("req 2 should still be blocked on concurrency at t=60s, got %+v", out)
	default:
	}

	// Confirm no RPM timestamp was recorded for req 2 while it is still blocked on concurrency.
	entry := limiter.entries["cred-both"]
	entry.mu.Lock()
	tsBeforeGrant := len(entry.timestamps)
	entry.mu.Unlock()
	if tsBeforeGrant != 0 {
		t.Fatalf("expected 0 timestamps before req 2 is granted, got %d", tsBeforeGrant)
	}

	// Advance to t=70s and release req 1; req 2 should now be granted at t=70s.
	clock.Advance(10 * time.Second)
	rel1()

	out2 := <-ch2
	if out2.err != nil {
		t.Fatalf("req 2 failed: %v", out2.err)
	}
	out2.release()

	// Req 3 at t=70s must wait a full 60s (until t=130s), proving req 2's timestamp
	// was recorded at actual grant time (t=70s), not at t=20s or t=60s.
	ch3 := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-both", limits)
		ch3 <- acquireOutcome{release: rel, err: errAcq}
	}()

	if gotWait := <-clock.timerCreated; gotWait != 60*time.Second {
		t.Fatalf("req 3 RPM wait = %v, want 60s", gotWait)
	}
	<-blocked

	clock.Advance(60 * time.Second)
	out3 := <-ch3
	if out3.err != nil {
		t.Fatalf("req 3 failed: %v", out3.err)
	}
	out3.release()
}

func TestAntigravityRateLimiter_CrossCredentialIsolation(t *testing.T) {
	ResetAntigravityRateLimiters()
	t.Cleanup(ResetAntigravityRateLimiters)

	limits := AntigravityRateLimits{MaxConcurrent: 1, MaxRPM: 1, MaxRPD: 1, MinRequestInterval: 5 * time.Second}
	relA, err := AcquireAntigravityRateLimit(context.Background(), "cred-alpha", limits)
	if err != nil {
		t.Fatalf("cred-alpha acquire failed: %v", err)
	}
	defer relA()

	// cred-beta must not be blocked by cred-alpha hitting every limit.
	relB, err := AcquireAntigravityRateLimit(context.Background(), "cred-beta", limits)
	if err != nil {
		t.Fatalf("cred-beta acquire failed: %v", err)
	}
	relB()

	// ResetAntigravityRateLimiters clears state so cred-alpha can immediately acquire again.
	ResetAntigravityRateLimiters()
	relA2, err := AcquireAntigravityRateLimit(context.Background(), "cred-alpha", limits)
	if err != nil {
		t.Fatalf("cred-alpha acquire after reset failed: %v", err)
	}
	relA2()
}

func TestAntigravityRateLimiter_CapacityPrunesIdleEntries(t *testing.T) {
	start := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)

	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.window = time.Minute
	limiter.capacity = 3
	limits := AntigravityRateLimits{MaxConcurrent: 1, MaxRPM: 5}

	rel1, err := limiter.Acquire(context.Background(), "idle-1", limits)
	if err != nil {
		t.Fatalf("idle-1 acquire failed: %v", err)
	}
	rel1()

	rel2, err := limiter.Acquire(context.Background(), "idle-2", limits)
	if err != nil {
		t.Fatalf("idle-2 acquire failed: %v", err)
	}
	rel2()

	relActive, err := limiter.Acquire(context.Background(), "active-3", limits)
	if err != nil {
		t.Fatalf("active-3 acquire failed: %v", err)
	}
	defer relActive()

	// Advance past the sliding window so idle-1 and idle-2 have no recent timestamps.
	clock.Advance(61 * time.Second)

	// Inserting a 4th credential hits capacity=3 and prunes idle-1 and idle-2, keeping active-3.
	rel4, err := limiter.Acquire(context.Background(), "fresh-4", limits)
	if err != nil {
		t.Fatalf("fresh-4 acquire failed: %v", err)
	}
	defer rel4()

	limiter.mu.Lock()
	_, hasIdle1 := limiter.entries["idle-1"]
	_, hasIdle2 := limiter.entries["idle-2"]
	_, hasActive3 := limiter.entries["active-3"]
	_, hasFresh4 := limiter.entries["fresh-4"]
	total := len(limiter.entries)
	limiter.mu.Unlock()

	if hasIdle1 || hasIdle2 {
		t.Fatalf("expected idle entries to be pruned, got idle-1=%v idle-2=%v", hasIdle1, hasIdle2)
	}
	if !hasActive3 || !hasFresh4 || total != 2 {
		t.Fatalf("expected active-3 and fresh-4 to remain (total=2), got active-3=%v fresh-4=%v total=%d", hasActive3, hasFresh4, total)
	}
}

func TestAntigravityRateLimiter_ConcurrentStress(t *testing.T) {
	limiter := NewAntigravityRateLimiter()
	const (
		maxConcurrent = 3
		workers       = 12
		iters         = 10
	)
	limits := AntigravityRateLimits{MaxConcurrent: maxConcurrent, MaxRPM: 1000}

	var inFlight atomic.Int32
	var peak atomic.Int32
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				rel, err := limiter.Acquire(context.Background(), "cred-stress", limits)
				if err != nil {
					t.Errorf("unexpected acquire error: %v", err)
					return
				}
				cur := inFlight.Add(1)
				for {
					prev := peak.Load()
					if cur <= prev || peak.CompareAndSwap(prev, cur) {
						break
					}
				}
				inFlight.Add(-1)
				rel()
			}
		}()
	}
	wg.Wait()

	if gotPeak := peak.Load(); gotPeak > maxConcurrent {
		t.Fatalf("peak concurrency %d exceeded maxConcurrent %d", gotPeak, maxConcurrent)
	}
}

func TestAntigravityRateLimiter_Reserve(t *testing.T) {
	clock := newFakeRateLimitClock(time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC))
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	acquire := func(scope, key string, limits AntigravityRateLimits) func() {
		t.Helper()
		rel, err := limiter.Acquire(WithAntigravityReservation(context.Background(), key), scope, limits)
		if err != nil {
			t.Fatalf("Acquire(%q) error = %v", key, err)
		}
		return rel
	}

	conc2 := AntigravityRateLimits{MaxConcurrent: 2}
	// Concurrency cap 2: requests routed at the same moment take both slots before either acquires.
	if !limiter.Reserve("conc", "r1", 0, conc2, false) || !limiter.Reserve("conc", "r2", 0, conc2, false) {
		t.Fatal("two reservations should fit a concurrency cap of 2")
	}
	if limiter.Reserve("conc", "r3", 0, conc2, false) {
		t.Fatal("a third simultaneous request should be told the credential is busy")
	}
	if !limiter.Reserve("other", "r3", 0, conc2, false) {
		t.Fatal("another credential's reservations must not count")
	}
	// A forced reservation (a request already bound to this credential) always counts.
	if !limiter.Reserve("conc", "bound", 0, conc2, true) {
		t.Fatal("a forced reservation should be recorded past the cap")
	}
	limiter.ReleaseReservation("conc", "bound")
	// r1's request turns its own reservation into its slot: still 1 in flight + r2 reserved.
	relR1 := acquire("conc", "r1", conc2)
	if limiter.Reserve("conc", "r4", 0, conc2, false) {
		t.Fatal("1 in flight + 1 reserved should fill a cap of 2")
	}
	// A reservation whose request never arrives stops holding its slot after the TTL.
	clock.Advance(antigravityReservationTTL)
	if !limiter.Reserve("conc", "r5", 0, conc2, false) {
		t.Fatal("r2 expired, so its slot should be free")
	}
	// A released reservation frees its slot at once.
	limiter.ReleaseReservation("conc", "r5")
	if !limiter.Reserve("conc", "r6", 0, conc2, false) {
		t.Fatal("r5 was released, so its slot should be free")
	}
	relR1()

	conc3 := AntigravityRateLimits{MaxConcurrent: 3}
	// Concurrency cap 3: a request that reserved nothing must not consume anyone's
	// reservation, or the next simultaneous request would land on a full credential.
	if !limiter.Reserve("steal", "a", 0, conc3, false) || !limiter.Reserve("steal", "b", 0, conc3, false) {
		t.Fatal("two reservations should fit a concurrency cap of 3")
	}
	relUnreserved := acquire("steal", "", conc3)
	if limiter.Reserve("steal", "c", 0, conc3, false) {
		t.Fatal("1 in flight + a and b reserved should fill a cap of 3")
	}
	relUnreserved()

	rpm2 := AntigravityRateLimits{MaxRPM: 2}
	// RPM cap 2: one request this minute plus one reservation fill it, with nothing in flight.
	acquire("rpm", "", rpm2)()
	if !limiter.Reserve("rpm", "x", 0, rpm2, false) || limiter.Reserve("rpm", "y", 0, rpm2, false) {
		t.Fatal("1 request this minute + 1 reservation should fill an RPM cap of 2")
	}
	clock.Advance(time.Minute)
	if !limiter.Reserve("rpm", "y", 0, rpm2, false) {
		t.Fatal("RPM slots should free once the window passes")
	}
}

func TestAntigravityRateLimiter_WaitForCapacity(t *testing.T) {
	clock := newFakeRateLimitClock(time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC))
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	blocked := make(chan struct{}, 16)
	limiter.onBlock = func() { blocked <- struct{}{} }
	acquire := func(scope string, limits AntigravityRateLimits) func() {
		t.Helper()
		rel, err := limiter.Acquire(context.Background(), scope, limits)
		if err != nil {
			t.Fatalf("Acquire(%q) error = %v", scope, err)
		}
		return rel
	}
	waitAsync := func(ctx context.Context, scopes []string, limits AntigravityRateLimits) chan error {
		done := make(chan error, 1)
		go func() { done <- limiter.WaitForCapacity(ctx, 0, scopes, limits) }()
		select {
		case err := <-done:
			t.Fatalf("WaitForCapacity(%v) returned %v while every credential was busy", scopes, err)
		case <-blocked:
		}
		return done
	}

	conc1 := AntigravityRateLimits{MaxConcurrent: 1}
	// A credential with a free slot, or no requests yet, returns at once.
	relA := acquire("a", conc1)
	if err := limiter.WaitForCapacity(context.Background(), 0, []string{"a", "b"}, conc1); err != nil {
		t.Fatalf("WaitForCapacity() with b idle error = %v", err)
	}

	// Concurrency cap: a waiter on a and b wakes when b, not the first, frees its slot.
	relB := acquire("b", conc1)
	done := waitAsync(context.Background(), []string{"a", "b"}, conc1)
	relB()
	if err := <-done; err != nil {
		t.Fatalf("WaitForCapacity() after b released error = %v", err)
	}
	// A dropped reservation also frees a slot.
	if !limiter.Reserve("b", "r1", 0, conc1, false) {
		t.Fatal("Reserve(b) should take b's free slot")
	}
	done = waitAsync(context.Background(), []string{"a", "b"}, conc1)
	if d := <-clock.timerCreated; d != antigravityReservationTTL {
		t.Fatalf("reservation wake timer = %v, want %v", d, antigravityReservationTTL)
	}
	limiter.ReleaseReservation("b", "r1")
	if err := <-done; err != nil {
		t.Fatalf("WaitForCapacity() after reservation released error = %v", err)
	}
	relA()

	// RPM cap: the waiter wakes when the oldest request leaves the window.
	rpm1 := AntigravityRateLimits{MaxRPM: 1}
	acquire("rpm", rpm1)()
	done = waitAsync(context.Background(), []string{"rpm"}, rpm1)
	if d := <-clock.timerCreated; d != time.Minute {
		t.Fatalf("RPM wake timer = %v, want 1m", d)
	}
	clock.Advance(time.Minute)
	if err := <-done; err != nil {
		t.Fatalf("WaitForCapacity() after RPM window error = %v", err)
	}

	// Cancellation ends the wait.
	relC := acquire("c", conc1)
	defer relC()
	ctx, cancel := context.WithCancel(context.Background())
	done = waitAsync(ctx, []string{"c"}, conc1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForCapacity() after cancel error = %v, want context.Canceled", err)
	}
}

func TestAntigravityRateLimiter_WaitForCapacityServesTicketOrder(t *testing.T) {
	clock := newFakeRateLimitClock(time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC))
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	blocked := make(chan struct{}, 16)
	limiter.onBlock = func() { blocked <- struct{}{} }
	scopes := []string{"a", "b"}
	conc1 := AntigravityRateLimits{MaxConcurrent: 1}
	returned := make(chan uint64, 8)
	waitAsync := func(ctx context.Context, ticket uint64) chan error {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			done <- limiter.WaitForCapacity(ctx, ticket, scopes, conc1)
			returned <- ticket
		}()
		select {
		case err := <-done:
			t.Fatalf("ticket %d returned %v while every credential was busy", ticket, err)
		case <-blocked:
		}
		return done
	}
	// waitBlocked waits for n waiters to recheck and block again, failing if
	// one of stillWaiting returns instead.
	waitBlocked := func(n int, stillWaiting ...uint64) {
		t.Helper()
		for n > 0 {
			select {
			case <-blocked:
				n--
			case ticket := <-returned:
				if slices.Contains(stillWaiting, ticket) {
					t.Fatalf("ticket %d returned out of turn", ticket)
				}
			}
		}
	}

	relA, _ := limiter.Acquire(context.Background(), "a", conc1)
	relB, _ := limiter.Acquire(context.Background(), "b", conc1)
	defer relB()

	// Arrival order differs from ticket order: the lowest ticket goes first.
	ctx30, cancel30 := context.WithCancel(context.Background())
	done30 := waitAsync(ctx30, 30)
	done10 := waitAsync(context.Background(), 10)
	done20 := waitAsync(context.Background(), 20)

	relA()
	if err := <-done10; err != nil {
		t.Fatalf("ticket 10 error = %v", err)
	}
	waitBlocked(2, 20, 30)

	// Until ticket 10 reserves, a later request cannot take its slot.
	if limiter.Reserve("a", "late", 40, conc1, false) || limiter.Reserve("a", "untracked", 0, conc1, false) {
		t.Fatal("Reserve() by a later request took the slot owed to ticket 10")
	}
	if !limiter.Reserve("a", "r10", 10, conc1, false) {
		t.Fatal("Reserve() by ticket 10 = false")
	}
	waitBlocked(2, 20, 30)

	relB()
	if err := <-done20; err != nil {
		t.Fatalf("ticket 20 error = %v", err)
	}
	waitBlocked(1, 30)

	cancel30()
	if err := <-done30; !errors.Is(err, context.Canceled) {
		t.Fatalf("ticket 30 error = %v, want context.Canceled", err)
	}

	// Ticket 20 never reserves, so its claim on b lapses after antigravityLineHold.
	if limiter.Reserve("b", "late", 40, conc1, false) {
		t.Fatal("Reserve() by a later request took the slot owed to ticket 20")
	}
	clock.Advance(antigravityLineHold)
	if !limiter.Reserve("b", "late", 40, conc1, false) {
		t.Fatal("Reserve() after ticket 20's claim lapsed = false")
	}
}

func TestAntigravityRateLimiter_WaitForCapacityLineIsPerCredential(t *testing.T) {
	conc1 := AntigravityRateLimits{MaxConcurrent: 1}
	newLimiter := func() (*AntigravityRateLimiter, *fakeRateLimitClock, func(uint64, string) chan error) {
		clock := newFakeRateLimitClock(time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC))
		limiter := NewAntigravityRateLimiter()
		limiter.now = clock.Now
		limiter.newTimer = clock.NewTimer
		blocked := make(chan struct{}, 16)
		limiter.onBlock = func() { blocked <- struct{}{} }
		waitAsync := func(ticket uint64, scope string) chan error {
			done := make(chan error, 1)
			go func() { done <- limiter.WaitForCapacity(context.Background(), ticket, []string{scope}, conc1) }()
			<-blocked
			return done
		}
		return limiter, clock, waitAsync
	}

	// Ticket 1 waits only on a, so it does not hold back ticket 2 on b.
	limiter, _, waitAsync := newLimiter()
	relA, _ := limiter.Acquire(context.Background(), "a", conc1)
	relB, _ := limiter.Acquire(context.Background(), "b", conc1)
	done1 := waitAsync(1, "a")
	done2 := waitAsync(2, "b")
	relB()
	if err := <-done2; err != nil {
		t.Fatalf("ticket 2 error = %v", err)
	}
	relA()
	if err := <-done1; err != nil {
		t.Fatalf("ticket 1 error = %v", err)
	}

	// Ticket 1 is let through but never reserves. Ticket 3 waits behind its
	// claim on a, with a timer for when that claim lapses, and then goes.
	limiter, clock, waitAsync := newLimiter()
	relA, _ = limiter.Acquire(context.Background(), "a", conc1)
	done1 = waitAsync(1, "a")
	done3 := waitAsync(3, "a")
	relA()
	if err := <-done1; err != nil {
		t.Fatalf("ticket 1 error = %v", err)
	}
	if d := <-clock.timerCreated; d != antigravityLineHold {
		t.Fatalf("held-back wake timer = %v, want %v", d, antigravityLineHold)
	}
	select {
	case err := <-done3:
		t.Fatalf("ticket 3 returned %v before ticket 1's claim lapsed", err)
	default:
	}
	clock.Advance(antigravityLineHold)
	if err := <-done3; err != nil {
		t.Fatalf("ticket 3 error = %v", err)
	}
}

func TestAntigravityRateLimiter_MinRequestInterval(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.window = time.Minute

	limits := AntigravityRateLimits{MaxConcurrent: 3, MinRequestInterval: 2 * time.Second}

	// First request starts immediately at t=0s and stays in flight.
	rel1, err := limiter.Acquire(context.Background(), "cred-spacing", limits)
	if err != nil {
		t.Fatalf("req 1 failed: %v", err)
	}
	defer rel1()

	// Second request at t=500ms must wait 1500ms (even though concurrency has 2 free slots).
	clock.Advance(500 * time.Millisecond)
	ch2 := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-spacing", limits)
		ch2 <- acquireOutcome{release: rel, err: errAcq}
	}()

	if gotWait := <-clock.timerCreated; gotWait != 1500*time.Millisecond {
		t.Fatalf("req 2 spacing wait = %v, want 1.5s", gotWait)
	}
	clock.Advance(1499 * time.Millisecond)
	select {
	case out := <-ch2:
		t.Fatalf("req 2 acquired 1ms too early: %+v", out)
	default:
	}
	clock.Advance(1 * time.Millisecond)
	out2 := <-ch2
	if out2.err != nil {
		t.Fatalf("req 2 failed: %v", out2.err)
	}
	defer out2.release()

	// Canceled waiter during spacing does not reset lastAcquired.
	cancelCtx, cancel := context.WithCancel(context.Background())
	chCanceled := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(cancelCtx, "cred-spacing", limits)
		chCanceled <- acquireOutcome{release: rel, err: errAcq}
	}()
	if gotWait := <-clock.timerCreated; gotWait != 2*time.Second {
		t.Fatalf("canceled req wait = %v, want 2s", gotWait)
	}
	cancel()
	if out := <-chCanceled; !errors.Is(out.err, context.Canceled) {
		t.Fatalf("canceled req err = %v, want context.Canceled", out.err)
	}

	// Combined RPM + MinRequestInterval takes the larger wait when both block.
	combinedLimits := AntigravityRateLimits{MaxRPM: 1, MinRequestInterval: 5 * time.Second}
	relComb, err := limiter.Acquire(context.Background(), "cred-comb", combinedLimits)
	if err != nil {
		t.Fatalf("combined req 1 failed: %v", err)
	}
	relComb()

	clock.Advance(1 * time.Second)
	chComb := make(chan acquireOutcome, 1)
	go func() {
		rel, errAcq := limiter.Acquire(context.Background(), "cred-comb", combinedLimits)
		chComb <- acquireOutcome{release: rel, err: errAcq}
	}()
	// RPM needs 59s, spacing needs 4s -> waits 59s in one timer.
	if gotWait := <-clock.timerCreated; gotWait != 59*time.Second {
		t.Fatalf("combined wait = %v, want 59s", gotWait)
	}
	clock.Advance(59 * time.Second)
	outComb := <-chComb
	if outComb.err != nil {
		t.Fatalf("combined req 2 failed: %v", outComb.err)
	}
	outComb.release()
}

func TestAntigravityRateLimiter_MinRequestIntervalReserveAndWaitForCapacity(t *testing.T) {
	start := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)
	blocked := make(chan struct{}, 16)
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.onBlock = func() { blocked <- struct{}{} }

	limits := AntigravityRateLimits{MaxConcurrent: 3, MinRequestInterval: 2 * time.Second}

	// Under MinRequestInterval > 0, only one simultaneous reservation is allowed on cred-a,
	// so a second simultaneous request spills over to cred-b.
	if !limiter.Reserve("cred-a", "r1", 1, limits, false) {
		t.Fatal("first Reserve(cred-a) = false, want true")
	}
	if limiter.Reserve("cred-a", "r2", 2, limits, false) {
		t.Fatal("second simultaneous Reserve(cred-a) = true, want false under min-request-interval")
	}
	if !limiter.Reserve("cred-b", "r2", 2, limits, false) {
		t.Fatal("spillover Reserve(cred-b) = false, want true")
	}

	// A waiter on cred-a initially waits on r1's reservation TTL.
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- limiter.WaitForCapacity(context.Background(), 3, []string{"cred-a"}, limits)
	}()
	<-blocked
	if got := <-clock.timerCreated; got != antigravityReservationTTL {
		t.Fatalf("initial reservation timer = %v, want %v", got, antigravityReservationTTL)
	}

	// Once r1 calls Acquire at t=100ms, Acquire signals changed so WaitForCapacity
	// immediately switches from the 10s reservation TTL to the exact 2s spacing deadline.
	clock.Advance(100 * time.Millisecond)
	rel1, err := limiter.Acquire(WithAntigravityReservation(context.Background(), "r1"), "cred-a", limits)
	if err != nil {
		t.Fatalf("r1 Acquire error = %v", err)
	}
	defer rel1()

	<-blocked
	if got := <-clock.timerCreated; got != 2*time.Second {
		t.Fatalf("post-acquire spacing timer = %v, want 2s", got)
	}

	clock.Advance(1999 * time.Millisecond)
	select {
	case errWait := <-waitDone:
		t.Fatalf("WaitForCapacity returned 1ms before min-request-interval elapsed: %v", errWait)
	default:
	}

	// At t=2.1s (exact 2s after r1 acquired), cred-a has concurrency 1/3 and spacing elapsed.
	clock.Advance(1 * time.Millisecond)
	if errWait := <-waitDone; errWait != nil {
		t.Fatalf("WaitForCapacity after min-request-interval error = %v", errWait)
	}
	if !limiter.Reserve("cred-a", "r3", 3, limits, false) {
		t.Fatal("Reserve(cred-a) for ticket 3 after spacing elapsed = false, want true")
	}
}

func TestAntigravityRateLimiter_SlidingWindowDailyCap(t *testing.T) {
	start := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer

	limits := AntigravityRateLimits{MaxRPD: 2}

	// Request 1 at t=0h.
	rel1, err := limiter.Acquire(context.Background(), "cred-day", limits)
	if err != nil {
		t.Fatalf("req 1 failed: %v", err)
	}
	rel1()

	// Request 2 at t=2h.
	clock.Advance(2 * time.Hour)
	rel2, err := limiter.Acquire(context.Background(), "cred-day", limits)
	if err != nil {
		t.Fatalf("req 2 failed: %v", err)
	}
	rel2()

	// Request 3 at t=3h fails fast with RetryAfter = 21h (t=0h + 24h - 3h) and creates no timer.
	clock.Advance(1 * time.Hour)
	if limiter.Reserve("cred-day", "r3", 0, limits, false) {
		t.Fatal("Reserve() on daily-exhausted credential = true, want false")
	}
	_, err3 := limiter.Acquire(context.Background(), "cred-day", limits)
	var dailyErr *AntigravityDailyLimitError
	if !errors.As(err3, &dailyErr) {
		t.Fatalf("req 3 err = %v, want *AntigravityDailyLimitError", err3)
	}
	if dailyErr.RetryAfter != 21*time.Hour {
		t.Fatalf("req 3 RetryAfter = %v, want 21h", dailyErr.RetryAfter)
	}
	select {
	case d := <-clock.timerCreated:
		t.Fatalf("daily cap unexpectedly created timer %v instead of failing fast", d)
	default:
	}

	// Hot-reload lowers MaxRPD from 2 to 1 at t=3h: req 2 (at t=2h) is the newest entry that
	// must age out before count drops below 1, so RetryAfter = (2h + 24h) - 3h = 23h.
	_, errLowered := limiter.Acquire(context.Background(), "cred-day", AntigravityRateLimits{MaxRPD: 1})
	var loweredErr *AntigravityDailyLimitError
	if !errors.As(errLowered, &loweredErr) || loweredErr.RetryAfter != 23*time.Hour {
		t.Fatalf("hot-reload lowered cap err = %v (RetryAfter=%v), want 23h", errLowered, loweredErr)
	}

	// At t=23h59m59s, still blocked with RetryAfter=1s.
	clock.Advance(21*time.Hour - time.Second)
	_, errJustBefore := limiter.Acquire(context.Background(), "cred-day", limits)
	var beforeErr *AntigravityDailyLimitError
	if !errors.As(errJustBefore, &beforeErr) || beforeErr.RetryAfter != time.Second {
		t.Fatalf("1s before reset err = %v, want RetryAfter=1s", errJustBefore)
	}

	// At t=24h, req 1 ages out and a new request succeeds immediately.
	clock.Advance(time.Second)
	rel4, err4 := limiter.Acquire(context.Background(), "cred-day", limits)
	if err4 != nil {
		t.Fatalf("req 4 after 24h failed: %v", err4)
	}
	rel4()
}

func TestAntigravityRateLimiter_DailyCapWaitForCapacity(t *testing.T) {
	start := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)
	blocked := make(chan struct{}, 16)
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.onBlock = func() { blocked <- struct{}{} }

	limits := AntigravityRateLimits{MaxConcurrent: 1, MaxRPD: 1}

	// Exhaust cred-a at t=0h (resets at t=24h).
	relA, err := limiter.Acquire(context.Background(), "cred-a", limits)
	if err != nil {
		t.Fatalf("cred-a acquire error = %v", err)
	}
	relA()

	// Advance 2h and reserve the single daily slot on cred-b without calling Acquire yet.
	clock.Advance(2 * time.Hour)
	if !limiter.Reserve("cred-b", "rb", 1, limits, false) {
		t.Fatal("Reserve(cred-b) = false, want true")
	}

	// Ticket 2 waits on [cred-a, cred-b]: cred-a is daily-exhausted, but cred-b still has
	// daily budget (only reserved), so WaitForCapacity must wait instead of failing fast.
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- limiter.WaitForCapacity(context.Background(), 2, []string{"cred-a", "cred-b"}, limits)
	}()
	<-blocked
	if got := <-clock.timerCreated; got != antigravityReservationTTL {
		t.Fatalf("wait timer while cred-b reserved = %v, want %v", got, antigravityReservationTTL)
	}

	// Once rb calls Acquire on cred-b (at t=2h, resets at t=26h), every scope in [cred-a, cred-b]
	// is daily-exhausted. Acquire wakes ticket 2 immediately, which fails fast with cred-a's
	// earlier RetryAfter (22h, not cred-b's 24h) and leaves the waiting line clean.
	relB, err := limiter.Acquire(WithAntigravityReservation(context.Background(), "rb"), "cred-b", limits)
	if err != nil {
		t.Fatalf("cred-b acquire error = %v", err)
	}
	defer relB()

	errWait := <-waitDone
	var dailyErr *AntigravityDailyLimitError
	if !errors.As(errWait, &dailyErr) {
		t.Fatalf("WaitForCapacity err = %v, want *AntigravityDailyLimitError", errWait)
	}
	if dailyErr.RetryAfter != 22*time.Hour {
		t.Fatalf("WaitForCapacity earliest RetryAfter = %v, want 22h", dailyErr.RetryAfter)
	}

	limiter.mu.Lock()
	lineLen := len(limiter.line)
	limiter.mu.Unlock()
	if lineLen != 0 {
		t.Fatalf("waiting line length after daily-limit fail-fast = %d, want 0", lineLen)
	}

	// When one scope's daily window resets in 2s while another scope is concurrency-blocked,
	// WaitForCapacity schedules the 2s daily reset timer and succeeds when that scope resets.
	clock2 := newFakeRateLimitClock(start)
	blocked2 := make(chan struct{}, 16)
	limiter2 := NewAntigravityRateLimiter()
	limiter2.now = clock2.Now
	limiter2.newTimer = clock2.NewTimer
	limiter2.onBlock = func() { blocked2 <- struct{}{} }
	lim2 := AntigravityRateLimits{MaxConcurrent: 1, MaxRPD: 2}
	r1, err := limiter2.Acquire(context.Background(), "a", lim2)
	if err != nil {
		t.Fatalf("a req 1 error = %v", err)
	}
	r1()
	r2, err := limiter2.Acquire(context.Background(), "a", lim2)
	if err != nil {
		t.Fatalf("a req 2 error = %v", err)
	}
	r2()
	clock2.Advance(24*time.Hour - 2*time.Second)
	rD, err := limiter2.Acquire(context.Background(), "d", lim2)
	if err != nil {
		t.Fatalf("d req 1 error = %v", err)
	}
	defer rD()

	soonDone := make(chan error, 1)
	go func() {
		soonDone <- limiter2.WaitForCapacity(context.Background(), 10, []string{"a", "d"}, lim2)
	}()
	<-blocked2
	if got := <-clock2.timerCreated; got != 2*time.Second {
		t.Fatalf("wake timer for soon-resetting daily cap = %v, want 2s", got)
	}
	clock2.Advance(2 * time.Second)
	if errSoon := <-soonDone; errSoon != nil {
		t.Fatalf("WaitForCapacity after daily reset error = %v", errSoon)
	}
}

func TestAntigravityRateLimiter_PruneIdleRetainsDailyAndIntervalState(t *testing.T) {
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	clock := newFakeRateLimitClock(start)
	limiter := NewAntigravityRateLimiter()
	limiter.now = clock.Now
	limiter.newTimer = clock.NewTimer
	limiter.capacity = 2

	dailyLimits := AntigravityRateLimits{MaxRPD: 5}
	rel1, err := limiter.Acquire(context.Background(), "daily-1", dailyLimits)
	if err != nil {
		t.Fatalf("daily-1 acquire error = %v", err)
	}
	rel1()

	intervalLimits := AntigravityRateLimits{MinRequestInterval: 10 * time.Second}
	rel2, err := limiter.Acquire(context.Background(), "interval-2", intervalLimits)
	if err != nil {
		t.Fatalf("interval-2 acquire error = %v", err)
	}
	rel2()

	// At t=5s, both entries are still active (daily-1 within 24h, interval-2 within 10s spacing).
	clock.Advance(5 * time.Second)
	rel3, err := limiter.Acquire(context.Background(), "fresh-3", intervalLimits)
	if err != nil {
		t.Fatalf("fresh-3 acquire error = %v", err)
	}
	rel3()

	limiter.mu.Lock()
	_, hasDaily1 := limiter.entries["daily-1"]
	_, hasInterval2 := limiter.entries["interval-2"]
	limiter.mu.Unlock()
	if !hasDaily1 || !hasInterval2 {
		t.Fatalf("expected active daily and interval entries to be retained, got daily-1=%v interval-2=%v", hasDaily1, hasInterval2)
	}

	// At t=11s, interval-2 is past 10s spacing and pruned, while daily-1 is still retained (<24h).
	clock.Advance(6 * time.Second)
	rel4, err := limiter.Acquire(context.Background(), "fresh-4", intervalLimits)
	if err != nil {
		t.Fatalf("fresh-4 acquire error = %v", err)
	}
	rel4()

	limiter.mu.Lock()
	_, hasDaily1 = limiter.entries["daily-1"]
	_, hasInterval2 = limiter.entries["interval-2"]
	limiter.mu.Unlock()
	if !hasDaily1 || hasInterval2 {
		t.Fatalf("at t=11s expected daily-1=true interval-2=false, got daily-1=%v interval-2=%v", hasDaily1, hasInterval2)
	}

	// At t=24h1s, daily-1 has also expired and is pruned when capacity is checked.
	clock.Advance(24 * time.Hour)
	rel5, err := limiter.Acquire(context.Background(), "fresh-5", dailyLimits)
	if err != nil {
		t.Fatalf("fresh-5 acquire error = %v", err)
	}
	rel5()

	limiter.mu.Lock()
	_, hasDaily1 = limiter.entries["daily-1"]
	limiter.mu.Unlock()
	if hasDaily1 {
		t.Fatal("at t>24h expected daily-1 to be pruned")
	}
}

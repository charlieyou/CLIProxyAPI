package helps

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"time"
)

const (
	rpmWindow                      = time.Minute
	antigravityRateLimiterCapacity = 512
	// antigravityReservationTTL bounds how long a routing reservation holds a slot
	// for a request that never reaches Acquire, such as one that failed while preparing.
	antigravityReservationTTL = 10 * time.Second
	// antigravityLineHold bounds how long a WaitForCapacity caller keeps its
	// place in line after it stops waiting without reserving, such as one that
	// selects again or chose a credential without caps. Selecting again takes
	// milliseconds.
	antigravityLineHold = 2 * time.Second
)

var (
	noopRateLimitRelease          = func() {}
	defaultAntigravityRateLimiter = NewAntigravityRateLimiter()
)

// AntigravityRateLimiter enforces per-credential concurrency and sliding-window
// RPM limits. Its zero value is ready for use with default settings.
type AntigravityRateLimiter struct {
	mu       sync.Mutex
	entries  map[string]*antigravityRateEntry
	capacity int
	window   time.Duration
	now      func() time.Time
	newTimer func(time.Duration) (<-chan time.Time, func())
	onBlock  func()
	// line holds WaitForCapacity callers by ticket, so freed slots go to the
	// longest-waiting callers first. Guarded by mu.
	line map[uint64]*antigravityLineEntry

	// changed is closed, and then cleared, whenever any credential frees a slot
	// or drops a claim, waking WaitForCapacity callers.
	changedMu sync.Mutex
	changed   chan struct{}
}

// antigravityLineEntry is a WaitForCapacity caller's place in line.
type antigravityLineEntry struct {
	scopes []string
	// letThroughAt is when WaitForCapacity returned for the caller; zero while
	// it waits.
	letThroughAt time.Time
}

type antigravityRateEntry struct {
	mu         sync.Mutex
	inFlight   int
	pending    int
	timestamps []time.Time
	notify     chan struct{}
	// reservations maps each routing reservation's key to its expiry.
	reservations map[string]time.Time
}

// NewAntigravityRateLimiter returns an AntigravityRateLimiter with the default
// 60-second sliding RPM window and bounded per-credential map capacity.
func NewAntigravityRateLimiter() *AntigravityRateLimiter {
	return &AntigravityRateLimiter{
		entries:  make(map[string]*antigravityRateEntry),
		capacity: antigravityRateLimiterCapacity,
		window:   rpmWindow,
	}
}

// AcquireAntigravityRateLimit enforces the per-credential concurrency and RPM
// caps on the package-level limiter. When credScope is empty or both limits are
// <= 0, it returns a no-op release function immediately without locking or
// allocating.
func AcquireAntigravityRateLimit(ctx context.Context, credScope string, maxConcurrent, maxRPM int) (release func(), err error) {
	if credScope == "" || (maxConcurrent <= 0 && maxRPM <= 0) {
		return noopRateLimitRelease, nil
	}
	return defaultAntigravityRateLimiter.Acquire(ctx, credScope, maxConcurrent, maxRPM)
}

// AntigravityReserve reserves a slot for credScope on the package-level limiter.
// See AntigravityRateLimiter.Reserve.
func AntigravityReserve(credScope, key string, ticket uint64, maxConcurrent, maxRPM int, force bool) bool {
	return defaultAntigravityRateLimiter.Reserve(credScope, key, ticket, maxConcurrent, maxRPM, force)
}

// AntigravityWaitForCapacity waits on the package-level limiter until ticket
// may reserve on one of credScopes. See AntigravityRateLimiter.WaitForCapacity.
func AntigravityWaitForCapacity(ctx context.Context, ticket uint64, credScopes []string, maxConcurrent, maxRPM int) error {
	return defaultAntigravityRateLimiter.WaitForCapacity(ctx, ticket, credScopes, maxConcurrent, maxRPM)
}

// ReleaseAntigravityReservation drops the reservation key holds on credScope,
// for a routed request that will not call Acquire.
func ReleaseAntigravityReservation(credScope, key string) {
	defaultAntigravityRateLimiter.ReleaseReservation(credScope, key)
}

type antigravityReservationKey struct{}

// WithAntigravityReservation tells Acquire which routing reservation the
// request holds, so it turns that reservation, and no other, into its slot.
func WithAntigravityReservation(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, antigravityReservationKey{}, key)
}

// Reserve holds a slot on credScope under key for a request being routed there,
// until that request calls Acquire with the same key, calls ReleaseReservation,
// or antigravityReservationTTL passes. Requests routed at the same moment then
// see the slot as taken. Unless force is set, it reports false, reserving
// nothing, when the credential's in-flight, waiting, and reserved requests
// leave no slot beyond those owed to WaitForCapacity callers ahead of ticket in
// line (see WaitForCapacity). A reservation takes ticket out of the line.
// Reservations only steer routing: Acquire never waits for them.
func (l *AntigravityRateLimiter) Reserve(credScope, key string, ticket uint64, maxConcurrent, maxRPM int, force bool) bool {
	if l == nil || credScope == "" || key == "" || (maxConcurrent <= 0 && maxRPM <= 0) {
		return true
	}
	l.mu.Lock()
	now := l.currentTime()
	entry := l.entryLocked(credScope)
	ahead, _ := l.aheadInLineLocked(now, ticket, credScope)
	entry.mu.Lock()
	l.mu.Unlock()

	if !force && entry.freeSlotsLocked(now, l.rpmWindow(), maxConcurrent, maxRPM) <= ahead {
		entry.mu.Unlock()
		return false
	}
	if entry.reservations == nil {
		entry.reservations = make(map[string]time.Time)
	}
	entry.reservations[key] = now.Add(antigravityReservationTTL)
	entry.mu.Unlock()
	l.leaveLine(ticket)
	return true
}

// ReleaseReservation drops the reservation key holds on credScope, if any.
func (l *AntigravityRateLimiter) ReleaseReservation(credScope, key string) {
	if l == nil || credScope == "" || key == "" {
		return
	}
	l.mu.Lock()
	entry := l.entries[credScope]
	l.mu.Unlock()
	if entry == nil {
		return
	}
	entry.mu.Lock()
	delete(entry.reservations, key)
	entry.mu.Unlock()
	l.signalChanged()
}

// WaitForCapacity blocks until Reserve would accept a request, without force,
// for ticket on at least one of credScopes, or until ctx is done. Routing uses
// it to queue a request on every eligible credential at once and take whichever
// frees a slot first, instead of queueing behind one credential in Acquire.
//
// Callers wait in line by ticket, lowest first. A caller keeps its place after
// WaitForCapacity returns or its ctx deadline passes, until Reserve succeeds for
// its ticket or antigravityLineHold passes, so callers behind it cannot take the
// slot it was let through for or slip in while it selects again. Waiting again
// with the same ticket keeps the same place. Ticket 0 has no place in line and
// goes behind every caller in it.
func (l *AntigravityRateLimiter) WaitForCapacity(ctx context.Context, ticket uint64, credScopes []string, maxConcurrent, maxRPM int) error {
	if l == nil || len(credScopes) == 0 || (maxConcurrent <= 0 && maxRPM <= 0) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ticket != 0 {
		l.mu.Lock()
		if l.line == nil {
			l.line = make(map[uint64]*antigravityLineEntry)
		}
		previous := l.line[ticket]
		l.line[ticket] = &antigravityLineEntry{scopes: credScopes}
		l.mu.Unlock()
		if previous != nil && !slices.Equal(slices.Sorted(slices.Values(previous.scopes)), slices.Sorted(slices.Values(credScopes))) {
			// Callers behind this one on a credential it dropped may now fit.
			l.signalChanged()
		}
	}
	for {
		if errCtx := ctx.Err(); errCtx != nil {
			if errors.Is(errCtx, context.DeadlineExceeded) {
				// The caller usually selects again and returns with the same ticket.
				l.holdPlace(ticket, l.currentTime())
			} else {
				l.leaveLine(ticket)
			}
			return errCtx
		}
		// Take the signal before checking, so a release between the check and
		// the wait still wakes this caller.
		changed := l.changedSignal()
		now := l.currentTime()
		wake, free := l.nextCapacityChange(now, ticket, credScopes, maxConcurrent, maxRPM)
		if free {
			l.holdPlace(ticket, now)
			return nil
		}
		var timerCh <-chan time.Time
		stopTimer := func() {}
		if !wake.IsZero() {
			timerCh, stopTimer = l.startTimer(wake.Sub(now))
		}
		if l.onBlock != nil {
			l.onBlock()
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timerCh:
		}
		stopTimer()
	}
}

// holdPlace keeps ticket's place in line for antigravityLineHold after now,
// while its caller is not waiting.
func (l *AntigravityRateLimiter) holdPlace(ticket uint64, now time.Time) {
	if ticket == 0 {
		return
	}
	l.mu.Lock()
	if entry := l.line[ticket]; entry != nil {
		entry.letThroughAt = now
	}
	l.mu.Unlock()
}

// leaveLine removes ticket's caller from the line and wakes the callers that
// were behind it.
func (l *AntigravityRateLimiter) leaveLine(ticket uint64) {
	if ticket == 0 {
		return
	}
	l.mu.Lock()
	_, inLine := l.line[ticket]
	delete(l.line, ticket)
	l.mu.Unlock()
	if inLine {
		l.signalChanged()
	}
}

// aheadInLineLocked counts the callers in line before ticket that wait on
// credScope, dropping callers whose place lapsed, and returns the earliest time
// the place of a counted caller that is not waiting lapses (zero when none).
// REQUIRES: caller holds l.mu.
func (l *AntigravityRateLimiter) aheadInLineLocked(now time.Time, ticket uint64, credScope string) (ahead int, lapse time.Time) {
	for other, entry := range l.line {
		var lapseAt time.Time
		if !entry.letThroughAt.IsZero() {
			lapseAt = entry.letThroughAt.Add(antigravityLineHold)
			if !now.Before(lapseAt) {
				delete(l.line, other)
				continue
			}
		}
		if (ticket == 0 || other < ticket) && slices.Contains(entry.scopes, credScope) {
			ahead++
			if !lapseAt.IsZero() && (lapse.IsZero() || lapseAt.Before(lapse)) {
				lapse = lapseAt
			}
		}
	}
	return ahead, lapse
}

// nextCapacityChange reports whether ticket's caller can reserve on any of
// credScopes, which needs more free slots on a credential than callers ahead of
// it in line for that credential. When none can, it also returns the earliest
// time an RPM timestamp or a reservation expires on a full credential, or a
// caller ahead on a credential with free slots may have lost its place (zero
// when only a release or a caller leaving the line can free a slot).
func (l *AntigravityRateLimiter) nextCapacityChange(now time.Time, ticket uint64, credScopes []string, maxConcurrent, maxRPM int) (wake time.Time, free bool) {
	window := l.rpmWindow()
	earliest := func(t time.Time) {
		if wake.IsZero() || t.Before(wake) {
			wake = t
		}
	}
	for _, scope := range credScopes {
		l.mu.Lock()
		entry := l.entries[scope]
		ahead, lapse := l.aheadInLineLocked(now, ticket, scope)
		l.mu.Unlock()
		if entry == nil {
			entry = newAntigravityRateEntry()
		}
		entry.mu.Lock()
		slots := entry.freeSlotsLocked(now, window, maxConcurrent, maxRPM)
		if slots > ahead {
			entry.mu.Unlock()
			return time.Time{}, true
		}
		if slots > 0 {
			// Held back by callers ahead. One still waiting is about to be let
			// through for this slot, so recheck within a hold even without a lapse.
			if lapse.IsZero() {
				lapse = now.Add(antigravityLineHold)
			}
			earliest(lapse)
		}
		if slots == 0 {
			if maxRPM > 0 && len(entry.timestamps) > 0 {
				earliest(entry.timestamps[0].Add(window))
			}
			for _, expiry := range entry.reservations {
				earliest(expiry)
			}
		}
		entry.mu.Unlock()
	}
	return wake, false
}

func (l *AntigravityRateLimiter) changedSignal() <-chan struct{} {
	l.changedMu.Lock()
	defer l.changedMu.Unlock()
	if l.changed == nil {
		l.changed = make(chan struct{})
	}
	return l.changed
}

func (l *AntigravityRateLimiter) signalChanged() {
	l.changedMu.Lock()
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
	l.changedMu.Unlock()
}

// abandon drops the pending claim of an Acquire that stopped waiting on entry.
func (l *AntigravityRateLimiter) abandon(entry *antigravityRateEntry) {
	entry.decrementPending()
	l.signalChanged()
}

// ResetAntigravityRateLimiters clears all per-credential state on the
// package-level limiter.
func ResetAntigravityRateLimiters() {
	defaultAntigravityRateLimiter.Reset()
}

// Reset clears all tracked per-credential rate-limit entries.
func (l *AntigravityRateLimiter) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.entries = make(map[string]*antigravityRateEntry)
	l.line = nil
	l.mu.Unlock()
}

// Acquire waits until both maxConcurrent (if > 0) and maxRPM (if > 0) allow a
// new request for credScope, or until ctx is done. Callers must invoke the
// returned release function once the request completes.
func (l *AntigravityRateLimiter) Acquire(ctx context.Context, credScope string, maxConcurrent, maxRPM int) (release func(), err error) {
	if l == nil || credScope == "" || (maxConcurrent <= 0 && maxRPM <= 0) {
		return noopRateLimitRelease, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return nil, errCtx
	}

	key, _ := ctx.Value(antigravityReservationKey{}).(string)
	entry := l.acquireEntry(credScope, key)
	window := l.rpmWindow()

	for {
		if errCtx := ctx.Err(); errCtx != nil {
			l.abandon(entry)
			return nil, errCtx
		}

		entry.mu.Lock()
		now := l.currentTime()
		entry.pruneTimestampsLocked(now, window)

		concurrencyBlocked := maxConcurrent > 0 && entry.inFlight >= maxConcurrent
		rpmBlocked := maxRPM > 0 && len(entry.timestamps) >= maxRPM

		if !concurrencyBlocked && !rpmBlocked {
			entry.pending--
			if maxRPM > 0 {
				entry.timestamps = append(entry.timestamps, now)
			}
			var rel func()
			if maxConcurrent > 0 {
				entry.inFlight++
				var once sync.Once
				rel = func() {
					once.Do(func() {
						entry.releaseSlot()
						l.signalChanged()
					})
				}
			} else {
				rel = noopRateLimitRelease
			}
			entry.mu.Unlock()
			return rel, nil
		}

		if rpmBlocked {
			expireIdx := len(entry.timestamps) - maxRPM
			rpmWait := entry.timestamps[expireIdx].Add(window).Sub(now)
			entry.mu.Unlock()
			if rpmWait <= 0 {
				continue
			}

			timerCh, stopTimer := l.startTimer(rpmWait)
			if l.onBlock != nil {
				l.onBlock()
			}
			select {
			case <-ctx.Done():
				stopTimer()
				l.abandon(entry)
				return nil, ctx.Err()
			case <-timerCh:
				stopTimer()
			}
			continue
		}

		waitCh := entry.notify
		entry.mu.Unlock()

		if l.onBlock != nil {
			l.onBlock()
		}
		select {
		case <-ctx.Done():
			l.abandon(entry)
			return nil, ctx.Err()
		case <-waitCh:
		}
	}
}

func (l *AntigravityRateLimiter) acquireEntry(credScope, key string) *antigravityRateEntry {
	l.mu.Lock()
	entry := l.entryLocked(credScope)
	entry.mu.Lock()
	entry.pending++
	// The request now counts as pending, so its own reservation is no longer needed.
	delete(entry.reservations, key)
	entry.mu.Unlock()
	l.mu.Unlock()
	return entry
}

// entryLocked returns credScope's entry, creating it when missing.
// REQUIRES: caller holds l.mu.
func (l *AntigravityRateLimiter) entryLocked(credScope string) *antigravityRateEntry {
	if l.entries == nil {
		l.entries = make(map[string]*antigravityRateEntry)
	}
	entry, ok := l.entries[credScope]
	if !ok {
		capacity := l.capacity
		if capacity <= 0 {
			capacity = antigravityRateLimiterCapacity
		}
		if len(l.entries) >= capacity {
			l.pruneIdleLocked(l.currentTime(), l.rpmWindow())
		}
		entry = newAntigravityRateEntry()
		l.entries[credScope] = entry
	}
	return entry
}

func (l *AntigravityRateLimiter) pruneIdleLocked(now time.Time, window time.Duration) {
	for scope, entry := range l.entries {
		entry.mu.Lock()
		entry.pruneTimestampsLocked(now, window)
		entry.pruneReservationsLocked(now)
		idle := entry.pending == 0 && entry.inFlight == 0 && len(entry.timestamps) == 0 && len(entry.reservations) == 0
		entry.mu.Unlock()
		if idle {
			delete(l.entries, scope)
		}
	}
}

func (l *AntigravityRateLimiter) currentTime() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *AntigravityRateLimiter) rpmWindow() time.Duration {
	if l.window > 0 {
		return l.window
	}
	return rpmWindow
}

func (l *AntigravityRateLimiter) startTimer(d time.Duration) (<-chan time.Time, func()) {
	if l.newTimer != nil {
		return l.newTimer(d)
	}
	return defaultNewTimer(d)
}

func defaultNewTimer(d time.Duration) (<-chan time.Time, func()) {
	timer := time.NewTimer(d)
	stop := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	return timer.C, stop
}

func newAntigravityRateEntry() *antigravityRateEntry {
	return &antigravityRateEntry{
		notify: make(chan struct{}),
	}
}

func (e *antigravityRateEntry) decrementPending() {
	e.mu.Lock()
	if e.pending > 0 {
		e.pending--
	}
	e.mu.Unlock()
}

func (e *antigravityRateEntry) releaseSlot() {
	e.mu.Lock()
	if e.inFlight > 0 {
		e.inFlight--
	}
	close(e.notify)
	e.notify = make(chan struct{})
	e.mu.Unlock()
}

// freeSlotsLocked returns how many more requests fit under both caps, counting
// in-flight, waiting, and reserved requests. At least one cap must be set.
// REQUIRES: caller holds e.mu.
func (e *antigravityRateEntry) freeSlotsLocked(now time.Time, window time.Duration, maxConcurrent, maxRPM int) int {
	e.pruneTimestampsLocked(now, window)
	e.pruneReservationsLocked(now)
	claimed := e.pending + len(e.reservations)
	free := math.MaxInt
	if maxConcurrent > 0 {
		free = maxConcurrent - e.inFlight - claimed
	}
	if maxRPM > 0 {
		free = min(free, maxRPM-len(e.timestamps)-claimed)
	}
	return max(free, 0)
}

func (e *antigravityRateEntry) pruneReservationsLocked(now time.Time) {
	for key, expiry := range e.reservations {
		if !expiry.After(now) {
			delete(e.reservations, key)
		}
	}
}

func (e *antigravityRateEntry) pruneTimestampsLocked(now time.Time, window time.Duration) {
	if len(e.timestamps) == 0 {
		return
	}
	cutoff := now.Add(-window)
	keep := 0
	for keep < len(e.timestamps) && !e.timestamps[keep].After(cutoff) {
		keep++
	}
	if keep == 0 {
		return
	}
	remaining := len(e.timestamps) - keep
	copy(e.timestamps, e.timestamps[keep:])
	e.timestamps = e.timestamps[:remaining]
	if remaining == 0 && cap(e.timestamps) > 64 {
		e.timestamps = nil
	}
}

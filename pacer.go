// Package pacer provides dynamic request pacing within fixed windows.
//
// The pacer enforces a fixed window size (Per, default 1s) with a maximum
// number of requests per window. Each Take recalculates spacing based on the
// remaining time and remaining requests in the current window, which keeps
// requests evenly distributed even after idle gaps.
//
// WithSlack allows a limited number of requests per window to skip the spacing
// delay while still respecting the per-window cap. TakeBurst enforces only the
// total window cap without spacing.
//
// Unlike token bucket or leaky bucket limiters, this pacer does not carry
// unused capacity across windows; it recalculates spacing to evenly distribute
// the remaining budget inside the current window.
package pacer

import (
	"math"
	"sync"
	"time"
)

// Clock allows swapping time sources in tests.
type Clock interface {
	Now() time.Time
	Sleep(time.Duration)
}

type realClock struct{}

func (realClock) Now() time.Time {
	return time.Now()
}

func (realClock) Sleep(d time.Duration) {
	time.Sleep(d)
}

// Option configures a DynamicPacer created by New.
type Option func(*config)

type config struct {
	per   time.Duration
	clock Clock
	slack int
}

func defaultConfig() config {
	return config{
		per:   time.Second,
		clock: realClock{},
		slack: 0,
	}
}

// Per sets the pacing window. The default is one second.
func Per(per time.Duration) Option {
	return func(cfg *config) {
		cfg.per = per
	}
}

// WithClock overrides the clock used by the pacer.
func WithClock(clock Clock) Option {
	return func(cfg *config) {
		cfg.clock = clock
	}
}

// WithSlack allows up to slack requests to skip spacing delays per window.
func WithSlack(slack int) Option {
	return func(cfg *config) {
		cfg.slack = slack
	}
}

// DynamicPacer ensures requests are evenly distributed over the remaining
// time in a fixed window, adjusting automatically after idle periods.
type DynamicPacer struct {
	mu          sync.Mutex
	windowSize  time.Duration
	maxRequests int

	windowStart    time.Time
	windowEnd      time.Time
	requestsDone   int
	lastRequestAt  time.Time
	hasLastRequest bool
	slack          int
	slackRemaining int
	clock          Clock

	waiters []*waiter
}

type waiter struct {
	spread bool
}

// New creates a new pacer for the given rate.
// It panics if rate <= 0, the configured window <= 0, slack < 0, clock is nil,
// or the initial window overflows time.Time.
func New(rate int, opts ...Option) *DynamicPacer {
	if rate <= 0 {
		panic("pacer: rate must be positive")
	}

	cfg := defaultConfig()
	for _, opt := range opts {
		opt(&cfg)
	}

	if cfg.per <= 0 {
		panic("pacer: window must be positive")
	}
	if cfg.clock == nil {
		panic("pacer: clock must be set")
	}
	if cfg.slack < 0 {
		panic("pacer: slack must be non-negative")
	}

	now := cfg.clock.Now()
	windowEnd := now.Add(cfg.per)
	if !windowEnd.After(now) {
		panic("pacer: window overflows time range")
	}

	return &DynamicPacer{
		windowSize:     cfg.per,
		maxRequests:    rate,
		windowStart:    now,
		windowEnd:      windowEnd,
		slack:          cfg.slack,
		slackRemaining: cfg.slack,
		clock:          cfg.clock,
	}
}

// Take blocks until the calculated interval passes and returns the execution time.
func (s *DynamicPacer) Take() time.Time {
	return s.take(true)
}

// TakeBurst enforces the total window limit but does not spread requests.
func (s *DynamicPacer) TakeBurst() time.Time {
	return s.take(false)
}

func (s *DynamicPacer) activeClock() Clock {
	if s.clock == nil {
		return realClock{}
	}
	return s.clock
}

func (s *DynamicPacer) take(spread bool) time.Time {
	clock := s.activeClock()
	var w *waiter
	defer func() {
		if w != nil {
			s.removeWaiter(w)
		}
	}()

	for {
		admitted, now, target := s.step(clock, spread, &w)
		if admitted {
			w = nil
			return now
		}

		// target.Sub(now) saturates at math.MaxInt64, naturally chunking waits
		// longer than a single time.Duration (~292 years).
		if remaining := target.Sub(now); remaining > 0 {
			clock.Sleep(remaining)
		}
	}
}

func (s *DynamicPacer) step(clock Clock, spread bool, wp **waiter) (admitted bool, now time.Time, target time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now = clock.Now()
	admitted, target = s.tryAdmitOrPlanLocked(now, spread, wp)
	return admitted, now, target
}

func (s *DynamicPacer) removeWaiter(w *waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeWaiterLocked(w)
}

func (s *DynamicPacer) removeWaiterLocked(w *waiter) {
	if w == nil {
		return
	}
	for i, cur := range s.waiters {
		if cur == w {
			copy(s.waiters[i:], s.waiters[i+1:])
			s.waiters[len(s.waiters)-1] = nil
			s.waiters = s.waiters[:len(s.waiters)-1]
			return
		}
	}
}

func (s *DynamicPacer) waitersAheadLocked(w *waiter) int {
	if w == nil {
		return len(s.waiters)
	}
	for i, cur := range s.waiters {
		if cur == w {
			return i
		}
	}
	return len(s.waiters)
}

func (s *DynamicPacer) ensureQueuedLocked(spread bool, wp **waiter) {
	if *wp != nil {
		return
	}
	w := &waiter{spread: spread}
	s.waiters = append(s.waiters, w)
	*wp = w
}

func addWindows(start time.Time, windowSize time.Duration, count int) time.Time {
	t := start
	maxStep := int(math.MaxInt64 / int64(windowSize))
	if maxStep <= 0 {
		maxStep = 1
	}
	for count > 0 {
		step := count
		if step > maxStep {
			step = maxStep
		}
		next := t.Add(time.Duration(step) * windowSize)
		if !next.After(t) {
			return t
		}
		t = next
		count -= step
	}
	return t
}

func (s *DynamicPacer) advanceWindowLocked(now time.Time) {
	if now.Before(s.windowEnd) {
		return
	}
	var nextStart time.Time
	if elapsed := now.Sub(s.windowStart); elapsed < math.MaxInt64 {
		intervalsPassed := elapsed / s.windowSize
		nextStart = s.windowStart.Add(intervalsPassed * s.windowSize)
	} else {
		nextStart = now
	}
	nextEnd := nextStart.Add(s.windowSize)
	if !nextStart.After(s.windowStart) || !nextEnd.After(nextStart) {
		// Reached upper time.Time boundary; avoid invalid or non-advancing windows.
		s.windowStart = now
		s.windowEnd = now
	} else {
		s.windowStart = nextStart
		s.windowEnd = nextEnd
	}
	s.requestsDone = 0
	s.lastRequestAt = time.Time{}
	s.hasLastRequest = false
	s.slackRemaining = s.slack
}

func (s *DynamicPacer) admitLocked(now time.Time, w *waiter) {
	s.removeWaiterLocked(w)
	s.requestsDone++
	if !s.hasLastRequest || now.After(s.lastRequestAt) {
		s.lastRequestAt = now
	}
	s.hasLastRequest = true
}

func (s *DynamicPacer) tryAdmitOrPlanLocked(now time.Time, spread bool, wp **waiter) (admitted bool, target time.Time) {
	// 1. Shift window if current time has passed the active window boundary.
	s.advanceWindowLocked(now)

	requestsLeft := s.maxRequests - s.requestsDone
	ahead := s.waitersAheadLocked(*wp)

	// 2. Current window has no capacity left for this waiter (after earlier queued waiters).
	if ahead >= requestsLeft {
		overflow := ahead - requestsLeft
		windowsAhead := 1 + overflow/s.maxRequests
		futureWindowStart := addWindows(s.windowStart, s.windowSize, windowsAhead)
		target = futureWindowStart
		if spread {
			slotInWindow := overflow % s.maxRequests
			slotInterval := s.windowSize / time.Duration(s.maxRequests)
			if offset := time.Duration(slotInWindow) * slotInterval; offset > 0 {
				if next := futureWindowStart.Add(offset); next.After(futureWindowStart) {
					target = next
				}
			}
		}
		if !target.After(now) {
			// Saturated at the upper time.Time boundary; admit rather than spin.
			s.admitLocked(now, *wp)
			return true, now
		}
		s.ensureQueuedLocked(spread, wp)
		return false, target
	}

	// 3. Wait if clock is currently before the active window start.
	effectiveNow := now
	beforeWindow := now.Before(s.windowStart)
	if beforeWindow {
		effectiveNow = s.windowStart
	}

	if !spread {
		if beforeWindow {
			s.ensureQueuedLocked(spread, wp)
			return false, effectiveNow
		}
		s.admitLocked(now, *wp)
		return true, now
	}

	// 4. Dynamic spacing within the current window.
	// Divide remaining time by (requestsLeft + 1) so the final request leaves
	// one full spacing interval before windowEnd instead of colliding with the
	// next window boundary on small timer overruns.
	base := effectiveNow
	if s.hasLastRequest && s.lastRequestAt.After(base) {
		base = s.lastRequestAt
	}
	timeLeft := s.windowEnd.Sub(base)
	if timeLeft < 0 {
		timeLeft = 0
	}

	var targetTime time.Time
	if s.hasLastRequest {
		interval := timeLeft / time.Duration(requestsLeft+1)
		targetTime = s.lastRequestAt.Add(time.Duration(ahead+1) * interval)
	} else if ahead > 0 {
		interval := timeLeft / time.Duration(requestsLeft)
		targetTime = effectiveNow.Add(time.Duration(ahead) * interval)
	} else {
		targetTime = effectiveNow
	}

	if s.windowEnd.After(s.windowStart) {
		maxTarget := s.windowEnd.Add(-time.Nanosecond)
		if targetTime.After(maxTarget) {
			targetTime = maxTarget
		}
	}
	if targetTime.Before(effectiveNow) {
		targetTime = effectiveNow
	}

	if !beforeWindow {
		if !targetTime.After(now) {
			s.admitLocked(now, *wp)
			return true, now
		}
		if ahead == 0 && s.slackRemaining > 0 {
			s.slackRemaining--
			s.admitLocked(now, *wp)
			return true, now
		}
	}

	s.ensureQueuedLocked(spread, wp)
	return false, targetTime
}

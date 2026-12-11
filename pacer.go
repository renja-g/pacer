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
	"math/bits"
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

	// FIFO baton: at most one caller actively sleeps/paces at a time while
	// queued callers wait in arrival order on their channel.
	busy         bool
	burstPending int
	queue        []chan struct{}
	queueHead    int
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
	windowEnd := mustAddWindow(now, cfg.per)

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

func mustAddWindow(start time.Time, d time.Duration) time.Time {
	end := start.Add(d)
	if !end.After(start) || end.Sub(start) != d {
		panic("pacer: window overflows time range")
	}
	return end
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

	admitted, now, target, waitCh := s.acquireOrAdmit(clock, spread)
	if admitted {
		return now
	}
	if waitCh != nil {
		<-waitCh
	}
	defer s.releaseTurn(spread)

	var waited bool
	var waitedTarget time.Time
	if waitCh == nil {
		waited = true
		waitedTarget = target
		if remaining := target.Sub(now); remaining > 0 {
			clock.Sleep(remaining)
		}
	}

	for {
		ok, cur, nextTarget := s.tryAdmitWithClock(clock, spread, waited, waitedTarget)
		if ok {
			return cur
		}
		waited = true
		waitedTarget = nextTarget
		if remaining := nextTarget.Sub(cur); remaining > 0 {
			clock.Sleep(remaining)
		}
	}
}

func (s *DynamicPacer) queueLenLocked() int {
	return len(s.queue) - s.queueHead
}

func (s *DynamicPacer) acquireOrAdmit(clock Clock, spread bool) (admitted bool, now, target time.Time, waitCh chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.busy {
		// Allow TakeBurst to claim spare capacity while a spread caller sleeps,
		// as long as no earlier burst caller is waiting and enough permits remain
		// for the active head and all queued waiters.
		if !spread && s.burstPending == 0 {
			now = clock.Now()
			s.advanceWindowLocked(now)
			if !now.Before(s.windowStart) && s.maxRequests-s.requestsDone > 1+s.queueLenLocked() {
				s.admitLocked(now, false, false, time.Time{})
				return true, now, time.Time{}, nil
			}
		}
		if !spread {
			s.burstPending++
		}
		waitCh = make(chan struct{})
		s.queue = append(s.queue, waitCh)
		return false, time.Time{}, time.Time{}, waitCh
	}

	now = clock.Now()
	if ok, nextTarget := s.tryAdmitLocked(now, spread, false, time.Time{}); ok {
		return true, now, time.Time{}, nil
	} else {
		s.busy = true
		if !spread {
			s.burstPending++
		}
		return false, now, nextTarget, nil
	}
}

func (s *DynamicPacer) tryAdmitWithClock(clock Clock, spread, waited bool, waitedTarget time.Time) (bool, time.Time, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := clock.Now()
	ok, target := s.tryAdmitLocked(now, spread, waited, waitedTarget)
	return ok, now, target
}

func (s *DynamicPacer) releaseTurn(spread bool) {
	s.mu.Lock()
	if !spread {
		s.burstPending--
	}
	if s.queueHead < len(s.queue) {
		next := s.queue[s.queueHead]
		s.queue[s.queueHead] = nil
		s.queueHead++
		if s.queueHead == len(s.queue) {
			s.queue = s.queue[:0]
			s.queueHead = 0
		} else if s.queueHead >= 64 && s.queueHead*2 >= len(s.queue) {
			n := copy(s.queue, s.queue[s.queueHead:])
			clear(s.queue[n:])
			s.queue = s.queue[:n]
			s.queueHead = 0
		}
		s.mu.Unlock()
		close(next)
		return
	}
	s.busy = false
	s.mu.Unlock()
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
		// Preserve exact window phase across jumps >= math.MaxInt64 ns (~292 years).
		dSec := uint64(now.Unix()) - uint64(s.windowStart.Unix())
		dNsec := now.Nanosecond() - s.windowStart.Nanosecond()
		if dNsec < 0 {
			dSec--
			dNsec += 1_000_000_000
		}
		hi, lo := bits.Mul64(dSec, 1_000_000_000)
		lo, carry := bits.Add64(lo, uint64(dNsec), 0)
		hi += carry
		w := uint64(s.windowSize)
		_, rem := bits.Div64(hi%w, lo, w)
		nextStart = now.Add(-time.Duration(rem))
	}

	nextEnd := mustAddWindow(nextStart, s.windowSize)
	s.windowStart = nextStart
	s.windowEnd = nextEnd
	s.requestsDone = 0
	s.lastRequestAt = time.Time{}
	s.hasLastRequest = false
	s.slackRemaining = s.slack
}

func (s *DynamicPacer) admitLocked(now time.Time, spread, waited bool, waitedTarget time.Time) {
	anchor := now
	if spread && waited && !waitedTarget.Before(s.windowStart) && !waitedTarget.After(now) {
		anchor = waitedTarget
	}
	s.requestsDone++
	if !s.hasLastRequest || anchor.After(s.lastRequestAt) {
		s.lastRequestAt = anchor
	}
	s.hasLastRequest = true
}

func (s *DynamicPacer) tryAdmitLocked(now time.Time, spread, waited bool, waitedTarget time.Time) (admitted bool, target time.Time) {
	// 1. Shift window if current time has passed the active window boundary.
	s.advanceWindowLocked(now)

	requestsLeft := s.maxRequests - s.requestsDone
	if requestsLeft <= 0 {
		return false, s.windowEnd
	}

	effectiveNow := now
	beforeWindow := now.Before(s.windowStart)
	if beforeWindow {
		effectiveNow = s.windowStart
	}

	if !spread {
		if beforeWindow {
			return false, effectiveNow
		}
		s.admitLocked(now, false, waited, waitedTarget)
		return true, now
	}

	// 2. Dynamic spacing within the current window.
	// Divide remaining time by (requestsLeft + 1) so the final request leaves
	// one full spacing interval before windowEnd.
	targetTime := effectiveNow
	if s.hasLastRequest {
		timeLeft := s.windowEnd.Sub(s.lastRequestAt)
		var interval time.Duration
		if timeLeft > 0 && requestsLeft < math.MaxInt64 {
			interval = timeLeft / time.Duration(requestsLeft+1)
		}
		targetTime = s.lastRequestAt.Add(interval)
		if maxTarget := s.windowEnd.Add(-time.Nanosecond); targetTime.After(maxTarget) {
			targetTime = maxTarget
		}
		if targetTime.Before(effectiveNow) {
			targetTime = effectiveNow
		}
	}

	if beforeWindow {
		if targetTime.After(effectiveNow) && s.slackRemaining > 0 {
			return false, effectiveNow
		}
		return false, targetTime
	}

	if !targetTime.After(now) {
		s.admitLocked(now, true, waited, waitedTarget)
		return true, now
	}
	if s.slackRemaining > 0 {
		s.slackRemaining--
		s.admitLocked(now, false, false, time.Time{})
		return true, now
	}

	return false, targetTime
}

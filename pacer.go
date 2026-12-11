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
}

type reservation struct {
	target    time.Time
	windowEnd time.Time
}

// New creates a new pacer for the given rate.
// It panics if rate <= 0, the configured window <= 0, or slack < 0.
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

	return &DynamicPacer{
		windowSize:     cfg.per,
		maxRequests:    rate,
		windowStart:    now,
		windowEnd:      now.Add(cfg.per),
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

func (s *DynamicPacer) nextReservation(clock Clock, spread bool) (time.Time, reservation) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := clock.Now()
	return now, s.reserveLocked(now, spread)
}

func (s *DynamicPacer) take(spread bool) time.Time {
	clock := s.activeClock()

	for {
		now, res := s.nextReservation(clock, spread)

		if !res.target.After(now) {
			return now
		}

		// Sleep only until the reservation deadline and handle waits longer
		// than a single time.Duration (~292 years) in chunks.
		cur := clock.Now()
		for cur.Before(res.windowEnd) {
			remaining := res.target.Sub(cur)
			if remaining <= 0 {
				break
			}
			clock.Sleep(remaining)
			next := clock.Now()
			if !next.After(cur) {
				// Non-advancing clock (e.g. fixed test clock): avoid spinning.
				break
			}
			cur = next
		}

		if !cur.Before(res.windowEnd) {
			// The reserved window elapsed before execution; re-reserve in the active window.
			continue
		}
		if cur.After(res.target) {
			return cur
		}
		return res.target
	}
}

// reserve calculates the required wait time without blocking.
func (s *DynamicPacer) reserve(now time.Time, spread bool) time.Duration {
	s.mu.Lock()
	res := s.reserveLocked(now, spread)
	s.mu.Unlock()

	if !res.target.After(now) {
		return 0
	}
	return res.target.Sub(now)
}

func (s *DynamicPacer) reserveLocked(now time.Time, spread bool) reservation {
	// 1. Shift window if current time has passed the active window boundary.
	if !now.Before(s.windowEnd) {
		for !now.Before(s.windowEnd) {
			elapsed := now.Sub(s.windowStart)
			intervalsPassed := elapsed / s.windowSize
			if intervalsPassed <= 0 {
				intervalsPassed = 1
			}
			s.windowStart = s.windowStart.Add(intervalsPassed * s.windowSize)
			s.windowEnd = s.windowStart.Add(s.windowSize)
		}
		s.requestsDone = 0
		s.lastRequestAt = time.Time{}
		s.hasLastRequest = false
		s.slackRemaining = s.slack
	}

	effectiveNow := now
	if effectiveNow.Before(s.windowStart) {
		effectiveNow = s.windowStart
	}

	requestsLeft := s.maxRequests - s.requestsDone

	// 2. Window exhausted
	if requestsLeft <= 0 {
		s.windowStart = s.windowEnd
		s.windowEnd = s.windowStart.Add(s.windowSize)
		s.requestsDone = 1
		s.lastRequestAt = s.windowStart
		s.hasLastRequest = true
		s.slackRemaining = s.slack
		return reservation{
			target:    s.windowStart,
			windowEnd: s.windowEnd,
		}
	}

	if !spread {
		s.requestsDone++
		if !s.hasLastRequest || effectiveNow.After(s.lastRequestAt) {
			s.lastRequestAt = effectiveNow
		}
		s.hasLastRequest = true
		return reservation{
			target:    effectiveNow,
			windowEnd: s.windowEnd,
		}
	}

	// 3. Dynamic spacing
	base := effectiveNow
	if s.hasLastRequest && s.lastRequestAt.After(base) {
		base = s.lastRequestAt
	}
	timeLeft := s.windowEnd.Sub(base)
	if timeLeft < 0 {
		timeLeft = 0
	}
	interval := timeLeft / time.Duration(requestsLeft)

	targetTime := effectiveNow
	maxTarget := s.windowEnd.Add(-time.Nanosecond)

	// 4. Target calculation
	var delay time.Duration
	if s.hasLastRequest {
		targetTime = s.lastRequestAt.Add(interval)
		if targetTime.After(maxTarget) {
			targetTime = maxTarget
		}
		if targetTime.Before(effectiveNow) {
			targetTime = effectiveNow
		}
		delay = targetTime.Sub(effectiveNow)
	}

	if delay > 0 && s.slackRemaining > 0 {
		s.slackRemaining--
		targetTime = effectiveNow
	}

	s.requestsDone++
	if !s.hasLastRequest || targetTime.After(s.lastRequestAt) {
		s.lastRequestAt = targetTime
	}
	s.hasLastRequest = true

	return reservation{
		target:    targetTime,
		windowEnd: s.windowEnd,
	}
}

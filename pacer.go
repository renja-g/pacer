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
	"sort"
	"sync"
	"sync/atomic"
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

type turnEntry struct {
	seq uint64
	ch  chan struct{}
}

type turnQueue struct {
	busy    bool
	headSeq uint64
	entries []turnEntry
	head    int
}

func (q *turnQueue) len() int {
	return len(q.entries) - q.head
}

func (q *turnQueue) countBefore(seq uint64) int {
	if !q.busy {
		return 0
	}
	n := 0
	if q.headSeq < seq {
		n = 1
	}
	tail := q.entries[q.head:]
	if len(tail) == 0 {
		return n
	}
	if tail[len(tail)-1].seq < seq {
		return n + len(tail)
	}
	return n + sort.Search(len(tail), func(i int) bool {
		return tail[i].seq >= seq
	})
}

func (q *turnQueue) acquire(seq uint64) chan struct{} {
	if !q.busy {
		q.busy = true
		q.headSeq = seq
		return nil
	}
	ch := make(chan struct{})
	q.entries = append(q.entries, turnEntry{seq: seq, ch: ch})
	return ch
}

const maxRetainedQueueCap = 64

func (q *turnQueue) release() chan struct{} {
	if q.head < len(q.entries) {
		next := q.entries[q.head]
		q.entries[q.head] = turnEntry{}
		q.head++
		q.headSeq = next.seq
		if q.head == len(q.entries) {
			if cap(q.entries) > maxRetainedQueueCap {
				q.entries = nil
			} else {
				q.entries = q.entries[:0]
			}
			q.head = 0
		} else if q.head >= maxRetainedQueueCap && q.head*2 >= len(q.entries) {
			rem := len(q.entries) - q.head
			if cap(q.entries) > maxRetainedQueueCap && rem*4 < cap(q.entries) {
				shrunk := make([]turnEntry, rem, max(rem*2, maxRetainedQueueCap))
				copy(shrunk, q.entries[q.head:])
				q.entries = shrunk
			} else {
				n := copy(q.entries, q.entries[q.head:])
				clear(q.entries[n:])
				q.entries = q.entries[:n]
			}
			q.head = 0
		}
		return next.ch
	}
	q.busy = false
	q.headSeq = 0
	return nil
}

// DynamicPacer ensures requests are evenly distributed over the remaining
// time in a fixed window, adjusting automatically after idle periods.
type DynamicPacer struct {
	mu          sync.Mutex
	windowSize  time.Duration
	maxRequests int

	useMono        bool
	monoOrigin     time.Time
	windowStart    time.Time
	windowEnd      time.Time
	requestsDone   int
	lastRequestAt  time.Time
	hasLastRequest bool
	slack          int
	slackRemaining int
	clock          Clock

	stateVersion atomic.Uint64

	// Separate FIFO turn queues for spread (Take) and burst (TakeBurst) callers,
	// ordered by arrival seq so bursts can claim spare capacity and recheck on
	// window rollover independently of sleeping spread callers without stealing
	// permits from earlier waiters.
	nextSeq uint64
	spreadQ turnQueue
	burstQ  turnQueue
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
	_, useMono := cfg.clock.(realClock)
	windowStart := now
	if useMono {
		// Anchor default clock pacing to monotonic elapsed offsets from monoOrigin
		// so even very long windows (e.g. 200 years) remain immune to wall-clock steps.
		windowStart = time.Unix(0, 0)
	}
	windowEnd := mustAddWindow(windowStart, cfg.per)

	return &DynamicPacer{
		windowSize:     cfg.per,
		maxRequests:    rate,
		useMono:        useMono,
		monoOrigin:     now,
		windowStart:    windowStart,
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

func (s *DynamicPacer) queuesFor(spread bool) (own, other *turnQueue) {
	if spread {
		return &s.spreadQ, &s.burstQ
	}
	return &s.burstQ, &s.spreadQ
}

func (s *DynamicPacer) pacerTime(now time.Time) time.Time {
	if s.useMono {
		return time.Unix(0, 0).Add(now.Sub(s.monoOrigin))
	}
	return now
}

func (s *DynamicPacer) take(spread bool) time.Time {
	clock := s.activeClock()

	admitted, now, target, seq, waitCh := s.acquireOrAdmit(clock, spread)
	if admitted {
		return now
	}
	backlogged := waitCh != nil
	if waitCh != nil {
		<-waitCh
	}
	holdingTurn := true
	defer func() {
		if holdingTurn {
			s.releaseTurn(spread)
		}
	}()

	var timerWaited bool
	var waitedTarget time.Time
	if waitCh == nil {
		backlogged = true
		timerWaited = true
		waitedTarget = target
		if remaining := target.Sub(s.pacerTime(clock.Now())); remaining > 0 {
			clock.Sleep(remaining)
		}
	}

	for {
		ok, cur, nextTarget, nextCh := s.tryAdmitWithClock(clock, spread, seq, backlogged, timerWaited, waitedTarget)
		if ok {
			holdingTurn = false
			if nextCh != nil {
				close(nextCh)
			}
			return cur
		}
		backlogged = true
		timerWaited = true
		waitedTarget = nextTarget
		if remaining := nextTarget.Sub(s.pacerTime(clock.Now())); remaining > 0 {
			clock.Sleep(remaining)
		}
	}
}

func (s *DynamicPacer) acquireOrAdmit(clock Clock, spread bool) (admitted bool, now, target time.Time, seq uint64, waitCh chan struct{}) {
	if s.useMono {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.acquireOrAdmitLocked(clock.Now(), spread)
	}

	for {
		ver := s.stateVersion.Load()
		now = clock.Now()
		if matched, ok, execAt, nextTarget, nextSeq, ch := s.acquireOrAdmitVersioned(ver, now, spread); matched {
			return ok, execAt, nextTarget, nextSeq, ch
		}
	}
}

func (s *DynamicPacer) acquireOrAdmitVersioned(ver uint64, now time.Time, spread bool) (matched, admitted bool, execAt, target time.Time, seq uint64, waitCh chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stateVersion.Load() != ver {
		return false, false, time.Time{}, time.Time{}, 0, nil
	}
	admitted, execAt, target, seq, waitCh = s.acquireOrAdmitLocked(now, spread)
	return true, admitted, execAt, target, seq, waitCh
}

func (s *DynamicPacer) acquireOrAdmitLocked(now time.Time, spread bool) (admitted bool, execAt, target time.Time, seq uint64, waitCh chan struct{}) {
	own, other := s.queuesFor(spread)
	if own.busy {
		s.nextSeq++
		seq = s.nextSeq
		waitCh = own.acquire(seq)
		return false, time.Time{}, time.Time{}, seq, waitCh
	}

	pNow := s.pacerTime(now)
	s.nextSeq++
	seq = s.nextSeq
	if ok, nextTarget := s.tryAdmitLocked(pNow, spread, false, false, time.Time{}, other.countBefore(seq)); ok {
		return true, now, time.Time{}, 0, nil
	} else {
		own.acquire(seq)
		return false, now, nextTarget, seq, nil
	}
}

func (s *DynamicPacer) tryAdmitWithClock(clock Clock, spread bool, seq uint64, backlogged, timerWaited bool, waitedTarget time.Time) (ok bool, now, target time.Time, nextCh chan struct{}) {
	if s.useMono {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.tryAdmitWithNowLocked(clock.Now(), spread, seq, backlogged, timerWaited, waitedTarget)
	}

	for {
		ver := s.stateVersion.Load()
		now = clock.Now()
		if matched, admitted, execAt, nextTarget, ch := s.tryAdmitVersioned(ver, now, spread, seq, backlogged, timerWaited, waitedTarget); matched {
			return admitted, execAt, nextTarget, ch
		}
	}
}

func (s *DynamicPacer) tryAdmitVersioned(ver uint64, now time.Time, spread bool, seq uint64, backlogged, timerWaited bool, waitedTarget time.Time) (matched, ok bool, execAt, target time.Time, nextCh chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stateVersion.Load() != ver {
		return false, false, time.Time{}, time.Time{}, nil
	}
	ok, execAt, target, nextCh = s.tryAdmitWithNowLocked(now, spread, seq, backlogged, timerWaited, waitedTarget)
	return true, ok, execAt, target, nextCh
}

func (s *DynamicPacer) tryAdmitWithNowLocked(now time.Time, spread bool, seq uint64, backlogged, timerWaited bool, waitedTarget time.Time) (ok bool, execAt, target time.Time, nextCh chan struct{}) {
	own, other := s.queuesFor(spread)
	pNow := s.pacerTime(now)
	ok, target = s.tryAdmitLocked(pNow, spread, backlogged, timerWaited, waitedTarget, other.countBefore(seq))
	if ok {
		// Release the turn under the same lock that committed admission so no
		// concurrent caller can double-count this request as both admitted and reserved.
		nextCh = own.release()
	}
	return ok, now, target, nextCh
}

func (s *DynamicPacer) releaseTurn(spread bool) {
	s.mu.Lock()
	own, _ := s.queuesFor(spread)
	next := own.release()
	s.mu.Unlock()
	if next != nil {
		close(next)
	}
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
	s.stateVersion.Add(1)
}

func (s *DynamicPacer) admitLocked(now time.Time, spread, useAnchor bool, anchorTarget time.Time) {
	anchor := now
	if spread && useAnchor && !anchorTarget.Before(s.windowStart) && !anchorTarget.After(now) {
		anchor = anchorTarget
	}
	s.requestsDone++
	if !s.hasLastRequest || anchor.After(s.lastRequestAt) {
		s.lastRequestAt = anchor
	}
	s.hasLastRequest = true
	s.stateVersion.Add(1)
}

func (s *DynamicPacer) tryAdmitLocked(now time.Time, spread, backlogged, timerWaited bool, waitedTarget time.Time, reservedForOther int) (admitted bool, target time.Time) {
	// 1. Shift window if current time has passed the active window boundary.
	s.advanceWindowLocked(now)

	available := s.maxRequests - s.requestsDone - reservedForOther
	if available <= 0 {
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
		s.admitLocked(now, false, false, time.Time{})
		return true, now
	}

	// 2. If a sleeping spread caller already overran its target's window into a
	// later window with an available permit, admit it immediately so younger
	// bursts at window boundaries cannot starve it across windows.
	if !beforeWindow && timerWaited && waitedTarget.Before(s.windowStart) {
		s.admitLocked(now, false, false, time.Time{})
		return true, now
	}

	// 3. Dynamic spacing within the current window.
	// Divide remaining time by (available + 1) so the final request leaves
	// one full spacing interval before windowEnd.
	targetTime := effectiveNow
	anchorTarget := waitedTarget
	hasAnchor := timerWaited
	if s.hasLastRequest {
		timeLeft := s.windowEnd.Sub(s.lastRequestAt)
		var interval time.Duration
		if timeLeft > 0 {
			interval = timeLeft / time.Duration(available+1)
		}
		scheduled := s.lastRequestAt.Add(interval)
		if maxTarget := s.windowEnd.Add(-time.Nanosecond); scheduled.After(maxTarget) {
			scheduled = maxTarget
		}
		if !hasAnchor || scheduled.After(anchorTarget) {
			anchorTarget = scheduled
			hasAnchor = true
		}
		targetTime = scheduled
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
		s.admitLocked(now, true, backlogged && hasAnchor, anchorTarget)
		return true, now
	}
	if s.slackRemaining > 0 {
		s.slackRemaining--
		s.admitLocked(now, false, false, time.Time{})
		return true, now
	}

	return false, targetTime
}

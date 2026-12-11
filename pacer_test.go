package pacer

import (
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	now   time.Time
	slept []time.Duration
}

func (f *fakeClock) Now() time.Time {
	return f.now
}

func (f *fakeClock) Sleep(d time.Duration) {
	f.slept = append(f.slept, d)
	f.now = f.now.Add(d)
}

type benchClock struct {
	now atomic.Int64
}

func newBenchClock(start time.Time) *benchClock {
	clock := &benchClock{}
	clock.now.Store(start.UnixNano())
	return clock
}

func (b *benchClock) Now() time.Time {
	return time.Unix(0, b.now.Load())
}

func (b *benchClock) Sleep(d time.Duration) {
	b.now.Add(int64(d))
}

func TestNewOptions(t *testing.T) {
	baseTime := time.Unix(0, 0)

	type testCase struct {
		name           string
		rate           int
		per            time.Duration
		slack          int
		useFakeClock   bool
		wantWindowSize time.Duration
		wantSlack      int
		wantClockType  string
	}

	cases := []testCase{
		{
			name:           "defaults",
			rate:           10,
			wantWindowSize: time.Second,
			wantSlack:      0,
			wantClockType:  "real",
		},
		{
			name:           "custom-per-slack-clock",
			rate:           5,
			per:            10 * time.Second,
			slack:          2,
			useFakeClock:   true,
			wantWindowSize: 10 * time.Second,
			wantSlack:      2,
			wantClockType:  "fake",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []Option
			var fc *fakeClock

			if tc.per != 0 {
				opts = append(opts, Per(tc.per))
			}
			if tc.slack != 0 {
				opts = append(opts, WithSlack(tc.slack))
			}
			if tc.useFakeClock {
				fc = &fakeClock{now: baseTime}
				opts = append(opts, WithClock(fc))
			}

			pacer := New(tc.rate, opts...)

			if pacer.windowSize != tc.wantWindowSize {
				t.Fatalf("windowSize = %v, want %v", pacer.windowSize, tc.wantWindowSize)
			}
			if pacer.slack != tc.wantSlack {
				t.Fatalf("slack = %d, want %d", pacer.slack, tc.wantSlack)
			}
			if pacer.slackRemaining != tc.wantSlack {
				t.Fatalf("slackRemaining = %d, want %d", pacer.slackRemaining, tc.wantSlack)
			}

			if tc.wantClockType == "real" {
				if _, ok := pacer.clock.(realClock); !ok {
					t.Fatalf("clock = %T, want realClock", pacer.clock)
				}
				if !strings.Contains(pacer.windowStart.String(), "m=") {
					t.Fatalf("windowStart = %q, want monotonic clock reading", pacer.windowStart.String())
				}
				return
			}

			if pacer.clock != fc {
				t.Fatalf("clock = %v, want %v", pacer.clock, fc)
			}
			if !pacer.windowStart.Equal(baseTime) {
				t.Fatalf("windowStart = %v, want %v", pacer.windowStart, baseTime)
			}
			if !pacer.windowEnd.Equal(baseTime.Add(tc.wantWindowSize)) {
				t.Fatalf("windowEnd = %v, want %v", pacer.windowEnd, baseTime.Add(tc.wantWindowSize))
			}
		})
	}
}

func TestNewPanics(t *testing.T) {
	type testCase struct {
		name string
		rate int
		opts []Option
	}

	cases := []testCase{
		{
			name: "rate-zero",
			rate: 0,
		},
		{
			name: "per-zero",
			rate: 1,
			opts: []Option{Per(0)},
		},
		{
			name: "slack-negative",
			rate: 1,
			opts: []Option{WithSlack(-1)},
		},
		{
			name: "clock-nil",
			rate: 1,
			opts: []Option{WithClock(nil)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic")
				}
			}()

			_ = New(tc.rate, tc.opts...)
		})
	}
}

func TestDynamicPacerReserveSlack(t *testing.T) {
	windowStart := time.Unix(0, 0)

	type testCase struct {
		name               string
		slack              int
		calls              []time.Duration
		wantDelays         []time.Duration
		wantSlackRemaining int
		wantLastRequest    time.Time
	}

	cases := []testCase{
		{
			name:               "no-slack",
			slack:              0,
			calls:              []time.Duration{0, 1 * time.Second},
			wantDelays:         []time.Duration{0, 8 * time.Second},
			wantSlackRemaining: 0,
			wantLastRequest:    windowStart.Add(9 * time.Second),
		},
		{
			name:               "slack-skips-delay",
			slack:              1,
			calls:              []time.Duration{0, 1 * time.Second},
			wantDelays:         []time.Duration{0, 0},
			wantSlackRemaining: 0,
			wantLastRequest:    windowStart.Add(1 * time.Second),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			windowSize := 10 * time.Second
			pacer := &DynamicPacer{
				windowSize:     windowSize,
				maxRequests:    2,
				windowStart:    windowStart,
				windowEnd:      windowStart.Add(windowSize),
				slack:          tc.slack,
				slackRemaining: tc.slack,
			}

			if len(tc.calls) != len(tc.wantDelays) {
				t.Fatalf("test case %q has mismatched calls and delays", tc.name)
			}

			for i, offset := range tc.calls {
				now := windowStart.Add(offset)
				delay := pacer.reserve(now, true)
				if delay != tc.wantDelays[i] {
					t.Fatalf("call %d delay = %v, want %v", i, delay, tc.wantDelays[i])
				}
			}

			if pacer.slackRemaining != tc.wantSlackRemaining {
				t.Fatalf("slackRemaining = %d, want %d", pacer.slackRemaining, tc.wantSlackRemaining)
			}
			if !pacer.lastRequestAt.Equal(tc.wantLastRequest) {
				t.Fatalf("lastRequestAt = %v, want %v", pacer.lastRequestAt, tc.wantLastRequest)
			}
		})
	}
}

func TestDynamicPacerReserve(t *testing.T) {
	windowStart := time.Unix(0, 0)

	type testCase struct {
		name             string
		spread           bool
		calls            []time.Duration
		wantDelays       []time.Duration
		wantRequestsDone int
		wantLastRequest  time.Time
		wantWindowStart  time.Time
	}

	cases := []testCase{
		{
			name:             "spread-true",
			spread:           true,
			calls:            []time.Duration{0, 1 * time.Second},
			wantDelays:       []time.Duration{0, 8 * time.Second},
			wantRequestsDone: 2,
			wantLastRequest:  windowStart.Add(9 * time.Second),
			wantWindowStart:  windowStart,
		},
		{
			name:             "spread-false",
			spread:           false,
			calls:            []time.Duration{0, 1 * time.Second, 2 * time.Second},
			wantDelays:       []time.Duration{0, 0, 8 * time.Second},
			wantRequestsDone: 1,
			wantLastRequest:  windowStart.Add(10 * time.Second),
			wantWindowStart:  windowStart.Add(10 * time.Second),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			windowSize := 10 * time.Second
			pacer := &DynamicPacer{
				windowSize:  windowSize,
				maxRequests: 2,
				windowStart: windowStart,
				windowEnd:   windowStart.Add(windowSize),
			}

			if len(tc.calls) != len(tc.wantDelays) {
				t.Fatalf("test case %q has mismatched calls and delays", tc.name)
			}

			for i, offset := range tc.calls {
				now := windowStart.Add(offset)
				delay := pacer.reserve(now, tc.spread)
				if delay != tc.wantDelays[i] {
					t.Fatalf("call %d delay = %v, want %v", i, delay, tc.wantDelays[i])
				}
			}

			if pacer.requestsDone != tc.wantRequestsDone {
				t.Fatalf("requestsDone = %d, want %d", pacer.requestsDone, tc.wantRequestsDone)
			}
			if !pacer.lastRequestAt.Equal(tc.wantLastRequest) {
				t.Fatalf("lastRequestAt = %v, want %v", pacer.lastRequestAt, tc.wantLastRequest)
			}
			if !pacer.windowStart.Equal(tc.wantWindowStart) {
				t.Fatalf("windowStart = %v, want %v", pacer.windowStart, tc.wantWindowStart)
			}
		})
	}
}

func TestDynamicPacerReserveFutureWindowStart(t *testing.T) {
	windowStart := time.Unix(0, 0).Add(10 * time.Second)
	now := windowStart.Add(-5 * time.Second)

	type testCase struct {
		name             string
		spread           bool
		wantDelay        time.Duration
		wantRequestsDone int
		wantLastRequest  time.Time
		wantWindowStart  time.Time
	}

	cases := []testCase{
		{
			name:             "burst-waits-until-window-start",
			spread:           false,
			wantDelay:        5 * time.Second,
			wantRequestsDone: 2,
			wantLastRequest:  windowStart,
			wantWindowStart:  windowStart,
		},
		{
			name:             "spread-uses-window-start",
			spread:           true,
			wantDelay:        15*time.Second - time.Nanosecond,
			wantRequestsDone: 2,
			wantLastRequest:  windowStart.Add(10*time.Second - time.Nanosecond),
			wantWindowStart:  windowStart,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			windowSize := 10 * time.Second
			pacer := &DynamicPacer{
				windowSize:     windowSize,
				maxRequests:    2,
				windowStart:    windowStart,
				windowEnd:      windowStart.Add(windowSize),
				requestsDone:   1,
				lastRequestAt:  windowStart,
				hasLastRequest: true,
			}

			delay := pacer.reserve(now, tc.spread)
			if delay != tc.wantDelay {
				t.Fatalf("delay = %v, want %v", delay, tc.wantDelay)
			}
			if pacer.requestsDone != tc.wantRequestsDone {
				t.Fatalf("requestsDone = %d, want %d", pacer.requestsDone, tc.wantRequestsDone)
			}
			if !pacer.lastRequestAt.Equal(tc.wantLastRequest) {
				t.Fatalf("lastRequestAt = %v, want %v", pacer.lastRequestAt, tc.wantLastRequest)
			}
			if !pacer.windowStart.Equal(tc.wantWindowStart) {
				t.Fatalf("windowStart = %v, want %v", pacer.windowStart, tc.wantWindowStart)
			}
		})
	}
}

func TestDynamicPacerReserveConcurrentSameTimestamp(t *testing.T) {
	type testCase struct {
		name       string
		rate       int
		window     time.Duration
		calls      int
		wantDelays []time.Duration
	}

	cases := []testCase{
		{
			name:   "single-window-even-spacing",
			rate:   5,
			window: 10 * time.Second,
			calls:  5,
			wantDelays: []time.Duration{
				0,
				2500 * time.Millisecond,
				5000 * time.Millisecond,
				7500 * time.Millisecond,
				10*time.Second - time.Nanosecond,
			},
		},
		{
			name:   "multi-window-no-overshoot",
			rate:   3,
			window: 10 * time.Second,
			calls:  6,
			wantDelays: []time.Duration{
				0,
				5 * time.Second,
				10*time.Second - time.Nanosecond,
				10 * time.Second,
				15 * time.Second,
				20*time.Second - time.Nanosecond,
			},
		},
	}

	start := time.Unix(0, 0)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := New(tc.rate, Per(tc.window), WithClock(&fakeClock{now: start}))
			for i := 0; i < tc.calls; i++ {
				got := p.reserve(start, true)
				if got != tc.wantDelays[i] {
					t.Fatalf("call %d delay = %v, want %v", i, got, tc.wantDelays[i])
				}
			}
		})
	}
}

func TestDynamicPacerSpreadAndBurstHalfOpenWindowCap(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second
	p := New(2, Per(window), WithClock(fixedClock{now: start}))

	got := []time.Duration{
		p.Take().Sub(start),
		p.Take().Sub(start),
		p.TakeBurst().Sub(start),
		p.TakeBurst().Sub(start),
	}

	want := []time.Duration{
		0,
		window - time.Nanosecond,
		window,
		window,
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("call %d scheduled at +%v, want +%v", i, got[i], want[i])
		}
	}

	// Verify strict half-open window counts: [0, window) and [window, 2*window).
	windowCounts := map[int]int{}
	for _, d := range got {
		windowCounts[int(d/window)]++
	}
	if windowCounts[0] != 2 || windowCounts[1] != 2 {
		t.Fatalf("windowCounts = %v, want 2 in window 0 and 2 in window 1", windowCounts)
	}
}

type fixedClock struct {
	now time.Time
}

func (f fixedClock) Now() time.Time {
	return f.now
}

func (f fixedClock) Sleep(time.Duration) {}

func TestDynamicPacerConcurrentTakeRespectsWindows(t *testing.T) {
	const (
		rate   = 10
		window = 10 * time.Second
		total  = 20
	)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := New(rate, Per(window), WithClock(fixedClock{now: start}))

	results := make([]time.Duration, total)
	var wg sync.WaitGroup
	wg.Add(total)
	for i := 0; i < total; i++ {
		go func(idx int) {
			defer wg.Done()
			execAt := p.Take()
			results[idx] = execAt.Sub(start)
		}(i)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool { return results[i] < results[j] })

	// Assert strict half-open windows: [0, window) and [window, 2*window).
	for i := 0; i < rate; i++ {
		if results[i] < 0 || results[i] >= window {
			t.Fatalf("window 1 request %d scheduled at %v, want within [0, %v)", i, results[i], window)
		}
	}
	for i := rate; i < total; i++ {
		if results[i] < window || results[i] >= 2*window {
			t.Fatalf("window 2 request %d scheduled at %v, want within [%v, %v)", i, results[i], window, 2*window)
		}
	}
}

func TestDynamicPacerReserveBurstDoesNotRewindLastRequest(t *testing.T) {
	start := time.Unix(0, 0)
	window := 10 * time.Second
	p := New(4, Per(window), WithClock(&fakeClock{now: start}))

	if d := p.reserve(start, true); d != 0 {
		t.Fatalf("call 0 delay = %v, want 0", d)
	}

	wantSecond := window / 3
	if d := p.reserve(start, true); d != wantSecond {
		t.Fatalf("call 1 delay = %v, want %v", d, wantSecond)
	}

	// TakeBurst at t=1s must not overwrite the future scheduled lastRequestAt.
	if d := p.reserve(start.Add(time.Second), false); d != 0 {
		t.Fatalf("burst call delay = %v, want 0", d)
	}
	if !p.lastRequestAt.Equal(start.Add(wantSecond)) {
		t.Fatalf("lastRequestAt = %v, want %v", p.lastRequestAt, start.Add(wantSecond))
	}

	// Final spread request at t=1s should stay inside [0, 10s): windowEnd - 1ns -> delay 9s - 1ns.
	wantFinal := 9*time.Second - time.Nanosecond
	if d := p.reserve(start.Add(time.Second), true); d != wantFinal {
		t.Fatalf("final call delay = %v, want %v", d, wantFinal)
	}
}

func TestDynamicPacerNearUnixNanoLimit(t *testing.T) {
	// Start 5s before the signed int64 UnixNano limit (2262-04-11) with a 10s window.
	// Raw int64 UnixNano arithmetic wraps windowEnd negative and grants the second
	// request immediately; time.Time arithmetic preserves the 8s pacing delay.
	start := time.Unix(0, math.MaxInt64).Add(-5 * time.Second)
	fc := &fakeClock{now: start}
	p := New(2, Per(10*time.Second), WithClock(fc))

	t1 := p.Take()
	if !t1.Equal(start) {
		t.Fatalf("first Take = %v, want %v", t1, start)
	}

	fc.now = start.Add(1 * time.Second)
	t2 := p.Take()
	wantT2 := start.Add(9 * time.Second)
	if !t2.Equal(wantT2) {
		t.Fatalf("second Take = %v, want %v", t2, wantT2)
	}
	if len(fc.slept) != 1 || fc.slept[0] != 8*time.Second {
		t.Fatalf("slept = %v, want [8s]", fc.slept)
	}
}

type scriptedClock struct {
	mu      sync.Mutex
	nowSeq  []time.Time
	nowIdx  int
	slept   []time.Duration
	onSleep func(d time.Duration)
}

func (c *scriptedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nowIdx >= len(c.nowSeq) {
		return c.nowSeq[len(c.nowSeq)-1]
	}
	t := c.nowSeq[c.nowIdx]
	c.nowIdx++
	return t
}

func (c *scriptedClock) Sleep(d time.Duration) {
	c.mu.Lock()
	c.slept = append(c.slept, d)
	cb := c.onSleep
	c.mu.Unlock()
	if cb != nil {
		cb(d)
	}
}

func TestDynamicPacerTakeRefreshesDeadlineAndRevalidatesWindow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	t.Run("delayed-before-sleep-within-reserved-window", func(t *testing.T) {
		// Now() sequence:
		// 1: New() at t=0
		// 2: 1st TakeBurst() at t=0 -> fills [0, 10s)
		// 3: 2nd TakeBurst() reserves [10s, 20s) at t=0
		// 4: 2nd TakeBurst() refreshes clock before sleep -> t=12s (already past target 10s, still in [10s, 20s))
		clk := &scriptedClock{
			nowSeq: []time.Time{
				start,
				start,
				start,
				start.Add(12 * time.Second),
			},
		}
		p := New(1, Per(window), WithClock(clk))
		_ = p.TakeBurst()

		got := p.TakeBurst()
		want := start.Add(12 * time.Second)
		if !got.Equal(want) {
			t.Fatalf("TakeBurst = %v, want %v", got, want)
		}
		if len(clk.slept) != 0 {
			t.Fatalf("slept = %v, want no sleep when deadline already passed within window", clk.slept)
		}
	})

	t.Run("sleep-overshoots-window-revalidates", func(t *testing.T) {
		// Now() sequence:
		// 1: New() at t=0
		// 2: 1st TakeBurst() at t=0 -> fills [0, 10s)
		// 3: 2nd TakeBurst() reserves [10s, 20s) at t=0
		// 4: 2nd TakeBurst() checks before sleep -> t=0, calls Sleep(10s)
		// 5: 2nd TakeBurst() wakes late at t=22s (>= windowEnd 20s) -> must revalidate
		// 6: 2nd TakeBurst() re-reserves at t=22s -> takes [20s, 30s) immediately
		// 7: 3rd TakeBurst() at t=22s -> [20s, 30s) is now full, must wait until 30s
		// 8: 3rd TakeBurst() checks before sleep -> t=22s, calls Sleep(8s)
		// 9: 3rd TakeBurst() wakes at t=30s
		clk := &scriptedClock{
			nowSeq: []time.Time{
				start,
				start,
				start,
				start,
				start.Add(22 * time.Second),
				start.Add(22 * time.Second),
				start.Add(22 * time.Second),
				start.Add(22 * time.Second),
				start.Add(30 * time.Second),
			},
		}
		p := New(1, Per(window), WithClock(clk))
		_ = p.TakeBurst()

		t2 := p.TakeBurst()
		if !t2.Equal(start.Add(22 * time.Second)) {
			t.Fatalf("2nd TakeBurst = %v, want %v", t2, start.Add(22*time.Second))
		}

		// A concurrent/subsequent caller at t=22s must NOT also get an immediate permit in [20s, 30s).
		t3 := p.TakeBurst()
		if !t3.Equal(start.Add(30 * time.Second)) {
			t.Fatalf("3rd TakeBurst = %v, want %v", t3, start.Add(30*time.Second))
		}
		if len(clk.slept) != 2 || clk.slept[0] != 10*time.Second || clk.slept[1] != 8*time.Second {
			t.Fatalf("slept = %v, want [10s, 8s]", clk.slept)
		}
	})
}

func TestDynamicPacerMaxDurationOverflowProtection(t *testing.T) {
	maxDur := time.Duration(math.MaxInt64)
	start := time.Unix(0, 0)
	fc := &fakeClock{now: start}
	p := New(1, Per(maxDur), WithClock(fc))

	// Call 1: immediate at t=0.
	if got := p.TakeBurst(); !got.Equal(start) {
		t.Fatalf("call 1 = %v, want %v", got, start)
	}
	if len(fc.slept) != 0 {
		t.Fatalf("call 1 slept = %v, want none", fc.slept)
	}

	// Call 2 sampling t=0: waits MaxInt64 for window 2.
	fc.now = start
	fc.slept = nil
	want2 := start.Add(maxDur)
	if got := p.TakeBurst(); !got.Equal(want2) {
		t.Fatalf("call 2 = %v, want %v", got, want2)
	}
	if len(fc.slept) != 1 || fc.slept[0] != maxDur {
		t.Fatalf("call 2 slept = %v, want [%v]", fc.slept, maxDur)
	}

	// Call 3 sampling t=0: previously wrapped windowEnd negative and returned delay=0.
	// Now must wait 2 * MaxInt64 in two MaxInt64 chunks without bypassing the cap.
	fc.now = start
	fc.slept = nil
	want3 := start.Add(maxDur).Add(maxDur)
	if got := p.TakeBurst(); !got.Equal(want3) {
		t.Fatalf("call 3 = %v, want %v", got, want3)
	}
	if len(fc.slept) != 2 || fc.slept[0] != maxDur || fc.slept[1] != maxDur {
		t.Fatalf("call 3 slept = %v, want [%v, %v]", fc.slept, maxDur, maxDur)
	}
}

func TestDynamicPacerBackwardClockJumpNoOverflow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fc := &fakeClock{now: start}
	p := New(1, Per(10*time.Second), WithClock(fc))

	// Move wall-only clock backward by math.MinInt64 (~292 years) relative to start.
	fc.now = start.Add(time.Duration(math.MinInt64))
	got := p.TakeBurst()
	if !got.Equal(start) {
		t.Fatalf("TakeBurst = %v, want %v", got, start)
	}

	// Wait distance is 2^63 ns = MaxInt64 + 1ns, handled in two chunks without overflow.
	maxDur := time.Duration(math.MaxInt64)
	if len(fc.slept) != 2 || fc.slept[0] != maxDur || fc.slept[1] != time.Nanosecond {
		t.Fatalf("slept = %v, want [%v, 1ns]", fc.slept, maxDur)
	}
}

// --- 1. The "before" implementation (time.Now inside the lock). ---
type pacerInside struct {
	mu            sync.Mutex
	windowSize    time.Duration
	maxRequests   int
	windowStart   time.Time
	requestsDone  int
	lastRequestAt time.Time
}

func (s *pacerInside) reserve() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()

	// The bottleneck is a system call inside the critical section.
	now := time.Now()
	windowEnd := s.windowStart.Add(s.windowSize)

	if now.After(windowEnd) || now.Equal(windowEnd) {
		s.windowStart = now
		windowEnd = s.windowStart.Add(s.windowSize)
		s.requestsDone = 0
		s.lastRequestAt = time.Time{}
	}

	requestsLeft := s.maxRequests - s.requestsDone
	if requestsLeft <= 0 {
		return windowEnd.Sub(now)
	}

	interval := windowEnd.Sub(now) / time.Duration(requestsLeft)
	var delay time.Duration
	targetTime := now

	if !s.lastRequestAt.IsZero() {
		targetTime = s.lastRequestAt.Add(interval)
		if targetTime.After(now) {
			delay = targetTime.Sub(now)
		} else {
			targetTime = now
		}
	}

	s.requestsDone++
	s.lastRequestAt = targetTime
	return delay
}

// --- 2. The "after" implementation (time.Now outside the lock). ---
type pacerOutside struct {
	mu            sync.Mutex
	windowSize    time.Duration
	maxRequests   int
	windowStart   time.Time
	requestsDone  int
	lastRequestAt time.Time
}

// reserve accepts now as an argument, making the lock pure math.
func (s *pacerOutside) reserve(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()

	windowEnd := s.windowStart.Add(s.windowSize)

	if now.After(windowEnd) || now.Equal(windowEnd) {
		s.windowStart = now
		windowEnd = s.windowStart.Add(s.windowSize)
		s.requestsDone = 0
		s.lastRequestAt = time.Time{}
	}

	requestsLeft := s.maxRequests - s.requestsDone
	if requestsLeft <= 0 {
		return windowEnd.Sub(now)
	}

	interval := windowEnd.Sub(now) / time.Duration(requestsLeft)
	var delay time.Duration
	targetTime := now

	if !s.lastRequestAt.IsZero() {
		targetTime = s.lastRequestAt.Add(interval)
		if targetTime.After(now) {
			delay = targetTime.Sub(now)
		} else {
			targetTime = now
		}
	}

	s.requestsDone++
	s.lastRequestAt = targetTime
	return delay
}

// --- 3. The benchmarks. ---

// We use 1 billion requests over a 1-hour window so the window never
// actually resets during the benchmark, keeping us purely on the "hot path".
const benchmarkRequests = 1_000_000_000
const benchmarkWindow = 1 * time.Hour

func BenchmarkTimeNowInsideLock(b *testing.B) {
	rl := &pacerInside{
		windowSize:  benchmarkWindow,
		maxRequests: benchmarkRequests,
		windowStart: time.Now(),
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			// Simulating Take() without the sleep
			_ = rl.reserve()
		}
	})
}

func BenchmarkTimeNowOutsideLock(b *testing.B) {
	rl := &pacerOutside{
		windowSize:  benchmarkWindow,
		maxRequests: benchmarkRequests,
		windowStart: time.Now(),
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			// Simulating Take() without the sleep
			now := time.Now()
			_ = rl.reserve(now)
		}
	})
}

func BenchmarkDynamicPacerTake(b *testing.B) {
	type benchCase struct {
		name     string
		spread   bool
		parallel bool
	}

	cases := []benchCase{
		{name: "spread/serial", spread: true, parallel: false},
		{name: "burst/serial", spread: false, parallel: false},
		{name: "spread/parallel", spread: true, parallel: true},
		{name: "burst/parallel", spread: false, parallel: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			clock := newBenchClock(time.Unix(0, 0))
			limiter := New(
				benchmarkRequests,
				Per(benchmarkWindow),
				WithClock(clock),
			)

			b.ResetTimer()

			if tc.parallel {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						if tc.spread {
							limiter.Take()
						} else {
							limiter.TakeBurst()
						}
					}
				})
				return
			}

			for i := 0; i < b.N; i++ {
				if tc.spread {
					limiter.Take()
				} else {
					limiter.TakeBurst()
				}
			}
		})
	}
}

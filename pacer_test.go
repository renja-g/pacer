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
		{
			name: "window-overflows-time-range",
			rate: 1,
			opts: []Option{
				Per(time.Second),
				WithClock(&fakeClock{now: time.Unix(math.MaxInt64-62135596800, 0)}),
			},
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

func TestDynamicPacerSlack(t *testing.T) {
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
			wantDelays:         []time.Duration{0, 3500 * time.Millisecond},
			wantSlackRemaining: 0,
			wantLastRequest:    windowStart.Add(4500 * time.Millisecond),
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
			fc := &fakeClock{now: windowStart}
			pacer := New(2, Per(10*time.Second), WithSlack(tc.slack), WithClock(fc))

			if len(tc.calls) != len(tc.wantDelays) {
				t.Fatalf("test case %q has mismatched calls and delays", tc.name)
			}

			for i, offset := range tc.calls {
				fc.now = windowStart.Add(offset)
				beforeSlept := len(fc.slept)
				_ = pacer.Take()
				var delay time.Duration
				for _, d := range fc.slept[beforeSlept:] {
					delay += d
				}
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

func TestDynamicPacerTakeAndBurst(t *testing.T) {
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
			wantDelays:       []time.Duration{0, 3500 * time.Millisecond},
			wantRequestsDone: 2,
			wantLastRequest:  windowStart.Add(4500 * time.Millisecond),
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
			fc := &fakeClock{now: windowStart}
			pacer := New(2, Per(10*time.Second), WithClock(fc))

			if len(tc.calls) != len(tc.wantDelays) {
				t.Fatalf("test case %q has mismatched calls and delays", tc.name)
			}

			for i, offset := range tc.calls {
				fc.now = windowStart.Add(offset)
				beforeSlept := len(fc.slept)
				if tc.spread {
					_ = pacer.Take()
				} else {
					_ = pacer.TakeBurst()
				}
				var delay time.Duration
				for _, d := range fc.slept[beforeSlept:] {
					delay += d
				}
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

func TestDynamicPacerFutureWindowStart(t *testing.T) {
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
			wantDelay:        10 * time.Second,
			wantRequestsDone: 2,
			wantLastRequest:  windowStart.Add(5 * time.Second),
			wantWindowStart:  windowStart,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			windowSize := 10 * time.Second
			fc := &fakeClock{now: now}
			pacer := &DynamicPacer{
				windowSize:     windowSize,
				maxRequests:    2,
				windowStart:    windowStart,
				windowEnd:      windowStart.Add(windowSize),
				requestsDone:   1,
				lastRequestAt:  windowStart,
				hasLastRequest: true,
				clock:          fc,
			}

			if tc.spread {
				_ = pacer.Take()
			} else {
				_ = pacer.TakeBurst()
			}

			var delay time.Duration
			for _, d := range fc.slept {
				delay += d
			}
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

type virtualSleeper struct {
	wakeAt time.Time
	ch     chan struct{}
}

// virtualClock is a deterministic advancing clock for concurrent tests.
// Once all active goroutines are sleeping, it jumps time to the earliest wakeAt.
type virtualClock struct {
	mu       sync.Mutex
	now      time.Time
	overrun  time.Duration
	active   int
	sleepers []*virtualSleeper
}

func newVirtualClock(start time.Time, active int, overrun time.Duration) *virtualClock {
	return &virtualClock{
		now:     start,
		overrun: overrun,
		active:  active,
	}
}

func (c *virtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *virtualClock) Sleep(d time.Duration) {
	c.mu.Lock()
	s := &virtualSleeper{
		wakeAt: c.now.Add(d + c.overrun),
		ch:     make(chan struct{}),
	}
	c.sleepers = append(c.sleepers, s)
	c.maybeAdvanceLocked()
	c.mu.Unlock()
	<-s.ch
}

func (c *virtualClock) done() {
	c.mu.Lock()
	c.active--
	c.maybeAdvanceLocked()
	c.mu.Unlock()
}

func (c *virtualClock) maybeAdvanceLocked() {
	if c.active <= 0 || len(c.sleepers) < c.active {
		return
	}
	earliest := c.sleepers[0].wakeAt
	for _, s := range c.sleepers[1:] {
		if s.wakeAt.Before(earliest) {
			earliest = s.wakeAt
		}
	}
	if earliest.After(c.now) {
		c.now = earliest
	}
	remaining := c.sleepers[:0]
	for _, s := range c.sleepers {
		if !s.wakeAt.After(c.now) {
			close(s.ch)
		} else {
			remaining = append(remaining, s)
		}
	}
	c.sleepers = remaining
}

func TestDynamicPacerSpreadOverrunFullThroughput(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Millisecond
	const (
		rate    = 2
		windows = 5
		total   = rate * windows
	)

	// Clock whose Sleep wakes 1µs late on every call.
	vc := newVirtualClock(start, 1, time.Microsecond)
	p := New(rate, Per(window), WithClock(vc))

	windowCounts := make([]int, windows)
	for i := 0; i < total; i++ {
		execAt := p.Take()
		wIdx := int(execAt.Sub(start) / window)
		if wIdx < 0 || wIdx >= windows {
			t.Fatalf("call %d executed at +%v (window %d), want within first %d windows", i, execAt.Sub(start), wIdx, windows)
		}
		windowCounts[wIdx]++
	}
	vc.done()

	for wIdx, count := range windowCounts {
		if count != rate {
			t.Fatalf("window %d count = %d, want %d (counts=%v)", wIdx, count, rate, windowCounts)
		}
	}
}

func TestDynamicPacerSpreadAndBurstHalfOpenWindowCap(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second
	vc := newVirtualClock(start, 4, 0)
	p := New(2, Per(window), WithClock(vc))

	results := make([]time.Duration, 4)
	var wg sync.WaitGroup
	wg.Add(4)

	run := func(idx int, burst bool) {
		defer wg.Done()
		defer vc.done()
		var execAt time.Time
		if burst {
			execAt = p.TakeBurst()
		} else {
			execAt = p.Take()
		}
		results[idx] = execAt.Sub(start)
	}

	// Launch two spread callers and two burst callers concurrently at t=0.
	go run(0, false)
	go run(1, false)
	go run(2, true)
	go run(3, true)
	wg.Wait()

	windowCounts := map[int]int{}
	for _, d := range results {
		if d < 0 || d >= 2*window {
			t.Fatalf("request executed at +%v, want within [0, %v)", d, 2*window)
		}
		windowCounts[int(d/window)]++
	}
	if windowCounts[0] != 2 || windowCounts[1] != 2 {
		t.Fatalf("windowCounts = %v (results=%v), want 2 in window 0 and 2 in window 1", windowCounts, results)
	}
}

func TestDynamicPacerConcurrentTakeRespectsWindows(t *testing.T) {
	const (
		rate   = 10
		window = 10 * time.Second
		total  = 20
	)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	vc := newVirtualClock(start, total, 100*time.Microsecond)
	p := New(rate, Per(window), WithClock(vc))

	results := make([]time.Duration, total)
	var wg sync.WaitGroup
	wg.Add(total)
	for i := 0; i < total; i++ {
		go func(idx int) {
			defer wg.Done()
			defer vc.done()
			execAt := p.Take()
			results[idx] = execAt.Sub(start)
		}(i)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool { return results[i] < results[j] })

	// Assert strict half-open windows: [0, window) and [window, 2*window).
	for i := 0; i < rate; i++ {
		if results[i] < 0 || results[i] >= window {
			t.Fatalf("window 1 request %d executed at %v, want within [0, %v)", i, results[i], window)
		}
	}
	for i := rate; i < total; i++ {
		if results[i] < window || results[i] >= 2*window {
			t.Fatalf("window 2 request %d executed at %v, want within [%v, %v)", i, results[i], window, 2*window)
		}
	}
}

func TestDynamicPacerNearUnixNanoLimit(t *testing.T) {
	// Start 5s before the signed int64 UnixNano limit (2262-04-11) with a 10s window.
	// Raw int64 UnixNano arithmetic wraps windowEnd negative and grants the second
	// request immediately; time.Time arithmetic preserves pacing.
	start := time.Unix(0, math.MaxInt64).Add(-5 * time.Second)
	fc := &fakeClock{now: start}
	p := New(2, Per(10*time.Second), WithClock(fc))

	t1 := p.Take()
	if !t1.Equal(start) {
		t.Fatalf("first Take = %v, want %v", t1, start)
	}

	fc.now = start.Add(1 * time.Second)
	t2 := p.Take()
	wantT2 := start.Add(4500 * time.Millisecond)
	if !t2.Equal(wantT2) {
		t.Fatalf("second Take = %v, want %v", t2, wantT2)
	}
	if len(fc.slept) != 1 || fc.slept[0] != 3500*time.Millisecond {
		t.Fatalf("slept = %v, want [3.5s]", fc.slept)
	}
}

type controlledClock struct {
	mu      sync.Mutex
	now     time.Time
	slept   []time.Duration
	onSleep func(call int, d time.Duration)
}

func (c *controlledClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *controlledClock) SetNow(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *controlledClock) Sleep(d time.Duration) {
	c.mu.Lock()
	call := len(c.slept)
	c.slept = append(c.slept, d)
	cb := c.onSleep
	c.mu.Unlock()
	if cb != nil {
		cb(call, d)
	}
}

func TestDynamicPacerTwoLateBurstWaitersNoInfiniteRetry(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	// Deterministic two-waiter regression test:
	// Rate 1 per 10s. Window 0 is filled at t=0.
	// Caller A queues for window 1 (sleeps 10s), Caller B queues for window 2 (sleeps 20s).
	// Both wake one window late: A wakes in window 2 (t=22s), B wakes in window 3 (t=32s).
	// A must be admitted in window 2 and B in window 3 (order preserved, cap preserved, no ping-pong).
	aSleeping := make(chan struct{})
	bSleeping := make(chan struct{})
	wakeA := make(chan struct{})
	wakeB := make(chan struct{})

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			switch call {
			case 0: // Caller A enters Sleep(10s)
				close(aSleeping)
				<-wakeA
			case 1: // Caller B enters Sleep(20s)
				close(bSleeping)
				<-wakeB
			default:
				t.Errorf("unexpected extra sleep #%d of %v (possible infinite retry)", call, d)
				clk.SetNow(clk.Now().Add(d))
			}
		},
	}

	p := New(1, Per(window), WithClock(clk))
	// Fill window 0 at t=0.
	if got := p.TakeBurst(); !got.Equal(start) {
		t.Fatalf("initial TakeBurst = %v, want %v", got, start)
	}

	aDone := make(chan time.Time, 1)
	bDone := make(chan time.Time, 1)

	go func() { aDone <- p.TakeBurst() }()
	<-aSleeping

	go func() { bDone <- p.TakeBurst() }()
	<-bSleeping

	// Wake A one window late at t=22s (window 2).
	clk.SetNow(start.Add(22 * time.Second))
	close(wakeA)
	aExec := <-aDone
	if want := start.Add(22 * time.Second); !aExec.Equal(want) {
		t.Fatalf("caller A executed at %v, want %v", aExec, want)
	}

	// Wake B one window late at t=32s (window 3).
	clk.SetNow(start.Add(32 * time.Second))
	close(wakeB)
	bExec := <-bDone
	if want := start.Add(32 * time.Second); !bExec.Equal(want) {
		t.Fatalf("caller B executed at %v, want %v", bExec, want)
	}

	if len(clk.slept) != 2 || clk.slept[0] != 10*time.Second || clk.slept[1] != 20*time.Second {
		t.Fatalf("slept = %v, want [10s, 20s]", clk.slept)
	}
}

func TestDynamicPacerTwoLateBurstWaitersPreservesQueueOrder(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	// Even if B wakes up in window 2 (t=21s) while A is still asleep, B must not
	// steal A's slot in window 2: B waits for window 3 (t=30s) and A gets window 2 (t=25s).
	aSleeping := make(chan struct{})
	bSleeping1 := make(chan struct{})
	bSleeping2 := make(chan struct{})
	wakeA := make(chan struct{})
	wakeB1 := make(chan struct{})
	wakeB2 := make(chan struct{})

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			switch call {
			case 0: // A sleeps 10s
				close(aSleeping)
				<-wakeA
			case 1: // B sleeps 20s
				close(bSleeping1)
				<-wakeB1
			case 2: // B woke at 21s while A is still ahead -> sleeps 9s until window 3 (30s)
				close(bSleeping2)
				<-wakeB2
			default:
				t.Errorf("unexpected extra sleep #%d of %v", call, d)
				clk.SetNow(clk.Now().Add(d))
			}
		},
	}

	p := New(1, Per(window), WithClock(clk))
	_ = p.TakeBurst()

	aDone := make(chan time.Time, 1)
	bDone := make(chan time.Time, 1)

	go func() { aDone <- p.TakeBurst() }()
	<-aSleeping

	go func() { bDone <- p.TakeBurst() }()
	<-bSleeping1

	// B wakes at t=21s while A is still asleep -> B must defer to window 3.
	clk.SetNow(start.Add(21 * time.Second))
	close(wakeB1)
	<-bSleeping2

	// A wakes at t=25s -> A gets window 2.
	clk.SetNow(start.Add(25 * time.Second))
	close(wakeA)
	aExec := <-aDone
	if want := start.Add(25 * time.Second); !aExec.Equal(want) {
		t.Fatalf("caller A executed at %v, want %v", aExec, want)
	}

	// B wakes at t=30s -> B gets window 3.
	clk.SetNow(start.Add(30 * time.Second))
	close(wakeB2)
	bExec := <-bDone
	if want := start.Add(30 * time.Second); !bExec.Equal(want) {
		t.Fatalf("caller B executed at %v, want %v", bExec, want)
	}
}

func TestDynamicPacerBackwardClockStepDuringSleep(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	var clk *controlledClock
	clk = &controlledClock{
		now: start.Add(9 * time.Second),
		onSleep: func(call int, d time.Duration) {
			if call == 0 {
				// Clock steps back / stays at t=9s during the first sleep.
				clk.SetNow(start.Add(9 * time.Second))
				return
			}
			// On retry, clock advances normally to t=10s.
			clk.SetNow(clk.Now().Add(d))
		},
	}

	p := New(1, Per(window), WithClock(clk))
	// Construct with window [0, 10s) and take first permit at t=9s.
	p.windowStart = start
	p.windowEnd = start.Add(window)

	t1 := p.TakeBurst()
	if !t1.Equal(start.Add(9 * time.Second)) {
		t.Fatalf("1st TakeBurst = %v, want %v", t1, start.Add(9*time.Second))
	}

	// Second call must NOT return early when clock reads t=9s after the first sleep.
	t2 := p.TakeBurst()
	if !t2.Equal(start.Add(10 * time.Second)) {
		t.Fatalf("2nd TakeBurst = %v, want %v", t2, start.Add(10*time.Second))
	}
	if len(clk.slept) != 2 || clk.slept[0] != time.Second || clk.slept[1] != time.Second {
		t.Fatalf("slept = %v, want [1s, 1s]", clk.slept)
	}
}

func TestDynamicPacerUpperTimeBoundaryRolloverDoesNotSpin(t *testing.T) {
	fc := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := New(1, Per(time.Second), WithClock(fc))

	// Jump clock to upper time.Time boundary where Add(1s) saturates.
	tMax := time.Unix(math.MaxInt64-62135596800, 0)
	fc.now = tMax

	got := p.TakeBurst()
	if !got.Equal(tMax) {
		t.Fatalf("TakeBurst at upper boundary = %v, want %v", got, tMax)
	}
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

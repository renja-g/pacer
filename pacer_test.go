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
				if !pacer.useMono || !strings.Contains(pacer.monoOrigin.String(), "m=") {
					t.Fatalf("useMono=%v monoOrigin=%q, want monotonic origin", pacer.useMono, pacer.monoOrigin.String())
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
		{
			name: "window-clipped-at-time-range",
			rate: 1,
			opts: []Option{
				Per(2 * time.Second),
				WithClock(&fakeClock{now: time.Unix(math.MaxInt64-62135596800, 0).Add(-time.Second)}),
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
			wantDelays:         []time.Duration{0, 4 * time.Second},
			wantSlackRemaining: 0,
			wantLastRequest:    windowStart.Add(5 * time.Second),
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
			wantDelays:       []time.Duration{0, 4 * time.Second},
			wantRequestsDone: 2,
			wantLastRequest:  windowStart.Add(5 * time.Second),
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

// advancingClock is a thread-safe advancing clock for concurrent tests.
// Each Sleep(d) advances the clock by d + overrun.
type advancingClock struct {
	mu      sync.Mutex
	now     time.Time
	overrun time.Duration
}

func (c *advancingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *advancingClock) Sleep(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d + c.overrun)
	c.mu.Unlock()
}

func TestDynamicPacerSpreadOverrunFullThroughput(t *testing.T) {
	type testCase struct {
		name    string
		rate    int
		window  time.Duration
		overrun time.Duration
		windows int
	}

	cases := []testCase{
		{
			name:    "rate-2-10ms-1us-overrun",
			rate:    2,
			window:  10 * time.Millisecond,
			overrun: time.Microsecond,
			windows: 5,
		},
		{
			name:    "rate-5-5ms-500us-overrun",
			rate:    5,
			window:  5 * time.Millisecond,
			overrun: 500 * time.Microsecond,
			windows: 5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			clk := &advancingClock{now: start, overrun: tc.overrun}
			p := New(tc.rate, Per(tc.window), WithClock(clk))

			windowCounts := make([]int, tc.windows)
			total := tc.rate * tc.windows
			for i := 0; i < total; i++ {
				execAt := p.Take()
				wIdx := int(execAt.Sub(start) / tc.window)
				if wIdx < 0 || wIdx >= tc.windows {
					t.Fatalf("call %d executed at +%v (window %d), want within first %d windows", i, execAt.Sub(start), wIdx, tc.windows)
				}
				windowCounts[wIdx]++
			}

			for wIdx, count := range windowCounts {
				if count != tc.rate {
					t.Fatalf("window %d count = %d, want %d (counts=%v)", wIdx, count, tc.rate, windowCounts)
				}
			}
		})
	}
}

func TestDynamicPacerSpreadAndBurstHalfOpenWindowCap(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second
	clk := &advancingClock{now: start}
	p := New(2, Per(window), WithClock(clk))

	results := make([]time.Duration, 4)
	var wg sync.WaitGroup
	wg.Add(4)

	run := func(idx int, burst bool) {
		defer wg.Done()
		var execAt time.Time
		if burst {
			execAt = p.TakeBurst()
		} else {
			execAt = p.Take()
		}
		results[idx] = execAt.Sub(start)
	}

	go run(0, false)
	go run(1, false)
	go run(2, true)
	go run(3, true)
	waitGroupBoundedFatal(t, &wg, "spread-and-burst workers")

	windowCounts := map[int]int{}
	for _, d := range results {
		if d < 0 {
			t.Fatalf("request executed before start: %v", d)
		}
		windowCounts[int(d/window)]++
	}
	for w, count := range windowCounts {
		if count > 2 {
			t.Fatalf("window %d received %d requests (results=%v), exceeds cap 2", w, count, results)
		}
	}
}

func TestDynamicPacerConcurrentTakeRespectsWindows(t *testing.T) {
	const (
		rate   = 10
		window = 10 * time.Second
		total  = 20
	)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := &advancingClock{now: start, overrun: 100 * time.Microsecond}
	p := New(rate, Per(window), WithClock(clk))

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
	waitGroupBoundedFatal(t, &wg, "concurrent Take workers")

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
	wantT2 := start.Add(5 * time.Second)
	if !t2.Equal(wantT2) {
		t.Fatalf("second Take = %v, want %v", t2, wantT2)
	}
	if len(fc.slept) != 1 || fc.slept[0] != 4*time.Second {
		t.Fatalf("slept = %v, want [4s]", fc.slept)
	}
}

func waitQueueLen(t *testing.T, p *DynamicPacer, spread bool, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.mu.TryLock() {
			own, _ := p.queuesFor(spread)
			n := own.len()
			p.mu.Unlock()
			if n == want {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for queue len %d", want)
}

func recvBounded[T any](t *testing.T, ch <-chan T, label string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		var zero T
		return zero
	}
}

type controlledClock struct {
	mu      sync.Mutex
	now     time.Time
	slept   []time.Duration
	onNow   func(cur time.Time) time.Time
	onSleep func(call int, d time.Duration)
}

func (c *controlledClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.now
	if c.onNow != nil {
		c.now = c.onNow(t)
	}
	return t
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

func waitGroupBounded(t *testing.T, wg *sync.WaitGroup, label string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Errorf("timed out waiting for %s", label)
	}
}

func waitGroupBoundedFatal(t *testing.T, wg *sync.WaitGroup, label string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestDynamicPacerTwoLateBurstWaitersNoInfiniteRetry(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	// Deterministic two-waiter regression test:
	// Rate 1 per 10s. Window 0 is filled at t=0.
	// Caller A holds the FIFO baton and sleeps for window 1; Caller B queues behind A.
	// A wakes one window late at t=22s (window 2) and is admitted in window 2.
	// B is woken at t=22s, sleeps 8s for window 3, wakes one window late at t=42s (window 4),
	// and is admitted in window 4 with no ping-pong or wasted retry loops.
	aSleeping := make(chan struct{})
	bSleeping := make(chan struct{})
	wakeA := make(chan struct{})
	wakeB := make(chan struct{})
	var closeAOnce, closeBOnce sync.Once
	releaseA := func() { closeAOnce.Do(func() { close(wakeA) }) }
	releaseB := func() { closeBOnce.Do(func() { close(wakeB) }) }

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			switch call {
			case 0: // Caller A sleeps 10s for window 1
				close(aSleeping)
				<-wakeA
			case 1: // Caller B sleeps 8s from t=22s for window 3 (30s)
				close(bSleeping)
				<-wakeB
			default:
				clk.SetNow(clk.Now().Add(d))
			}
		},
	}

	var workers sync.WaitGroup
	t.Cleanup(func() {
		releaseA()
		releaseB()
		clk.SetNow(start.Add(100 * time.Second))
		waitGroupBounded(t, &workers, "two-late-burst workers")
	})

	p := New(1, Per(window), WithClock(clk))
	if got := p.TakeBurst(); !got.Equal(start) {
		t.Fatalf("initial TakeBurst = %v, want %v", got, start)
	}

	aDone := make(chan time.Time, 1)
	bDone := make(chan time.Time, 1)

	workers.Add(1)
	go func() {
		defer workers.Done()
		aDone <- p.TakeBurst()
	}()
	recvBounded(t, aSleeping, "caller A sleep")

	workers.Add(1)
	go func() {
		defer workers.Done()
		bDone <- p.TakeBurst()
	}()
	waitQueueLen(t, p, false, 1)

	// Wake A one window late at t=22s (window 2).
	clk.SetNow(start.Add(22 * time.Second))
	releaseA()
	aExec := recvBounded(t, aDone, "caller A completion")
	if want := start.Add(22 * time.Second); !aExec.Equal(want) {
		t.Fatalf("caller A executed at %v, want %v", aExec, want)
	}

	// B should now take the baton at t=22s and sleep 8s for window 3.
	recvBounded(t, bSleeping, "caller B sleep")
	clk.SetNow(start.Add(42 * time.Second))
	releaseB()
	bExec := recvBounded(t, bDone, "caller B completion")
	if want := start.Add(42 * time.Second); !bExec.Equal(want) {
		t.Fatalf("caller B executed at %v, want %v", bExec, want)
	}

	if len(clk.slept) != 2 || clk.slept[0] != 10*time.Second || clk.slept[1] != 8*time.Second {
		t.Fatalf("slept = %v, want [10s, 8s]", clk.slept)
	}
}

func TestDynamicPacerBurstWaitersPreserveQueueOrderSameWindow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	// Fill a rate-2 window, then queue burst callers A and B in that order.
	// Both are eligible in window 1 [10s, 20s), and A must be admitted before B.
	aSleeping := make(chan struct{})
	wakeA := make(chan struct{})
	var closeAOnce sync.Once
	releaseA := func() { closeAOnce.Do(func() { close(wakeA) }) }

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			if call == 0 {
				close(aSleeping)
				<-wakeA
				return
			}
			clk.SetNow(clk.Now().Add(d))
		},
	}

	var workers sync.WaitGroup
	t.Cleanup(func() {
		releaseA()
		clk.SetNow(start.Add(100 * time.Second))
		waitGroupBounded(t, &workers, "same-window burst workers")
	})

	p := New(2, Per(window), WithClock(clk))
	_ = p.TakeBurst()
	_ = p.TakeBurst()

	aDone := make(chan time.Time, 1)
	bDone := make(chan time.Time, 1)

	workers.Add(1)
	go func() {
		defer workers.Done()
		aDone <- p.TakeBurst()
	}()
	recvBounded(t, aSleeping, "caller A sleep")

	workers.Add(1)
	go func() {
		defer workers.Done()
		bDone <- p.TakeBurst()
	}()
	waitQueueLen(t, p, false, 1)

	// Ensure B cannot overtake A while A is still sleeping.
	select {
	case ts := <-bDone:
		t.Fatalf("caller B returned early at %v while A was still asleep", ts)
	default:
	}

	// Advance each Now() by 1ns after wake so admission order is deterministically
	// observable in the returned execution timestamps without goroutine races.
	clk.mu.Lock()
	clk.now = start.Add(window)
	clk.onNow = func(cur time.Time) time.Time { return cur.Add(time.Nanosecond) }
	clk.mu.Unlock()
	releaseA()

	aExec := recvBounded(t, aDone, "caller A completion")
	bExec := recvBounded(t, bDone, "caller B completion")

	wantA := start.Add(window)
	wantB := start.Add(window + time.Nanosecond)
	if !aExec.Equal(wantA) || !bExec.Equal(wantB) {
		t.Fatalf("exec times = [A:%v, B:%v], want [A:%v, B:%v] (A admitted before B in same window)", aExec, bExec, wantA, wantB)
	}
	if len(clk.slept) != 1 || clk.slept[0] != window {
		t.Fatalf("slept = %v, want [%v]", clk.slept, window)
	}
}

func TestDynamicPacerQueuedSpreadUsesSlack(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	// Rate 2 per 10s with WithSlack(1): fill window 0 with 2 burst calls,
	// then queue 2 spread calls A and B. When window 1 opens at t=10s,
	// A takes the first slot and wakes B immediately so B uses slack at t=10s
	// instead of sleeping until t=15s.
	aSleeping := make(chan struct{})
	wakeA := make(chan struct{})
	var closeAOnce sync.Once
	releaseA := func() { closeAOnce.Do(func() { close(wakeA) }) }

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			if call == 0 {
				close(aSleeping)
				<-wakeA
				return
			}
			clk.SetNow(clk.Now().Add(d))
		},
	}

	var workers sync.WaitGroup
	t.Cleanup(func() {
		releaseA()
		clk.SetNow(start.Add(100 * time.Second))
		waitGroupBounded(t, &workers, "queued-spread slack workers")
	})

	p := New(2, Per(window), WithSlack(1), WithClock(clk))
	_ = p.TakeBurst()
	_ = p.TakeBurst()

	aDone := make(chan time.Time, 1)
	bDone := make(chan time.Time, 1)

	workers.Add(1)
	go func() {
		defer workers.Done()
		aDone <- p.Take()
	}()
	recvBounded(t, aSleeping, "spread caller A sleep")

	workers.Add(1)
	go func() {
		defer workers.Done()
		bDone <- p.Take()
	}()
	waitQueueLen(t, p, true, 1)

	clk.SetNow(start.Add(window))
	releaseA()

	aExec := recvBounded(t, aDone, "spread caller A completion")
	bExec := recvBounded(t, bDone, "spread caller B completion")

	want := start.Add(window)
	if !aExec.Equal(want) || !bExec.Equal(want) {
		t.Fatalf("exec times = [%v, %v], want both at %v", aExec, bExec, want)
	}
	if len(clk.slept) != 1 || clk.slept[0] != window {
		t.Fatalf("slept = %v, want [%v]", clk.slept, window)
	}
}

func TestDynamicPacerBackwardClockStepDuringSleep(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	type testCase struct {
		name      string
		wakeAt    time.Time
		wantSlept []time.Duration
	}

	cases := []testCase{
		{
			name:      "holds-at-9s",
			wakeAt:    start.Add(9 * time.Second),
			wantSlept: []time.Duration{1 * time.Second, 1 * time.Second},
		},
		{
			name:      "steps-back-to-8s",
			wakeAt:    start.Add(8 * time.Second),
			wantSlept: []time.Duration{1 * time.Second, 2 * time.Second},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var clk *controlledClock
			clk = &controlledClock{
				now: start.Add(9 * time.Second),
				onSleep: func(call int, d time.Duration) {
					if call == 0 {
						clk.SetNow(tc.wakeAt)
						return
					}
					clk.SetNow(clk.Now().Add(d))
				},
			}

			p := New(1, Per(window), WithClock(clk))
			p.windowStart = start
			p.windowEnd = start.Add(window)

			t1 := p.TakeBurst()
			if !t1.Equal(start.Add(9 * time.Second)) {
				t.Fatalf("1st TakeBurst = %v, want %v", t1, start.Add(9*time.Second))
			}

			t2 := p.TakeBurst()
			if !t2.Equal(start.Add(10 * time.Second)) {
				t.Fatalf("2nd TakeBurst = %v, want %v", t2, start.Add(10*time.Second))
			}
			if len(clk.slept) != len(tc.wantSlept) {
				t.Fatalf("slept = %v, want %v", clk.slept, tc.wantSlept)
			}
			for i := range tc.wantSlept {
				if clk.slept[i] != tc.wantSlept[i] {
					t.Fatalf("slept[%d] = %v, want %v (all=%v)", i, clk.slept[i], tc.wantSlept[i], clk.slept)
				}
			}
		})
	}
}

func TestDynamicPacerUpperTimeBoundaryExhaustionPanics(t *testing.T) {
	tMax := time.Unix(math.MaxInt64-62135596800, 0)
	fc := &fakeClock{now: tMax.Add(-time.Second)}
	p := New(1, Per(time.Second), WithClock(fc))

	// First permit fills [tMax-1s, tMax).
	if got := p.TakeBurst(); !got.Equal(tMax.Add(-time.Second)) {
		t.Fatalf("first TakeBurst = %v, want %v", got, tMax.Add(-time.Second))
	}

	// Advancing to tMax exhausts representable time.Time range; rollover must
	// fail explicitly instead of spinning or disabling the per-window cap.
	fc.now = tMax
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("expected panic on upper time.Time rollover exhaustion")
		}
	}()
	_ = p.TakeBurst()
}

func TestDynamicPacerLargeForwardJumpPreservesWindowPhase(t *testing.T) {
	start := time.Unix(0, 0)
	fc := &fakeClock{now: start}
	p := New(2, Per(10*time.Second), WithClock(fc))

	// Jump past math.MaxInt64 ns (~292 years) to second 10_000_000_003.
	// Original 10s phase requires window [10_000_000_000, 10_000_000_010).
	fc.now = time.Unix(10_000_000_003, 0)
	_ = p.TakeBurst()
	if !p.windowStart.Equal(time.Unix(10_000_000_000, 0)) || !p.windowEnd.Equal(time.Unix(10_000_000_010, 0)) {
		t.Fatalf("window = [%v, %v), want [10000000000, 10000000010)", p.windowStart, p.windowEnd)
	}

	// Verify [10_000_000_010, 10_000_000_020) enforces rate=2 across 10_000_000_012 and 10_000_000_013.
	fc.now = time.Unix(10_000_000_012, 0)
	if got := p.TakeBurst(); !got.Equal(time.Unix(10_000_000_012, 0)) {
		t.Fatalf("grant 1 = %v, want 10000000012", got)
	}
	fc.now = time.Unix(10_000_000_013, 0)
	if got := p.TakeBurst(); !got.Equal(time.Unix(10_000_000_013, 0)) {
		t.Fatalf("grant 2 = %v, want 10000000013", got)
	}
	// Third request in [10_000_000_010, 10_000_000_020) must wait until 10_000_000_020.
	if got := p.TakeBurst(); !got.Equal(time.Unix(10_000_000_020, 0)) {
		t.Fatalf("grant 3 = %v, want 10000000020", got)
	}
}

func TestDynamicPacerBurstClaimsSpareCapacityWhileSpreadSleeps(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	// Rate 3 per 10s: first Take() at 0s leaves 2 permits. Second Take() sleeps
	// until 3.333s. A TakeBurst() at 1s should claim the spare permit immediately
	// without waiting for the sleeping Take(), while a subsequent TakeBurst()
	// must wait for window 1 so the sleeping Take()'s permit is preserved.
	spreadSleeping := make(chan struct{})
	burst2Sleeping := make(chan struct{})
	wakeSpread := make(chan struct{})
	wakeBurst2 := make(chan struct{})
	var closeSpreadOnce, closeBurst2Once sync.Once
	releaseSpread := func() { closeSpreadOnce.Do(func() { close(wakeSpread) }) }
	releaseBurst2 := func() { closeBurst2Once.Do(func() { close(wakeBurst2) }) }
	t.Cleanup(func() {
		releaseSpread()
		releaseBurst2()
	})

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			switch call {
			case 0: // spread caller sleeps toward 3.333s
				close(spreadSleeping)
				<-wakeSpread
			case 1: // 2nd burst sleeps toward window 1 (10s)
				close(burst2Sleeping)
				<-wakeBurst2
			default:
				clk.SetNow(clk.Now().Add(d))
			}
		},
	}

	p := New(3, Per(window), WithClock(clk))
	if got := p.Take(); !got.Equal(start) {
		t.Fatalf("1st Take = %v, want %v", got, start)
	}

	spreadDone := make(chan time.Time, 1)
	go func() { spreadDone <- p.Take() }()
	recvBounded(t, spreadSleeping, "spread caller sleep")

	// Move to t=1s while spread caller is still asleep; first burst claims spare slot immediately.
	clk.SetNow(start.Add(time.Second))
	burst1Done := make(chan time.Time, 1)
	go func() { burst1Done <- p.TakeBurst() }()
	burst1Exec := recvBounded(t, burst1Done, "spare TakeBurst completion")
	if !burst1Exec.Equal(start.Add(time.Second)) {
		t.Fatalf("spare TakeBurst = %v, want %v", burst1Exec, start.Add(time.Second))
	}

	// Second burst at t=1s has no spare slot beyond the sleeping spread caller, so it waits for window 1.
	burst2Done := make(chan time.Time, 1)
	go func() { burst2Done <- p.TakeBurst() }()
	recvBounded(t, burst2Sleeping, "2nd burst sleep")

	select {
	case ts := <-burst2Done:
		t.Fatalf("2nd TakeBurst returned early at %v, stealing spread caller's slot", ts)
	default:
	}

	// Wake spread caller at 3.333s; after the burst at 1s it finishes inside window 0.
	clk.SetNow(start.Add(window / 3))
	releaseSpread()
	spreadExec := recvBounded(t, spreadDone, "spread caller completion")
	if !spreadExec.Before(start.Add(window)) {
		t.Fatalf("spread caller executed at %v, want inside [0, 10s)", spreadExec)
	}

	// Wake 2nd burst at window 1 (10s).
	clk.SetNow(start.Add(window))
	releaseBurst2()
	burst2Exec := recvBounded(t, burst2Done, "2nd burst completion")
	if !burst2Exec.Equal(start.Add(window)) {
		t.Fatalf("2nd TakeBurst executed at %v, want %v", burst2Exec, start.Add(window))
	}
}

func TestDynamicPacerBurstRevalidatesSpreadAnchor(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 20 * time.Second

	// Rate 4 per 20s:
	// 1) Take() at 0s -> anchor 0s.
	// 2) 2nd Take() sleeps toward 5s.
	// 3) Burst at 8s moves anchor to 8s (2nd Take's revalidated eligibility is 12s).
	// 4) 2nd Take() wakes late at 14s -> must anchor to 12s (not obsolete 5s).
	// 5) 3rd Take() at 14s -> must pace to 16s (sleep 2s), not fire immediately at 14s.
	spreadSleeping := make(chan struct{})
	wakeSpread := make(chan struct{})
	var closeOnce sync.Once
	releaseSpread := func() { closeOnce.Do(func() { close(wakeSpread) }) }
	t.Cleanup(releaseSpread)

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			if call == 0 {
				close(spreadSleeping)
				<-wakeSpread
				return
			}
			clk.SetNow(clk.Now().Add(d))
		},
	}

	p := New(4, Per(window), WithClock(clk))
	if got := p.Take(); !got.Equal(start) {
		t.Fatalf("1st Take = %v, want %v", got, start)
	}

	spread2Done := make(chan time.Time, 1)
	go func() { spread2Done <- p.Take() }()
	recvBounded(t, spreadSleeping, "2nd Take sleep")

	// Burst at 8s claims spare capacity while 2nd Take sleeps.
	clk.SetNow(start.Add(8 * time.Second))
	burstDone := make(chan time.Time, 1)
	go func() { burstDone <- p.TakeBurst() }()
	if got := recvBounded(t, burstDone, "burst completion"); !got.Equal(start.Add(8 * time.Second)) {
		t.Fatalf("TakeBurst = %v, want %v", got, start.Add(8*time.Second))
	}

	// 2nd Take wakes late at 14s -> admitted at 14s with revalidated anchor 12s.
	clk.SetNow(start.Add(14 * time.Second))
	releaseSpread()
	if got := recvBounded(t, spread2Done, "2nd Take completion"); !got.Equal(start.Add(14 * time.Second)) {
		t.Fatalf("2nd Take = %v, want %v", got, start.Add(14*time.Second))
	}

	// 3rd Take at 14s must pace to 16s (sleeping 2s).
	if got := p.Take(); !got.Equal(start.Add(16 * time.Second)) {
		t.Fatalf("3rd Take = %v, want %v", got, start.Add(16*time.Second))
	}
	if len(clk.slept) != 2 || clk.slept[1] != 2*time.Second {
		t.Fatalf("slept = %v, want 2nd sleep of 2s", clk.slept)
	}
}

func TestDynamicPacerQueuedBurstRechecksAtRolloverIndependentlyOfLateSpread(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	// Rate 3 per 10s:
	// 1) Admit 2 bursts at 0s (1 permit left in window 0).
	// 2) Take() sleeps toward 5s (claiming the final permit of window 0).
	// 3) Burst 1 arrives at 1s and sleeps toward window 1 (10s) independently of the spread sleeper.
	// 4) While the spread caller is STILL asleep past rollover (t=11s), Burst 1 wakes
	//    and is admitted in window 1, and Burst 2 arriving at 11s is also admitted immediately
	//    in window 1, while preserving the 3rd permit in window 1 for the late spread caller.
	spreadSleeping := make(chan struct{})
	burst1Sleeping := make(chan struct{})
	wakeSpread := make(chan struct{})
	wakeBurst1 := make(chan struct{})
	var closeSpreadOnce, closeBurst1Once sync.Once
	releaseSpread := func() { closeSpreadOnce.Do(func() { close(wakeSpread) }) }
	releaseBurst1 := func() { closeBurst1Once.Do(func() { close(wakeBurst1) }) }
	t.Cleanup(func() {
		releaseSpread()
		releaseBurst1()
	})

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			switch call {
			case 0: // spread caller sleeps toward 5s
				close(spreadSleeping)
				<-wakeSpread
			case 1: // burst 1 sleeps toward 10s
				close(burst1Sleeping)
				<-wakeBurst1
			default:
				clk.SetNow(clk.Now().Add(d))
			}
		},
	}

	p := New(3, Per(window), WithClock(clk))
	_ = p.TakeBurst()
	_ = p.TakeBurst()

	spreadDone := make(chan time.Time, 1)
	go func() { spreadDone <- p.Take() }()
	recvBounded(t, spreadSleeping, "spread caller sleep")

	clk.SetNow(start.Add(time.Second))
	burst1Done := make(chan time.Time, 1)
	go func() { burst1Done <- p.TakeBurst() }()
	recvBounded(t, burst1Sleeping, "burst 1 sleep")

	// Roll past window 0 to t=11s while spread caller is still asleep.
	// Burst 1 wakes independently and completes at 11s.
	clk.SetNow(start.Add(11 * time.Second))
	releaseBurst1()
	b1Exec := recvBounded(t, burst1Done, "burst 1 completion")
	if !b1Exec.Equal(start.Add(11 * time.Second)) {
		t.Fatalf("burst 1 = %v, want %v", b1Exec, start.Add(11*time.Second))
	}

	// Burst 2 arriving at 11s also completes immediately in window 1 (leaving 1 permit for spread).
	burst2Done := make(chan time.Time, 1)
	go func() { burst2Done <- p.TakeBurst() }()
	b2Exec := recvBounded(t, burst2Done, "burst 2 completion")
	if !b2Exec.Equal(start.Add(11 * time.Second)) {
		t.Fatalf("burst 2 = %v, want %v", b2Exec, start.Add(11*time.Second))
	}

	// Late spread caller wakes at 11.5s (already overdue from window 0) and
	// immediately uses its reserved 3rd permit in window 1 without starving.
	clk.SetNow(start.Add(11500 * time.Millisecond))
	releaseSpread()
	spreadExec := recvBounded(t, spreadDone, "late spread caller completion")
	if want := start.Add(11500 * time.Millisecond); !spreadExec.Equal(want) {
		t.Fatalf("late spread = %v, want %v", spreadExec, want)
	}
}

func TestDynamicPacerLateBurstAnchorsActualAdmissionTime(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			if call == 0 {
				// Burst targeted 10s, wakes late at 16s.
				clk.SetNow(start.Add(16 * time.Second))
				return
			}
			clk.SetNow(clk.Now().Add(d))
		},
	}

	p := New(2, Per(window), WithClock(clk))
	// Fill window 0 [0, 10s).
	_ = p.TakeBurst()
	_ = p.TakeBurst()

	// Waiting burst wakes late at 16s inside [10s, 20s).
	if got := p.TakeBurst(); !got.Equal(start.Add(16 * time.Second)) {
		t.Fatalf("late TakeBurst = %v, want %v", got, start.Add(16*time.Second))
	}

	// Following Take() at 16s must pace against actual burst admission time (16s -> 18s),
	// not the missed 10s boundary (which would compute 15s and fire immediately at 16s).
	if got := p.Take(); !got.Equal(start.Add(18 * time.Second)) {
		t.Fatalf("following Take = %v, want %v", got, start.Add(18*time.Second))
	}
	if len(clk.slept) != 2 || clk.slept[1] != 2*time.Second {
		t.Fatalf("slept = %v, want 2nd sleep of 2s", clk.slept)
	}
}

func TestDynamicPacerBackwardClockStepUsesSlackAtWindowStart(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fc := &fakeClock{now: start}
	p := New(2, Per(10*time.Second), WithSlack(1), WithClock(fc))

	if got := p.TakeBurst(); !got.Equal(start) {
		t.Fatalf("initial TakeBurst = %v, want %v", got, start)
	}

	// Step clock back to -1s; Take() should wake at windowStart (0s) and consume slack
	// rather than sleeping until the unslacked spacing target (5s).
	fc.now = start.Add(-time.Second)
	if got := p.Take(); !got.Equal(start) {
		t.Fatalf("Take = %v, want %v", got, start)
	}
	if len(fc.slept) != 1 || fc.slept[0] != time.Second {
		t.Fatalf("slept = %v, want [1s]", fc.slept)
	}
}

func TestDynamicPacerAdmissionReleasesReservationAtomically(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Second
	fc := &fakeClock{now: start}
	p := New(3, Per(window), WithClock(fc))

	// Admit 1st request at t=0.
	if got := p.Take(); !got.Equal(start) {
		t.Fatalf("1st Take = %v, want %v", got, start)
	}

	// Put 2nd spread caller as the active spreadQ head sleeping toward 3.333s.
	admitted, _, target, seq, waitCh := p.acquireOrAdmit(fc, true)
	if admitted || waitCh != nil {
		t.Fatalf("expected active spread head, got admitted=%v waitCh=%v", admitted, waitCh)
	}

	// Advance clock to t=4s and commit the spread admission. Its turn reservation
	// must be released under the same lock that increments requestsDone to 2, so
	// an immediately-interleaved TakeBurst() sees 1 free permit instead of sleeping to 10s.
	fc.now = start.Add(4 * time.Second)
	ok, cur, _, nextCh := p.tryAdmitWithClock(fc, true, seq, true, true, target)
	if !ok || !cur.Equal(start.Add(4*time.Second)) || nextCh != nil {
		t.Fatalf("tryAdmitWithClock = (ok=%v, cur=%v, nextCh=%v), want (true, 4s, nil)", ok, cur, nextCh)
	}

	got := p.TakeBurst()
	if !got.Equal(start.Add(4 * time.Second)) {
		t.Fatalf("interleaved TakeBurst = %v, want %v", got, start.Add(4*time.Second))
	}
	if len(fc.slept) != 0 {
		t.Fatalf("slept = %v, want no sleep for free 3rd permit", fc.slept)
	}
}

func TestTurnQueueCountBefore(t *testing.T) {
	var q turnQueue
	if got := q.countBefore(10); got != 0 {
		t.Fatalf("empty countBefore = %d, want 0", got)
	}

	_ = q.acquire(10)
	_ = q.acquire(20)
	_ = q.acquire(30)
	_ = q.acquire(40)

	cases := []struct {
		seq  uint64
		want int
	}{
		{seq: 5, want: 0},
		{seq: 10, want: 0},
		{seq: 15, want: 1},
		{seq: 20, want: 1},
		{seq: 25, want: 2},
		{seq: 30, want: 2},
		{seq: 40, want: 3},
		{seq: 41, want: 4},
		{seq: 100, want: 4},
	}

	for _, tc := range cases {
		if got := q.countBefore(tc.seq); got != tc.want {
			t.Fatalf("countBefore(%d) = %d, want %d", tc.seq, got, tc.want)
		}
	}

	// After releasing head (10 -> 20), counts should shift down by 1.
	_ = q.release()
	if got := q.countBefore(25); got != 1 {
		t.Fatalf("after release countBefore(25) = %d, want 1", got)
	}
	if got := q.countBefore(100); got != 3 {
		t.Fatalf("after release countBefore(100) = %d, want 3", got)
	}
}

func TestDynamicPacerOverdueSpreadNotStarvedByBoundaryBursts(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := time.Millisecond

	// Rate 2 per 1ms with a 0.6ms sleep overrun:
	// 1) 1st Take() at 0ms.
	// 2) 2nd Take() targets 0.5ms and wakes overdue at 1.1ms (window 1).
	// 3) Younger burst takes the spare permit at 1.0ms (window 1).
	// 4) Overdue 2nd Take() wakes at 1.1ms and must immediately use its reserved
	//    permit in window 1 instead of being deferred into window 2 forever.
	spreadSleeping := make(chan struct{})
	wakeSpread := make(chan struct{})
	var closeOnce sync.Once
	releaseSpread := func() { closeOnce.Do(func() { close(wakeSpread) }) }

	var clk *controlledClock
	clk = &controlledClock{
		now: start,
		onSleep: func(call int, d time.Duration) {
			if call == 0 {
				close(spreadSleeping)
				<-wakeSpread
				return
			}
			clk.SetNow(clk.Now().Add(d + 600*time.Microsecond))
		},
	}

	var workers sync.WaitGroup
	t.Cleanup(func() {
		releaseSpread()
		clk.SetNow(start.Add(10 * time.Millisecond))
		waitGroupBounded(t, &workers, "overdue-spread worker")
	})

	p := New(2, Per(window), WithClock(clk))
	if got := p.Take(); !got.Equal(start) {
		t.Fatalf("1st Take = %v, want %v", got, start)
	}

	spread2Done := make(chan time.Time, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		spread2Done <- p.Take()
	}()
	recvBounded(t, spreadSleeping, "2nd Take sleep")

	// Younger burst at window 1 boundary (1.0ms) claims the spare permit.
	clk.SetNow(start.Add(window))
	burstDone := make(chan time.Time, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		burstDone <- p.TakeBurst()
	}()
	if got := recvBounded(t, burstDone, "boundary TakeBurst completion"); !got.Equal(start.Add(window)) {
		t.Fatalf("boundary TakeBurst = %v, want %v", got, start.Add(window))
	}

	// Overdue 2nd Take wakes at 1.1ms and must be admitted immediately in window 1.
	clk.SetNow(start.Add(1100 * time.Microsecond))
	releaseSpread()
	got := recvBounded(t, spread2Done, "overdue 2nd Take completion")
	if want := start.Add(1100 * time.Microsecond); !got.Equal(want) {
		t.Fatalf("overdue 2nd Take = %v, want %v", got, want)
	}
	if len(clk.slept) != 1 {
		t.Fatalf("slept = %v, want single sleep (no cross-window starvation loop)", clk.slept)
	}
}

func TestDynamicPacerQueuedSpreadPreservesScheduledAnchor(t *testing.T) {
	window := 10 * time.Millisecond

	cases := []struct {
		name  string
		start time.Time
	}{
		{
			name:  "modern-timestamp",
			start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:  "before-zero-time",
			start: time.Time{}.Add(-10 * time.Millisecond),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := tc.start

			// Rate 4 per 10ms with a 5ms overrun on the 2nd caller:
			// 1) 1st Take() at 0ms -> anchor 0ms.
			// 2) 2nd Take() targets 2.5ms, wakes at 7.5ms -> anchor 2.5ms.
			// 3) Queued 3rd Take() (due at 5ms) wakes from channel at 7.5ms -> must preserve
			//    scheduled anchor 5ms (not 7.5ms) so queued 4th Take() (due at 7.5ms) also
			//    admits at 7.5ms inside [0, 10ms) instead of sleeping into window 1.
			c2Sleeping := make(chan struct{})
			wakeC2 := make(chan struct{})
			var closeOnce sync.Once
			releaseC2 := func() { closeOnce.Do(func() { close(wakeC2) }) }

			var clk *controlledClock
			clk = &controlledClock{
				now: start,
				onSleep: func(call int, d time.Duration) {
					if call == 0 {
						close(c2Sleeping)
						<-wakeC2
						return
					}
					clk.SetNow(clk.Now().Add(d + 5*time.Millisecond))
				},
			}

			var workers sync.WaitGroup
			t.Cleanup(func() {
				releaseC2()
				clk.SetNow(start.Add(100 * time.Millisecond))
				waitGroupBounded(t, &workers, "queued-spread anchor workers")
			})

			p := New(4, Per(window), WithClock(clk))
			if got := p.Take(); !got.Equal(start) {
				t.Fatalf("1st Take = %v, want %v", got, start)
			}

			c2Done := make(chan time.Time, 1)
			c3Done := make(chan time.Time, 1)
			c4Done := make(chan time.Time, 1)

			workers.Add(1)
			go func() {
				defer workers.Done()
				c2Done <- p.Take()
			}()
			recvBounded(t, c2Sleeping, "2nd Take sleep")

			workers.Add(1)
			go func() {
				defer workers.Done()
				c3Done <- p.Take()
			}()
			waitQueueLen(t, p, true, 1)

			workers.Add(1)
			go func() {
				defer workers.Done()
				c4Done <- p.Take()
			}()
			waitQueueLen(t, p, true, 2)

			// 2nd caller wakes 5ms late at 7.5ms; 3rd and 4th are already due and must
			// both admit at 7.5ms within [0, 10ms) without any extra sleep.
			clk.SetNow(start.Add(7500 * time.Microsecond))
			releaseC2()

			want := start.Add(7500 * time.Microsecond)
			for name, ch := range map[string]chan time.Time{"2nd": c2Done, "3rd": c3Done, "4th": c4Done} {
				got := recvBounded(t, ch, name+" Take completion")
				if !got.Equal(want) {
					t.Fatalf("%s Take = %v, want %v (inside window 0)", name, got, want)
				}
			}
			if len(clk.slept) != 1 {
				t.Fatalf("slept = %v, want only 1 sleep (4th caller should not be pushed to next window)", clk.slept)
			}
		})
	}
}

func TestDynamicPacerTakeSkipsSleepIfDescheduledPastTarget(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := 10 * time.Millisecond

	t.Run("initial-sleep", func(t *testing.T) {
		// Rate 2 per 10ms:
		// 1) New() at 0ms
		// 2) 1st Take() at 0ms -> admits immediately
		// 3) 2nd Take() samples 0ms inside acquireOrAdmit -> targets 5ms
		// 4) 2nd Take() is descheduled until 6ms before sleeping -> recomputes remaining (-1ms <= 0),
		//    skips Sleep entirely, and rechecks/admits at 6ms inside window 0 [0, 10ms).
		nowCall := 0
		var clk *controlledClock
		clk = &controlledClock{
			now: start,
			onNow: func(cur time.Time) time.Time {
				nowCall++
				if nowCall == 3 {
					return start.Add(6 * time.Millisecond)
				}
				return cur
			},
			onSleep: func(call int, d time.Duration) {
				clk.SetNow(clk.Now().Add(d))
			},
		}

		p := New(2, Per(window), WithClock(clk))
		if got := p.Take(); !got.Equal(start) {
			t.Fatalf("1st Take = %v, want %v", got, start)
		}

		got := p.Take()
		want := start.Add(6 * time.Millisecond)
		if !got.Equal(want) {
			t.Fatalf("2nd Take = %v, want %v (inside window 0)", got, want)
		}
		if len(clk.slept) != 0 {
			t.Fatalf("slept = %v, want no sleep after deadline already passed", clk.slept)
		}
	})

	t.Run("retry-sleep", func(t *testing.T) {
		// Rate 2 per 10ms:
		// 1) 1st Take() at 0ms -> admits immediately.
		// 2) 2nd Take() targets 5ms; first Sleep wakes early at 4ms.
		// 3) Retry admission check reads 4ms -> still targets 5ms (would sleep 1ms).
		// 4) Before retry sleep computes remaining, clock advances to 9.5ms -> skips
		//    the stale 1ms sleep (which would land at 10.5ms in window 1) and admits at 9.5ms.
		nowCall := 0
		var clk *controlledClock
		clk = &controlledClock{
			now: start,
			onNow: func(cur time.Time) time.Time {
				nowCall++
				// Call sequence:
				// 1: New() -> 0ms
				// 2: 1st Take() -> 0ms
				// 3: 2nd Take() acquireOrAdmit -> 0ms
				// 4: 2nd Take() initial sleep check -> 0ms -> Sleep(5ms) wakes early at 4ms
				// 5: 2nd Take() retry tryAdmitWithClock -> returns 4ms, advances to 9.5ms for next read
				// 6: 2nd Take() retry sleep check -> 9.5ms (skips sleep)
				// 7: 2nd Take() retry tryAdmitWithClock -> 9.5ms (admits)
				if nowCall == 5 {
					return start.Add(9500 * time.Microsecond)
				}
				return cur
			},
			onSleep: func(call int, d time.Duration) {
				if call == 0 {
					clk.SetNow(start.Add(4 * time.Millisecond))
					return
				}
				clk.SetNow(clk.Now().Add(d))
			},
		}

		p := New(2, Per(window), WithClock(clk))
		if got := p.Take(); !got.Equal(start) {
			t.Fatalf("1st Take = %v, want %v", got, start)
		}

		got := p.Take()
		want := start.Add(9500 * time.Microsecond)
		if !got.Equal(want) {
			t.Fatalf("2nd Take = %v, want %v (inside window 0)", got, want)
		}
		if len(clk.slept) != 1 || clk.slept[0] != 5*time.Millisecond {
			t.Fatalf("slept = %v, want only initial [5ms] sleep", clk.slept)
		}
	})
}

func TestTurnQueueReleasesOversizedBackingArray(t *testing.T) {
	const total = 1000
	var q turnQueue
	wantChs := make([]chan struct{}, 0, total-1)

	if ch := q.acquire(1); ch != nil {
		t.Fatalf("first acquire returned non-nil channel")
	}
	for i := uint64(2); i <= total; i++ {
		ch := q.acquire(i)
		if ch == nil {
			t.Fatalf("acquire(%d) returned nil channel", i)
		}
		wantChs = append(wantChs, ch)
	}
	if cap(q.entries) <= maxRetainedQueueCap {
		t.Fatalf("expected backing array capacity > %d after surge, got %d", maxRetainedQueueCap, cap(q.entries))
	}

	// Drain with a bounded loop and verify strict FIFO channel handoff through compaction.
	for i, want := range wantChs {
		got := q.release()
		if got != want {
			t.Fatalf("release #%d returned wrong channel (FIFO corrupted at index %d)", i+1, i)
		}
	}
	if got := q.release(); got != nil {
		t.Fatalf("final release returned non-nil channel")
	}
	if q.busy {
		t.Fatalf("queue still busy after %d releases", total)
	}
	if cap(q.entries) > maxRetainedQueueCap {
		t.Fatalf("cap(entries) after drain = %d, want <= %d", cap(q.entries), maxRetainedQueueCap)
	}
}

type recurringPairBarrierClock struct {
	mu      sync.Mutex
	now     time.Time
	calls   int
	waiting chan struct{}
	onSleep func(call int, d time.Duration)
	sleeps  int
}

func (c *recurringPairBarrierClock) Now() time.Time {
	c.mu.Lock()
	c.calls++
	if c.calls == 1 {
		// Constructor read returns immediately.
		t := c.now
		c.mu.Unlock()
		return t
	}
	if c.waiting == nil {
		ch := make(chan struct{})
		c.waiting = ch
		c.mu.Unlock()
		<-ch
		c.mu.Lock()
		t := c.now
		c.mu.Unlock()
		return t
	}
	ch := c.waiting
	c.waiting = nil
	t := c.now
	c.mu.Unlock()
	close(ch)
	return t
}

func (c *recurringPairBarrierClock) SetNow(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *recurringPairBarrierClock) Sleep(d time.Duration) {
	c.mu.Lock()
	call := c.sleeps
	c.sleeps++
	cb := c.onSleep
	c.mu.Unlock()
	if cb != nil {
		cb(call, d)
	}
}

func TestDynamicPacerBarrierClockDoesNotDeadlock(t *testing.T) {
	t.Run("recurring-pair-barrier-initial", func(t *testing.T) {
		clk := &recurringPairBarrierClock{
			now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		p := New(2, Per(10*time.Second), WithClock(clk))

		var wg sync.WaitGroup
		wg.Add(2)
		for i := 0; i < 2; i++ {
			go func() {
				defer wg.Done()
				_ = p.TakeBurst()
			}()
		}
		waitGroupBoundedFatal(t, &wg, "recurring pair barrier initial TakeBurst")
	})

	t.Run("recurring-pair-barrier-retry", func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		window := 10 * time.Second

		bothSleeping := make(chan struct{})
		wakeBoth := make(chan struct{})
		var wakeOnce sync.Once
		releaseBoth := func() { wakeOnce.Do(func() { close(wakeBoth) }) }

		var sleepCount atomic.Int32
		var clk *recurringPairBarrierClock
		clk = &recurringPairBarrierClock{
			now: start,
			onSleep: func(call int, d time.Duration) {
				if call < 2 {
					if sleepCount.Add(1) == 2 {
						close(bothSleeping)
					}
					<-wakeBoth
					return
				}
				clk.SetNow(clk.Now().Add(d))
			},
		}

		var workers sync.WaitGroup
		t.Cleanup(func() {
			releaseBoth()
			waitGroupBounded(t, &workers, "recurring barrier retry workers")
		})

		p := New(2, Per(window), WithSlack(1), WithClock(clk))
		// Fill window 0 [0, 10s) with a pair of concurrent bursts (pair #1).
		var fillWG sync.WaitGroup
		fillWG.Add(2)
		for i := 0; i < 2; i++ {
			go func() {
				defer fillWG.Done()
				_ = p.TakeBurst()
			}()
		}
		waitGroupBoundedFatal(t, &fillWG, "fill window 0 pair")

		// Launch one spread caller and one burst caller; both pair up on initial
		// acquire (pair #2), sleep-duration check (pair #3), and retry admission (pair #4).
		workers.Add(2)
		go func() {
			defer workers.Done()
			_ = p.Take()
		}()
		go func() {
			defer workers.Done()
			_ = p.TakeBurst()
		}()

		recvBounded(t, bothSleeping, "both retry callers sleeping")
		clk.SetNow(start.Add(window))
		releaseBoth()
		waitGroupBoundedFatal(t, &workers, "recurring pair barrier retry admission")
	})
}

func TestDynamicPacerClockFreshnessAndSampleTimeContract(t *testing.T) {
	t.Run("default-clock-samples-under-mutex-across-rollover", func(t *testing.T) {
		window := 60 * time.Millisecond
		p := New(1, Per(window))
		origin := p.monoOrigin

		// Lock p.mu, ensure caller 1 has started before rollover, then hold p.mu
		// past the window 0 -> window 1 boundary. Because realClock is sampled under
		// p.mu, caller 1 must observe a timestamp >= unlockAt (in window >= 1), and
		// a subsequent TakeBurst must be pushed to a later window.
		p.mu.Lock()
		started := make(chan struct{})
		c1Done := make(chan time.Time, 1)
		go func() {
			close(started)
			c1Done <- p.TakeBurst()
		}()
		recvBounded(t, started, "caller 1 goroutine start")
		time.Sleep(10 * time.Millisecond)

		if rem := window + 15*time.Millisecond - time.Since(origin); rem > 0 {
			time.Sleep(rem)
		}
		unlockAt := time.Now()
		p.mu.Unlock()

		t1 := recvBounded(t, c1Done, "caller 1 completion")
		if t1.Before(unlockAt) {
			t.Fatalf("caller 1 sampled %v before mutex unlock %v (stale pre-lock sample)", t1.Sub(origin), unlockAt.Sub(origin))
		}
		w1 := t1.Sub(origin) / window
		if w1 < 1 {
			t.Fatalf("caller 1 admitted in expired window %d, want >= 1", w1)
		}

		t2 := p.TakeBurst()
		w2 := t2.Sub(origin) / window
		if w2 <= w1 {
			t.Fatalf("both callers admitted in window %d (t1=%v, t2=%v)", w1, t1.Sub(origin), t2.Sub(origin))
		}
	})

	t.Run("custom-clock-sample-time-semantics", func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		window := 10 * time.Second

		// Custom clocks are evaluated at their sampled timestamp outside p.mu.
		// Caller A samples t=9s and pauses before acquiring p.mu while the clock
		// advances to t=12s with no intervening pacer calls. Caller A commits at its
		// sampled t=9s in [0, 10s), Caller B at t=12s rolls to [10s, 20s) and takes
		// window 1's permit, and Caller C at t=12s waits until window 2 (20s).
		aInNow := make(chan struct{})
		releaseA := make(chan struct{})
		var releaseOnce sync.Once
		unlockA := func() { releaseOnce.Do(func() { close(releaseA) }) }

		var nowCalls atomic.Int32
		var clk *controlledClock
		clk = &controlledClock{
			now: start.Add(9 * time.Second),
			onSleep: func(call int, d time.Duration) {
				clk.SetNow(clk.Now().Add(d))
			},
		}
		clk.onNow = func(cur time.Time) time.Time {
			if nowCalls.Add(1) == 2 { // Caller A's Now() sampled at t=9s
				clk.mu.Unlock()
				close(aInNow)
				<-releaseA
				clk.mu.Lock()
			}
			return clk.now
		}

		var workers sync.WaitGroup
		t.Cleanup(func() {
			unlockA()
			waitGroupBounded(t, &workers, "sample-time worker")
		})

		p := New(1, Per(window), WithClock(clk))
		p.windowStart = start
		p.windowEnd = start.Add(window)

		aDone := make(chan time.Time, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			aDone <- p.TakeBurst()
		}()
		recvBounded(t, aInNow, "caller A paused in Now")

		// Advance clock to t=12s while Caller A is paused, then resume Caller A.
		clk.SetNow(start.Add(12 * time.Second))
		unlockA()
		if got := recvBounded(t, aDone, "caller A completion"); !got.Equal(start.Add(9 * time.Second)) {
			t.Fatalf("caller A = %v, want sampled %v", got, start.Add(9*time.Second))
		}

		// Caller B at t=12s rolls to window 1 [10s, 20s) and takes its permit.
		bDone := make(chan time.Time, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			bDone <- p.TakeBurst()
		}()
		if got := recvBounded(t, bDone, "caller B completion"); !got.Equal(start.Add(12 * time.Second)) {
			t.Fatalf("caller B = %v, want %v", got, start.Add(12*time.Second))
		}

		// Caller C at t=12s sees window 1 full and waits until window 2 (20s).
		cDone := make(chan time.Time, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			cDone <- p.TakeBurst()
		}()
		if got := recvBounded(t, cDone, "caller C completion"); !got.Equal(start.Add(20 * time.Second)) {
			t.Fatalf("caller C = %v, want %v", got, start.Add(20*time.Second))
		}
	})
}

func TestDynamicPacerLongWindowUsesMonotonicOrigin(t *testing.T) {
	// 200-year window started today exceeds Go's 33-bit monotonic wall-time ceiling (year 2157).
	// Default realClock pacing must use monotonic elapsed offsets from monoOrigin for
	// both admission and sleep calculations.
	longWindow := 200 * 365 * 24 * time.Hour
	p := New(2, Per(longWindow))

	if !p.useMono {
		t.Fatalf("expected useMono=true for default realClock")
	}
	if !strings.Contains(p.monoOrigin.String(), "m=") {
		t.Fatalf("monoOrigin = %q, want monotonic clock reading", p.monoOrigin.String())
	}
	if got := p.windowEnd.Sub(p.windowStart); got != longWindow {
		t.Fatalf("window duration = %v, want %v", got, longWindow)
	}

	// Drive two Take() calls using monotonic samples anchored to monoOrigin.
	base := p.monoOrigin
	fc := &fakeClock{now: base}
	p.clock = fc

	t1 := p.Take()
	if !t1.Equal(base) {
		t.Fatalf("1st Take = %v, want %v", t1, base)
	}
	if !p.lastRequestAt.Equal(time.Unix(0, 0)) {
		t.Fatalf("1st lastRequestAt = %v, want %v", p.lastRequestAt, time.Unix(0, 0))
	}

	// 2nd Take() at base + 1s should target half the 200-year window (100y),
	// sleeping 100y - 1s and setting internal anchor to epoch + 100y.
	halfWindow := longWindow / 2
	fc.now = base.Add(time.Second)
	t2 := p.Take()

	wantSleep := halfWindow - time.Second
	if len(fc.slept) != 1 || fc.slept[0] != wantSleep {
		t.Fatalf("slept = %v, want [%v]", fc.slept, wantSleep)
	}
	if wantT2 := base.Add(halfWindow); !t2.Equal(wantT2) {
		t.Fatalf("2nd Take = %v, want %v", t2, wantT2)
	}
	if wantAnchor := time.Unix(0, 0).Add(halfWindow); !p.lastRequestAt.Equal(wantAnchor) {
		t.Fatalf("2nd lastRequestAt = %v, want %v", p.lastRequestAt, wantAnchor)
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

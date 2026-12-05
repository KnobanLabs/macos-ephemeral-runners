package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// A day of jobs of three sizes, one of them macOS, on one Mac, through the
// host and a model of each pool's controller: GitHub hands a pool only the
// jobs its capacity asks for, and the rest wait in GitHub's queue. No Linux
// VM may wait on the host longer than hold_after plus the longest job, and
// no macOS VM longer than that plus the longest macOS job, its wait for a
// macOS slot. The budgets and Apple's cap must hold throughout. Each seed
// is another day.
//
// GitHub takes back a job whose runner hasn't come 5 and 10 minutes after
// assigning it, and assigns it again within a second. The controller keeps
// the waiting VM through that (takeBackGrace), so the host sees nothing,
// which is the day above. The "restarted" days show what a VM that went and
// came back would cost: its wait starting over at each take-back, a bound
// 10 minutes longer. These days drive the host alone;
// TestPoolTakeBacksUnderLoad drives the controller through take-backs.
func TestHostDayOfJobs(t *testing.T) {
	for seed := range uint64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { simulateDay(t, seed, false) })
		t.Run(fmt.Sprint(seed, "/restarted"), func(t *testing.T) { simulateDay(t, seed, true) })
	}
}

func simulateDay(t *testing.T, seed uint64, restarted bool) {
	const (
		holdAfter = 10 * time.Minute
		longest   = 60 * time.Minute
	)
	type size struct {
		name     string
		need     Demand
		share    float64 // of jobs
		min, max time.Duration
	}
	sizes := []size{
		{"small", Demand{MemoryMB: 4096 + 512, CPU: 2}, 0.45, 2 * time.Minute, 15 * time.Minute},
		{"large", Demand{MemoryMB: 16384 + 512, CPU: 4}, 0.25, 10 * time.Minute, longest},
		{"macos", Demand{MemoryMB: 7168 + 512, CPU: 3, MacOS: 1}, 0.3, 5 * time.Minute, longest},
	}
	budget := HostBudget{MemoryMB: 57344, VCPUs: 32, MacOSVMs: 2}
	h, clk, logs := testHost(t, budget, holdAfter)
	start := clk.Now()

	type vm struct {
		req       *hostRequest
		requested time.Time
		run       time.Duration
		started   bool
		finished  bool
	}
	type pool struct {
		size
		queue  []time.Duration // jobs at GitHub, by run time
		active []*vm
	}
	pools := make([]*pool, len(sizes))
	for i, s := range sizes {
		pools[i] = &pool{size: s}
	}

	// Arrivals: about 10 an hour overnight and 24 an hour from 08:00 to
	// 18:00, which more than fills the Mac at its peak.
	rng := rand.New(rand.NewPCG(seed, 2))
	jobs := 0
	for at := time.Duration(0); at < 24*time.Hour; {
		rate := 10.0
		if h := at.Hours(); h >= 8 && h < 18 {
			rate = 24
		}
		at += time.Duration(rng.ExpFloat64() / rate * float64(time.Hour))
		x, p := rng.Float64(), pools[len(pools)-1]
		for _, q := range pools {
			if x < q.share {
				p = q
				break
			}
			x -= q.share
		}
		run := p.min + time.Duration(rng.Int64N(int64(p.max-p.min)))
		clk.AfterFunc(at, func() { p.queue = append(p.queue, run) })
		jobs++
	}

	var waits []time.Duration
	var worst, worstMacOS time.Duration
	passed := 0 // a smaller VM started while an older, larger one waited
	poll := func() {
		now := clk.Now()
		for _, p := range pools {
			for _, v := range p.active {
				if v.started || !granted(v.req) {
					continue
				}
				v.started = true
				wait := now.Sub(v.requested)
				waits = append(waits, wait)
				if v.req.need.MacOS > 0 {
					worstMacOS = max(worstMacOS, wait)
				} else {
					worst = max(worst, wait)
				}
				for _, o := range pools {
					for _, w := range o.active {
						if !w.started && w.req.need.MemoryMB > v.req.need.MemoryMB && w.requested.Before(v.requested) {
							passed++
						}
					}
				}
				l := v.req.lease
				clk.AfterFunc(v.run, func() { h.Release(l); v.finished = true })
			}
			p.active = slices.DeleteFunc(p.active, func(v *vm) bool { return v.finished })
		}
		for _, p := range pools {
			capacity := len(p.active) + h.Extra(p.name, p.need)
			desired := min(capacity, len(p.queue)+len(p.active))
			for len(p.active) < desired {
				v := &vm{req: h.Request(p.name, p.need), requested: now, run: p.queue[0]}
				p.queue = p.queue[1:]
				p.active = append(p.active, v)
				if restarted {
					for _, at := range []time.Duration{5 * time.Minute, 10 * time.Minute} {
						clk.AfterFunc(at, func() {
							if !granted(v.req) {
								h.Withdraw(v.req)
								v.req = h.Request(p.name, p.need)
							}
						})
					}
				}
			}
		}
		h.mu.Lock()
		free := h.free
		h.mu.Unlock()
		if free.MemoryMB < 0 || free.CPU < 0 || free.MacOS < 0 || free.Slots < 0 {
			t.Fatalf("budget exceeded at %s: free %+v", now.Sub(start), free)
		}
	}
	for clk.step(start.Add(72 * time.Hour)) {
		poll()
		poll() // VMs granted by the first poll's requests
	}

	if len(waits) != jobs {
		t.Fatalf("%d of %d jobs started", len(waits), jobs)
	}
	limit, limitMacOS := holdAfter+longest, holdAfter+2*longest
	if restarted {
		limit += 10 * time.Minute
		limitMacOS += 10 * time.Minute
	}
	if worst > limit {
		t.Errorf("a Linux VM waited %s on the host, past its bound (%s)", worst, limit)
	}
	if worstMacOS > limitMacOS {
		t.Errorf("a macOS VM waited %s on the host, past its bound, its wait for a slot included (%s)", worstMacOS, limitMacOS)
	}
	holds := strings.Count(logs.String(), "Holding for")
	if holds == 0 || passed == 0 {
		t.Errorf("the day never exercised a hold (%d) or a small VM passing a large one (%d)", holds, passed)
	}
	slices.Sort(waits)
	t.Logf("%d jobs; host wait p50 %s, p99 %s, worst Linux %s, worst macOS %s; %d holds; %d passes",
		jobs, waits[len(waits)/2], waits[len(waits)*99/100], worst, worstMacOS, holds, passed)
}

// A steady stream of small jobs never leaves room for a large one, so with
// pure greedy admission it waits as long as the stream lasts. The hold
// starts it within hold_after plus the longest running job.
func TestHostHoldEndsStarvation(t *testing.T) {
	for _, c := range []struct {
		holdAfter time.Duration
		bounded   bool
	}{{10 * time.Minute, true}, {0, false}} {
		h, clk, _ := testHost(t, HostBudget{MemoryMB: 32768, VCPUs: 32, MacOSVMs: 2}, c.holdAfter)
		const smallRun = 5 * time.Minute
		var smalls []*hostRequest
		started := func() {
			smalls = slices.DeleteFunc(smalls, func(r *hostRequest) bool {
				if granted(r) {
					clk.AfterFunc(smallRun, func() { h.Release(r.lease) })
					return true
				}
				return false
			})
		}
		// One small job a minute for four hours: five run at once, 23 GB
		// of the 32 GB.
		for at := time.Duration(0); at < 4*time.Hour; at += time.Minute {
			clk.AfterFunc(at, func() { smalls = append(smalls, h.Request("small", small)) })
		}
		start := clk.Now()
		for clk.step(start.Add(10 * time.Minute)) {
			started()
		}
		big := h.Request("large", large)
		requested := clk.Now()
		for !granted(big) && clk.step(requested.Add(5*time.Hour)) {
			started()
		}
		waited := clk.Now().Sub(requested)
		if bounded := granted(big) && waited <= c.holdAfter+smallRun; bounded != c.bounded {
			t.Errorf("hold_after %s: the large VM waited %s (started: %v)", c.holdAfter, waited, granted(big))
		}
		t.Logf("hold_after %s: the large VM waited %s", c.holdAfter, waited)
	}
}

// The same stream of small jobs, with the large job's pool driven through
// its controller as GitHub drives it: the job assigned, then taken back 5
// and 10 minutes later and assigned again a second after each, with a poll
// every 50 seconds in between. The controller keeps the job's VM through the
// take-backs (keepFor), so the hold comes at hold_after from the first
// assignment, and the job starts within hold_after plus the longest small
// job. A VM let go at each take-back would wait about 10 minutes longer.
func TestPoolTakeBacksUnderLoad(t *testing.T) {
	const (
		holdAfter = 10 * time.Minute
		smallRun  = 5 * time.Minute
	)
	h, clk, logs := testHost(t, HostBudget{MemoryMB: 32768, VCPUs: 32, MacOSVMs: 2}, holdAfter)
	var smalls []*hostRequest
	started := func() {
		smalls = slices.DeleteFunc(smalls, func(r *hostRequest) bool {
			if granted(r) {
				clk.AfterFunc(smallRun, func() { h.Release(r.lease) })
				return true
			}
			return false
		})
	}
	for at := time.Duration(0); at < 4*time.Hour; at += time.Minute {
		clk.AfterFunc(at, func() { smalls = append(smalls, h.Request("small", small)) })
	}
	start := clk.Now()
	for clk.step(start.Add(10 * time.Minute)) {
		started()
	}

	c, _, _ := testPool(t, h, Pool{Name: "large", OS: "linux", CPU: 4, MemoryMB: 16384}, HostConfig{})
	ctx := context.Background()
	assigned := 1
	poll := func() { c.HandleDesiredRunnerCount(ctx, assigned) }
	assignedAt := clk.Now()
	poll()
	for _, at := range []time.Duration{5 * time.Minute, 10 * time.Minute} {
		clk.AfterFunc(at, func() { assigned = 0; poll() })
		clk.AfterFunc(at+time.Second, func() { assigned = 1; poll() })
	}
	for at := 50 * time.Second; at < time.Hour; at += 50 * time.Second {
		clk.AfterFunc(at, poll)
	}
	largeGranted := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, r := range c.runners {
			if r.getState() != stateDone && granted(r.request) {
				return true
			}
		}
		return false
	}
	for !largeGranted() && clk.step(assignedAt.Add(time.Hour)) {
		started()
	}
	waited := clk.Now().Sub(assignedAt)
	if !largeGranted() || waited > holdAfter+smallRun {
		t.Fatalf("the large job started %s after its first assignment, past hold_after plus the longest small job:\n%s",
			waited, logs.String())
	}
	t.Logf("the large job started %s after its first assignment", waited)
}

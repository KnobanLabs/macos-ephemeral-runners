package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// A pool with labels registers them alone, so its name isn't one of them; a
// pool without labels registers its name. A scale set registered the old
// way, with the name added, differs and is brought into line at start.
func TestScaleSetLabels(t *testing.T) {
	label := func(names ...string) []scaleset.Label {
		out := make([]scaleset.Label, len(names))
		for i, n := range names {
			out[i] = scaleset.Label{Name: n}
		}
		return out
	}
	for _, c := range []struct {
		name     string
		pool     Pool
		want     []string
		existing []scaleset.Label // what GitHub holds
		update   bool
	}{
		{"no labels: the name", Pool{Name: "tart-ubuntu-arm64"}, []string{"tart-ubuntu-arm64"}, label("tart-ubuntu-arm64"), false},
		{"labels alone", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}}, []string{"acme-small"}, label("acme-small"), false},
		{"several labels", Pool{Name: "acme-large-7c1e", Labels: []string{"acme-large", "acme-default"}},
			[]string{"acme-default", "acme-large"}, label("acme-default", "acme-large"), false},
		{"the name listed as a label stays", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small-7c1e", "acme-small"}},
			[]string{"acme-small", "acme-small-7c1e"}, label("acme-small-7c1e", "acme-small"), false},
		{"registered with the name too: updated", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}},
			[]string{"acme-small"}, label("acme-small-7c1e", "acme-small"), true},
		{"labels changed: updated", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}},
			[]string{"acme-small"}, label("acme-tiny"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := scaleSetLabels(c.pool)
			if names := labelNames(got); !slices.Equal(names, c.want) {
				t.Fatalf("labels = %v, want %v", names, c.want)
			}
			if update := !sameLabels(c.existing, got); update != c.update {
				t.Fatalf("update = %v, want %v", update, c.update)
			}
		})
	}
}

// Scaling down withdraws a waiting VM from the host at once, so the capacity
// sent next still holds the pool's one job in hand, and it keeps the oldest
// waiting VM, which may be holding the host.
func TestPoolScaleDownKeepsOldestWaiting(t *testing.T) {
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	blocker := h.Request("other", Demand{MemoryMB: 4608, CPU: 1})
	c, out, _ := testPool(t, h, Pool{Name: "small", OS: "linux", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1)
	clk.Advance(time.Minute)
	// Over-assigned: a second job waits too.
	c.spawn(c.demand(ctx))
	h.mu.Lock()
	oldest := h.waiting[0]
	h.mu.Unlock()
	if got, _ := c.HandleDesiredRunnerCount(ctx, 1); got != 1 {
		t.Fatalf("desired %d, want 1", got)
	}
	h.mu.Lock()
	waiting := append([]*hostRequest(nil), h.waiting...)
	h.mu.Unlock()
	if len(waiting) != 1 || waiting[0] != oldest {
		t.Fatalf("waiting = %v, want only the oldest request", waiting)
	}
	if out.last != 1 {
		t.Fatalf("capacity %d right after scaling down, want 1", out.last)
	}
	// Down to none: at once, the capacity is the one job in hand again.
	c.HandleDesiredRunnerCount(ctx, 0)
	if out.last != 1 {
		t.Fatalf("capacity %d with nothing waiting, want 1", out.last)
	}
	h.Release(blocker.lease)
}

// A VM granted after pulling its image again grew the image's disk past
// what it was charged gives its room back instead of starting.
func TestServeRefusesAGrownImage(t *testing.T) {
	const image = "ghcr.io/example/ubuntu:24.04"
	tart := fakeTart(t, listed(image, `"Disk":80,"Size":20`))
	hostCfg := HostConfig{VMOverheadMB: 512, DiskBudgetGB: 300}
	h := newHost(HostBudget{MemoryMB: 100000, VCPUs: 100, DiskBytes: 300e9, MacOSVMs: 2}, 0, slog.New(slog.DiscardHandler), newFakeClock())
	c, _, _ := testPool(t, h, Pool{Name: "small", OS: "linux", Image: image, CPU: 2, MemoryMB: 4096}, hostCfg)
	c.tart = tart
	ctx := context.Background()
	r := &runner{name: "r", request: h.Request(c.key, c.demand(ctx))}
	list := filepath.Join(filepath.Dir(tart.Bin), "list.json")
	if err := os.WriteFile(list, []byte(listed(image, `"Disk":100,"Size":20`)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.serve(ctx, c.log, r); err == nil || !strings.Contains(err.Error(), "grew") {
		t.Fatalf("serve = %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.free != h.total {
		t.Fatalf("the lease wasn't returned: free %+v", h.free)
	}
}

// When Tart can't tell the image's size, the pool keeps charging the size it
// read before.
func TestDemandKeepsTheLastSize(t *testing.T) {
	h := newHost(HostBudget{MemoryMB: 100000, VCPUs: 100, DiskBytes: 300e9, MacOSVMs: 2}, 0, slog.New(slog.DiscardHandler), newFakeClock())
	c, _, logs := testPool(t, h, Pool{Name: "mac", OS: "macos", Image: "ghcr.io/example/macos:latest", CPU: 3, MemoryMB: 7168}, HostConfig{DiskBudgetGB: 300})
	c.tart = fakeTart(t, listed(c.pool.Image, `"Disk":140,"Size":50`))
	if got := c.demand(context.Background()); got.DiskBytes != 140e9 || got.MacOS != 1 {
		t.Fatalf("demand = %+v", got)
	}
	c.tart = fakeTart(t, listed(c.pool.Image, `"Disk":null`))
	if got := c.demand(context.Background()); got.DiskBytes != 140e9 {
		t.Fatalf("demand after a failed read = %+v, want the last size", got)
	}
	if !strings.Contains(logs.String(), "charging the size read before") {
		t.Fatalf("not logged:\n%s", logs.String())
	}
}

// Tart's disk sizes are exact, so a disk budget of two 140 GB images holds
// exactly two of their VMs, at startup and at grant.
func TestExactDiskBudgetHoldsTwoImages(t *testing.T) {
	pool := Pool{Name: "mac", OS: "macos", Image: "ghcr.io/example/macos:latest", CPU: 3, MemoryMB: 7168}
	hostCfg := HostConfig{VMOverheadMB: 512, DiskBudgetGB: 280, MemoryBudgetMB: 65536, VCPUBudget: 32, MaxMacOSVMs: 2}
	tart := fakeTart(t, listed(pool.Image, `"Disk":140,"Size":51`))
	size, _, err := tart.ImageSize(context.Background(), pool.Image)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Host: hostCfg, Deployments: []*Deployment{{Name: "acme", Pools: []Pool{{
		Name: pool.Name, OS: pool.OS, Image: pool.Image, CPU: pool.CPU, MemoryMB: pool.MemoryMB, MinIdle: 2,
	}}}}}
	b, err := cfg.ResolveBudget(map[string]int64{pool.Image: size})
	if err != nil {
		t.Fatalf("two idle 140 GB VMs refused by a 280 GB budget: %v", err)
	}
	h := newHost(b, 0, slog.New(slog.DiscardHandler), newFakeClock())
	c, out, _ := testPool(t, h, pool, hostCfg)
	c.tart = tart
	if got, _ := c.HandleDesiredRunnerCount(context.Background(), 2); got != 2 || out.last != 3 {
		t.Fatalf("desired %d, capacity %d; want both VMs started, plus one in hand", got, out.last)
	}
}

// capacityRecorder stands in for the listener.
type capacityRecorder struct{ last int }

func (c *capacityRecorder) SetMaxRunners(n int) { c.last = n }

// testPool is a pool controller on host h whose runners only wait for the
// host and then hold their lease until stopped, so no VM boots.
func testPool(t *testing.T, h *Host, pool Pool, hostCfg HostConfig) (*poolController, *capacityRecorder, *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	logs := &syncBuffer{}
	out := &capacityRecorder{last: -1}
	c := &poolController{
		deployment:  "acme",
		pool:        pool,
		key:         "acme/" + pool.Name,
		hostConfig:  hostCfg,
		host:        h,
		tart:        &Tart{Bin: "/nonexistent/tart"},
		log:         slog.New(slog.NewTextHandler(logs, nil)),
		runnersCtx:  ctx,
		runners:     map[string]*runner{},
		capacityOut: out,
	}
	c.startVM = func(ctx context.Context, r *runner) {
		if l, err := h.Wait(ctx, r.request); err == nil {
			<-ctx.Done()
			h.Release(l)
		}
		r.setState(stateDone)
		c.forget(r)
	}
	t.Cleanup(func() {
		cancel()
		c.wg.Wait()
	})
	return c, out, logs
}

func waitActive(t *testing.T, c *poolController, n int) {
	t.Helper()
	for range 200 {
		if c.active() == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("active = %d, want %d", c.active(), n)
}

func TestPoolCapacity(t *testing.T) {
	hostCfg := HostConfig{VMOverheadMB: 512}
	// Three 4 GB VMs fit by memory, with their overhead.
	h := newHost(HostBudget{MemoryMB: 3 * 4608, VCPUs: 32, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.DiscardHandler), newFakeClock())
	c, out, _ := testPool(t, h, Pool{Name: "small", OS: "linux", CPU: 2, MemoryMB: 4096}, hostCfg)
	ctx := context.Background()

	// Idle: everything that fits.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 0); got != 0 || out.last != 3 {
		t.Fatalf("idle: desired %d, capacity %d; want 0, 3", got, out.last)
	}
	// Five jobs: three start, and the capacity is theirs plus one in hand.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 5); got != 3 || out.last != 4 {
		t.Fatalf("busy: desired %d, capacity %d; want 3, 4", got, out.last)
	}
	// The job in hand waits on the host; the capacity stays.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 5); got != 4 || out.last != 4 {
		t.Fatalf("one in hand: desired %d, capacity %d; want 4, 4", got, out.last)
	}
	h.mu.Lock()
	waiting := len(h.waiting)
	h.mu.Unlock()
	if waiting != 1 {
		t.Fatalf("%d VMs wait on the host, want the 1 in hand", waiting)
	}
	// Demand falls: surplus runners go.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 1); got != 1 {
		t.Fatalf("desired %d, want 1", got)
	}
	waitActive(t, c, 1)
	c.HandleDesiredRunnerCount(ctx, 0)
	// Stopped runners return their capacity as their VMs go.
	for range 200 {
		h.mu.Lock()
		free := h.free
		h.mu.Unlock()
		if free == h.total {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if c.HandleDesiredRunnerCount(ctx, 0); out.last != 3 {
		t.Fatalf("capacity %d once the host is free again, want 3", out.last)
	}
}

// A macOS pool asks GitHub for no more than the free macOS slots, plus its
// one job in hand, whatever the memory allows.
func TestPoolMacOSCapacity(t *testing.T) {
	h := newHost(HostBudget{MemoryMB: 1 << 20, VCPUs: 1000, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.DiscardHandler), newFakeClock())
	c, out, _ := testPool(t, h, Pool{Name: "mac", OS: "macos", CPU: 3, MemoryMB: 7168}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	if got, _ := c.HandleDesiredRunnerCount(ctx, 0); got != 0 || out.last != 2 {
		t.Fatalf("idle: desired %d, capacity %d; want 0, 2", got, out.last)
	}
	if got, _ := c.HandleDesiredRunnerCount(ctx, 5); got != 2 || out.last != 3 {
		t.Fatalf("busy: desired %d, capacity %d; want 2, 3", got, out.last)
	}
	// A Linux pool on the same host is unaffected by the cap.
	linux, linuxOut, _ := testPool(t, h, Pool{Name: "ubuntu", OS: "linux", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	if got, _ := linux.HandleDesiredRunnerCount(ctx, 4); got != 4 || linuxOut.last < 4 {
		t.Fatalf("Linux pool: desired %d, capacity %d", got, linuxOut.last)
	}
}

func TestPoolMaxRunnersCaps(t *testing.T) {
	h := newHost(HostBudget{MemoryMB: 100000, VCPUs: 100, MacOSVMs: 2}, 0, slog.New(slog.DiscardHandler), newFakeClock())
	c, out, _ := testPool(t, h, Pool{Name: "small", OS: "linux", CPU: 2, MemoryMB: 4096, MaxRunners: 2}, HostConfig{VMOverheadMB: 512})
	if got, _ := c.HandleDesiredRunnerCount(context.Background(), 10); got != 2 || out.last != 2 {
		t.Fatalf("desired %d, capacity %d; want both capped at max_runners 2", got, out.last)
	}
}

func TestPoolThatCantFitTakesNoJobs(t *testing.T) {
	// A 120 GB image disk against a 100 GB disk budget.
	hostCfg := HostConfig{VMOverheadMB: 512, DiskBudgetGB: 100}
	h := newHost(HostBudget{MemoryMB: 100000, VCPUs: 100, DiskBytes: 100e9, MacOSVMs: 2}, time.Minute, slog.New(slog.DiscardHandler), newFakeClock())
	c, out, logs := testPool(t, h, Pool{Name: "grown", OS: "linux", Image: "ghcr.io/example/ubuntu:24.04", CPU: 2, MemoryMB: 4096}, hostCfg)
	c.tart = fakeTart(t, listed(c.pool.Image, `"Disk":120,"Size":20`))
	if got, _ := c.HandleDesiredRunnerCount(context.Background(), 3); got != 0 || out.last != 0 || c.active() != 0 {
		t.Fatalf("desired %d, capacity %d, active %d; want none", got, out.last, c.active())
	}
	if !strings.Contains(logs.String(), "can't fit even an empty host") {
		t.Fatalf("not logged:\n%s", logs.String())
	}
	// Another pool on the same host is unaffected.
	other, otherOut, _ := testPool(t, h, Pool{Name: "small", OS: "linux", Image: "ghcr.io/example/ubuntu:24.04", CPU: 2, MemoryMB: 4096, DiskGB: 20}, hostCfg)
	other.tart = fakeTart(t, listed(other.pool.Image, `"Disk":20,"Size":10`))
	if got, _ := other.HandleDesiredRunnerCount(context.Background(), 1); got != 1 || otherOut.last < 1 {
		t.Fatalf("other pool: desired %d, capacity %d", got, otherOut.last)
	}
}

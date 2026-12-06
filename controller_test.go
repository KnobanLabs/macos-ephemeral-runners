package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// fakeScaleSets stands in for GitHub's scale set API, as it behaves: an
// update is accepted and keeps the labels as they were. With nameOnly, a
// create keeps only the name as a label, as a server without custom labels
// does.
type fakeScaleSets struct {
	sets     map[string]*scaleset.RunnerScaleSet
	nextID   int
	nameOnly bool
	calls    []string
}

func (f *fakeScaleSets) GetRunnerScaleSet(_ context.Context, _ int, name string) (*scaleset.RunnerScaleSet, error) {
	f.calls = append(f.calls, "get")
	if s, ok := f.sets[name]; ok {
		c := *s
		return &c, nil
	}
	return nil, nil
}

func (f *fakeScaleSets) GetRunnerScaleSetByID(_ context.Context, id int) (*scaleset.RunnerScaleSet, error) {
	f.calls = append(f.calls, "getByID")
	for _, s := range f.sets {
		if s.ID == id {
			c := *s
			return &c, nil
		}
	}
	return nil, errors.New("not found")
}

func (f *fakeScaleSets) CreateRunnerScaleSet(_ context.Context, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.calls = append(f.calls, "create")
	f.nextID++
	c := *s
	c.ID = f.nextID
	if f.nameOnly {
		c.Labels = []scaleset.Label{{Name: s.Name}}
	}
	f.sets[s.Name] = &c
	r := c
	return &r, nil
}

func (f *fakeScaleSets) DeleteRunnerScaleSet(_ context.Context, id int) error {
	f.calls = append(f.calls, "delete")
	for name, s := range f.sets {
		if s.ID == id {
			delete(f.sets, name)
			return nil
		}
	}
	return errors.New("no such scale set")
}

// UpdateRunnerScaleSet isn't in scaleSetClient; it is here to show what an
// update would do: accept the labels and keep the old ones.
func (f *fakeScaleSets) UpdateRunnerScaleSet(_ context.Context, id int, s *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.calls = append(f.calls, "update")
	for _, old := range f.sets {
		if old.ID == id {
			c := *old
			return &c, nil
		}
	}
	return nil, errors.New("no such scale set")
}

func labelsOf(names ...string) []scaleset.Label {
	out := make([]scaleset.Label, len(names))
	for i, n := range names {
		out[i] = scaleset.Label{Name: n, Type: "System"}
	}
	return out
}

// The scale set ends up with the config's labels in every case, GitHub
// having been asked only for what it honours: a set registered with other
// labels is deleted and created again, never updated, and a set that comes
// back without the labels asked for is an error.
func TestEnsureScaleSet(t *testing.T) {
	pool := Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small", "acme-default"}}
	recreate := []string{"get", "delete", "create", "getByID"}
	for _, c := range []struct {
		name      string
		existing  []scaleset.Label // nil: no scale set yet
		otherName string           // the set GitHub returns has another name
		otherGrp  bool             // ... or is in another runner group
		noGroup   bool             // ... or carries no runner group
		assigned  int
		busy      int  // runners GitHub counts as busy on the set
		running   int  // jobs GitHub counts as running on it
		nilStats  bool // GitHub gives no statistics
		nameOnly  bool
		calls     []string
		wantErr   string
		notKept   bool // the error is errLabelsNotKept
	}{
		{name: "absent: created", calls: []string{"get", "create", "getByID"}},
		{name: "same labels: left alone", existing: labelsOf("acme-default", "acme-small"), calls: []string{"get"}},
		{name: "same labels in other case: left alone", existing: labelsOf("ACME-default", "acme-Small"), calls: []string{"get"}},
		{name: "other labels: re-created", existing: labelsOf("acme-small-7c1e", "acme-small"), calls: recreate},
		{name: "other labels, jobs assigned: re-created, and said", existing: labelsOf("acme-tiny"), assigned: 2, calls: recreate},
		{name: "custom labels not kept on create: an error", nameOnly: true,
			calls: []string{"get", "create", "getByID"}, wantErr: "may not allow custom labels", notKept: true},
		{name: "custom labels not kept on re-create: an error", existing: labelsOf("acme-tiny"), nameOnly: true,
			calls: recreate, wantErr: "may not allow custom labels", notKept: true},
		{name: "another set by name: not deleted", existing: labelsOf("acme-tiny"), otherName: "acme-small",
			calls: []string{"get"}, wantErr: "not deleting it"},
		{name: "another group's set: not deleted", existing: labelsOf("acme-tiny"), otherGrp: true,
			calls: []string{"get"}, wantErr: "not deleting it"},
		{name: "no group in the response: taken as the one looked up", existing: labelsOf("acme-tiny"), noGroup: true,
			calls: recreate},
		{name: "busy runners: not deleted", existing: labelsOf("acme-tiny"), busy: 1,
			calls: []string{"get"}, wantErr: "has 1 busy runners and 0 running jobs"},
		{name: "running jobs: not deleted", existing: labelsOf("acme-tiny"), running: 2,
			calls: []string{"get"}, wantErr: "has 0 busy runners and 2 running jobs"},
		{name: "no statistics: re-created, with a warning", existing: labelsOf("acme-tiny"), nilStats: true, calls: recreate},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{}, nextID: 10, nameOnly: c.nameOnly}
			if c.existing != nil {
				name, group := pool.Name, 1
				if c.otherName != "" {
					name = c.otherName
				}
				if c.otherGrp {
					group = 2
				}
				if c.noGroup {
					group = 0
				}
				st := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: c.assigned, TotalBusyRunners: c.busy, TotalRunningJobs: c.running}
				if c.nilStats {
					st = nil
				}
				// Stored under the pool's name: what a lookup by it returns.
				f.sets[pool.Name] = &scaleset.RunnerScaleSet{ID: 7, Name: name, RunnerGroupID: group, Labels: c.existing, Statistics: st}
			}
			var logs bytes.Buffer
			got, err := ensureScaleSet(context.Background(), f, slog.New(slog.NewTextHandler(&logs, nil)), testGuard(t), 1, pool)
			if !slices.Equal(f.calls, c.calls) {
				t.Errorf("calls = %v, want %v", f.calls, c.calls)
			}
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) || errors.Is(err, errLabelsNotKept) != c.notKept {
					t.Fatalf("err = %v, want %q (labels not kept: %v)", err, c.wantErr, c.notKept)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := labelNames(f.sets[pool.Name].Labels)
			if c.existing == nil || slices.Contains(c.calls, "delete") {
				want = []string{"acme-default", "acme-small"}
			}
			if !sameLabels(got.Labels, labelsOf("acme-default", "acme-small")) || !slices.Equal(labelNames(f.sets[pool.Name].Labels), want) {
				t.Fatalf("returned %v, GitHub holds %v; want %v", labelNames(got.Labels), labelNames(f.sets[pool.Name].Labels), want)
			}
			recreated := strings.Contains(logs.String(), "Re-creating the scale set") && strings.Contains(logs.String(), `re-created with its new labels" name=acme-small-7c1e oldID=7 newID=11`)
			if recreated != slices.Contains(c.calls, "delete") {
				t.Errorf("recreation logged %v:\n%s", recreated, logs.String())
			}
			if said := strings.Contains(logs.String(), "assignedJobs=2"); said != (c.assigned > 0) {
				t.Errorf("assigned jobs logged %v:\n%s", said, logs.String())
			}
			if warned := strings.Contains(logs.String(), "level=WARN msg=\"GitHub gave no statistics"); warned != c.nilStats {
				t.Errorf("missing statistics warned %v:\n%s", warned, logs.String())
			}
		})
	}
}

// What an update does, which is why ensureScaleSet never relies on one: the
// labels stay as they were.
func TestScaleSetUpdateKeepsLabels(t *testing.T) {
	f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", Labels: labelsOf("old")},
	}}
	got, _ := f.UpdateRunnerScaleSet(context.Background(), 7, &scaleset.RunnerScaleSet{Name: "p", Labels: labelsOf("new")})
	if !slices.Equal(labelNames(got.Labels), []string{"old"}) {
		t.Fatalf("the fake should keep the old labels, as GitHub does; got %v", labelNames(got.Labels))
	}
}

// A failed delete stops the start, rather than carrying on with old labels.
func TestEnsureScaleSetDeleteFails(t *testing.T) {
	f := &deleteFails{&fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("old")},
	}}}
	pool := Pool{Name: "p", Labels: []string{"new"}}
	if _, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), testGuard(t), 1, pool); err == nil || !strings.Contains(err.Error(), "delete scale set") {
		t.Fatalf("err = %v", err)
	}
	if slices.Contains(f.calls, "create") {
		t.Fatal("created a scale set after its delete failed")
	}
}

// What check says of a pool's scale set, without changing anything.
func TestScaleSetState(t *testing.T) {
	pool := Pool{Name: "p", Labels: []string{"new"}}
	for _, c := range []struct {
		ss   *scaleset.RunnerScaleSet
		want string
	}{
		{nil, `state="will be created on first run" configLabels=[new]` + "\n"},
		{&scaleset.RunnerScaleSet{ID: 7, Labels: labelsOf("new")}, `state=exists id=7 labels=[new] statistics=none`},
		{&scaleset.RunnerScaleSet{ID: 7, Labels: labelsOf("old")},
			`state="labels differ: the set will be re-created at the next start" id=7 labels=[old] configLabels=[new] statistics=none`},
		// What the lookup said of the set's use, which decides whether a
		// re-create may delete it.
		{&scaleset.RunnerScaleSet{ID: 7, Labels: labelsOf("new"),
			Statistics: &scaleset.RunnerScaleSetStatistic{TotalBusyRunners: 1, TotalAssignedJobs: 2}},
			`state=exists id=7 labels=[new] busyRunners=1 runningJobs=0 assignedJobs=2`},
	} {
		var out bytes.Buffer
		slog.New(slog.NewTextHandler(&out, nil)).Info("Scale set", scaleSetState(c.ss, pool)...)
		if !strings.Contains(out.String(), c.want) {
			t.Errorf("got %s, want %s", strings.TrimSpace(out.String()), c.want)
		}
	}
}

type deleteFails struct{ *fakeScaleSets }

func (d *deleteFails) DeleteRunnerScaleSet(context.Context, int) error { return errors.New("refused") }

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
	// Demand never dropped, so nothing waits out takeBackGrace: the
	// over-assigned VM goes at once, the newest first.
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
	// Down to none: a drop, so the VM stays for takeBackGrace, then goes,
	// and the capacity is at once the one job in hand again.
	c.HandleDesiredRunnerCount(ctx, 0)
	if c.active() != 1 {
		t.Fatalf("active = %d within takeBackGrace of a drop, want 1", c.active())
	}
	clk.Advance(takeBackGrace)
	c.HandleDesiredRunnerCount(ctx, 0)
	if c.active() != 0 || out.last != 1 {
		t.Fatalf("active %d, capacity %d after takeBackGrace; want 0, 1", c.active(), out.last)
	}
	h.Release(blocker.lease)
}

// GitHub takes back a job whose runner hasn't come, then assigns it again
// about a second later, 5 and 10 minutes after first assigning it. The VM
// waiting for it keeps its place, so the hold still comes at hold_after from
// the first assignment, not from the last re-assignment.
func TestPoolTakeBackKeepsTheHold(t *testing.T) {
	clk := newFakeClock()
	logs := &syncBuffer{}
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.NewTextHandler(logs, nil)), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1}) // the host is full
	c, _, _ := testPool(t, h, Pool{Name: "small", OS: "linux", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1) // the job in hand
	h.mu.Lock()
	first := h.waiting[0]
	h.mu.Unlock()
	for range 2 {
		clk.Advance(5 * time.Minute)
		c.HandleDesiredRunnerCount(ctx, 0) // taken back
		clk.Advance(time.Second)
		c.HandleDesiredRunnerCount(ctx, 1) // assigned again
	}
	h.mu.Lock()
	waiting := append([]*hostRequest(nil), h.waiting...)
	h.mu.Unlock()
	if len(waiting) != 1 || waiting[0] != first {
		t.Fatalf("waiting = %v, want the first request kept", waiting)
	}
	if !strings.Contains(logs.String(), "Holding for acme/small since 2026-01-05T00:10:00Z") {
		t.Fatalf("the hold didn't come at hold_after from the first assignment:\n%s", logs.String())
	}
	// The second take-back came after the hold began, and didn't end it.
	if strings.Contains(logs.String(), "Hold released") {
		t.Fatalf("a take-back released the hold:\n%s", logs.String())
	}
}

// The same for a macOS pool whose VM waits for a macOS guest: kept through
// a take-back, it keeps its place ahead of a newer macOS request, and takes
// the first guest that frees.
func TestPoolTakeBackKeepsAMacOSPlace(t *testing.T) {
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 1 << 20, VCPUs: 1000, MacOSVMs: 1}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	running := h.Request("other", mac) // the one macOS guest is taken
	c, _, _ := testPool(t, h, Pool{Name: "mac", OS: "macos", CPU: 3, MemoryMB: 7168}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1) // the job in hand
	h.mu.Lock()
	first := h.waiting[0]
	h.mu.Unlock()
	clk.Advance(5 * time.Minute)
	c.HandleDesiredRunnerCount(ctx, 0) // taken back
	newer := h.Request("mac-other", mac)
	clk.Advance(time.Second)
	c.HandleDesiredRunnerCount(ctx, 1) // assigned again
	h.Release(lease(t, running))
	if !granted(first) || granted(newer) {
		t.Fatal("the kept macOS VM lost its place to a newer macOS request")
	}
}

// Each drop in demand gets its own grace. One job really goes a minute before
// another's take-back: the first job's VM goes, and the second's keeps its
// place and its hold.
func TestPoolTakeBackAfterAnotherDrop(t *testing.T) {
	clk := newFakeClock()
	logs := &syncBuffer{}
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.NewTextHandler(logs, nil)), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1}) // the host is full
	c, _, _ := testPool(t, h, Pool{Name: "small", OS: "linux", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	start := clk.Now()
	c.HandleDesiredRunnerCount(ctx, 1) // job A in hand
	h.mu.Lock()
	a := h.waiting[0]
	h.mu.Unlock()
	clk.Advance(time.Minute)
	c.spawn(c.demand(ctx)) // job B, over-assigned
	c.HandleDesiredRunnerCount(ctx, 2)
	clk.Advance(start.Add(8*time.Minute + 55*time.Second).Sub(clk.Now()))
	c.HandleDesiredRunnerCount(ctx, 1) // B really goes
	clk.Advance(50 * time.Second)
	c.HandleDesiredRunnerCount(ctx, 1) // an idle poll, inside B's grace
	clk.Advance(start.Add(10 * time.Minute).Sub(clk.Now()))
	c.HandleDesiredRunnerCount(ctx, 0) // A taken back, past B's grace
	clk.Advance(time.Second)
	c.HandleDesiredRunnerCount(ctx, 1) // A assigned again
	h.mu.Lock()
	waiting := append([]*hostRequest(nil), h.waiting...)
	h.mu.Unlock()
	if len(waiting) != 1 || waiting[0] != a {
		t.Fatalf("waiting = %v, want A's request alone", waiting)
	}
	if !strings.Contains(logs.String(), "Holding for acme/small since 2026-01-05T00:10:00Z") || strings.Contains(logs.String(), "Hold released") {
		t.Fatalf("A's hold didn't come at 10 minutes and last:\n%s", logs.String())
	}
}

// A job that really goes, taken back and not assigned again, lets its VM go
// once takeBackGrace has passed; a job that comes after starts afresh.
func TestPoolTakeBackPastGrace(t *testing.T) {
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1})
	c, _, _ := testPool(t, h, Pool{Name: "small", OS: "linux", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1)
	c.HandleDesiredRunnerCount(ctx, 0)
	clk.Advance(takeBackGrace - time.Second)
	c.HandleDesiredRunnerCount(ctx, 0)
	if c.active() != 1 {
		t.Fatalf("active = %d before takeBackGrace, want 1", c.active())
	}
	clk.Advance(time.Second)
	c.HandleDesiredRunnerCount(ctx, 0)
	h.mu.Lock()
	n := len(h.waiting)
	h.mu.Unlock()
	if c.active() != 0 || n != 0 {
		t.Fatalf("active %d, waiting %d after takeBackGrace; want 0, 0", c.active(), n)
	}
	clk.Advance(5 * time.Minute)
	c.HandleDesiredRunnerCount(ctx, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.waiting) != 1 || !h.waiting[0].since.Equal(clk.Now()) {
		t.Fatal("a job that comes later doesn't start a fresh wait")
	}
}

// A pool whose VM stops fitting an empty host, pulling its image again having
// grown its disk past the disk budget, lets its waiting VMs go at once: no
// job can come back for them.
func TestPoolThatStopsFittingKeepsNothing(t *testing.T) {
	const image = "ghcr.io/example/ubuntu:24.04"
	tart := fakeTart(t, listed(image, `"Disk":80,"Size":20`))
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32, DiskBytes: 300e9, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1, DiskBytes: 1}) // the host is full
	hostCfg := HostConfig{VMOverheadMB: 512, DiskBudgetGB: 300}
	c, _, _ := testPool(t, h, Pool{Name: "small", OS: "linux", Image: image, CPU: 2, MemoryMB: 4096}, hostCfg)
	c.tart = tart
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1)
	if c.active() != 1 {
		t.Fatalf("active = %d, want the job in hand", c.active())
	}
	list := filepath.Join(filepath.Dir(tart.Bin), "list.json")
	if err := os.WriteFile(list, []byte(listed(image, `"Disk":400,"Size":20`)), 0o644); err != nil { // pulled again, bigger
		t.Fatal(err)
	}
	c.HandleDesiredRunnerCount(ctx, 1)
	h.mu.Lock()
	waiting := len(h.waiting)
	h.mu.Unlock()
	if c.active() != 0 || waiting != 0 {
		t.Fatalf("active %d, waiting %d once the VM can't fit; want 0, 0 at once", c.active(), waiting)
	}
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
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 3 * 4608, VCPUs: 32, MacOSVMs: 2}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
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
	// Demand falls: surplus runners go, once it has lasted takeBackGrace.
	c.HandleDesiredRunnerCount(ctx, 1)
	if c.active() != 4 {
		t.Fatalf("active = %d within takeBackGrace, want all 4 kept", c.active())
	}
	clk.Advance(takeBackGrace)
	if got, _ := c.HandleDesiredRunnerCount(ctx, 1); got != 1 {
		t.Fatalf("desired %d, want 1", got)
	}
	waitActive(t, c, 1)
	c.HandleDesiredRunnerCount(ctx, 0)
	clk.Advance(takeBackGrace)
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

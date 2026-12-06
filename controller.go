package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// poolController keeps one scale set's runners matched to its job demand.
type poolController struct {
	deployment string
	pool       Pool
	prefix     string
	jobTimeout time.Duration
	logDir     string
	owner      string
	// key names the pool to the host: <deployment>/<pool>.
	key        string
	hostConfig HostConfig
	// imageBytes is the image's disk size last read, charged when Tart
	// can't tell it afresh.
	imageBytes atomic.Int64

	client   *scaleset.Client
	scaleSet *scaleset.RunnerScaleSet
	host     *Host
	tart     *Tart
	log      *slog.Logger
	// listenerLog is for the scaleset listener's per-poll chatter.
	listenerLog *slog.Logger

	// runnersCtx outlives listener reconnects; canceling it destroys VMs.
	runnersCtx context.Context
	// startVM, when set, replaces runVM, for tests.
	startVM func(ctx context.Context, r *runner)

	// The listener goroutine alone uses these: capacityOut is its current
	// listener, advertised what it last told GitHub, tooBig whether the
	// pool's VM last failed to fit an empty host, and desiredLately the
	// runner counts it wanted over the last takeBackGrace.
	capacityOut   capacitySetter
	advertised    int
	tooBig        bool
	desiredLately []desiredAt

	mu      sync.Mutex
	runners map[string]*runner
	wg      sync.WaitGroup
}

// takeBackGrace is how long a pool keeps runners it has more of than jobs
// before letting them go. It spans a job's take-back and re-assignment,
// which come about a second apart, and the next poll.
const takeBackGrace = time.Minute

// desiredAt is how many runners a pool wanted, and when.
type desiredAt struct {
	at time.Time
	n  int
}

// keepFor records desired and returns how many runners the pool keeps: the
// most it wanted at any moment of the last takeBackGrace, the count in force
// as that window began included. So each drop in demand, however others
// overlap it, waits a full takeBackGrace before its runners go.
func (c *poolController) keepFor(desired int) int {
	now := c.host.clock.Now()
	c.desiredLately = append(c.desiredLately, desiredAt{now, desired})
	start := 0
	for i, d := range c.desiredLately {
		if now.Sub(d.at) >= takeBackGrace {
			start = i // in force as the window began
		}
	}
	c.desiredLately = c.desiredLately[start:]
	keep := 0
	for _, d := range c.desiredLately {
		keep = max(keep, d.n)
	}
	return keep
}

// capacitySetter is the listener's SetMaxRunners: how many jobs GitHub may
// assign the scale set, sent with each long poll.
type capacitySetter interface{ SetMaxRunners(count int) }

var _ listener.Scaler = (*poolController)(nil)

// ensureScaleSet finds the pool's scale set or creates it. A set whose labels
// differ from the config's is deleted and created again, and the labels
// GitHub then holds are checked: a mismatch is an error. It never deletes a
// set in use, nor one guard holds back.
func ensureScaleSet(ctx context.Context, client scaleSetClient, log *slog.Logger, guard recreateGuard, groupID int, pool Pool) (*scaleset.RunnerScaleSet, error) {
	labels := scaleSetLabels(pool)
	want := &scaleset.RunnerScaleSet{
		Name:          pool.Name,
		RunnerGroupID: groupID,
		Labels:        labels,
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}

	existing, err := client.GetRunnerScaleSet(ctx, groupID, pool.Name)
	if err != nil {
		return nil, fmt.Errorf("look up scale set %q: %w", pool.Name, err)
	}
	if existing != nil && sameLabels(existing.Labels, labels) {
		return existing, nil
	}
	if existing != nil {
		// Deleting is only ever for the set asked for: this pool's name
		// in this deployment's runner group. The lookup is by group, so a
		// response without the group is taken as this one.
		if !strings.EqualFold(existing.Name, pool.Name) || (existing.RunnerGroupID != 0 && existing.RunnerGroupID != groupID) {
			return nil, fmt.Errorf("look up scale set %q in runner group %d: got %q in group %d; not deleting it",
				pool.Name, groupID, existing.Name, existing.RunnerGroupID)
		}
		// This Mac's own VMs are gone at its start, so runners or jobs
		// still on the set are another host's, or are finishing.
		if st := existing.Statistics; st == nil {
			log.Warn("GitHub gave no statistics for the scale set, so whether it is in use is unknown", slog.String("name", pool.Name))
		} else if st.TotalBusyRunners > 0 || st.TotalRunningJobs > 0 {
			return nil, fmt.Errorf("scale set %q has %d busy runners and %d running jobs; another host may serve this name, or they are still finishing. Not deleting it",
				pool.Name, st.TotalBusyRunners, st.TotalRunningJobs)
		}
		if err := guard.check(pool.Name, labelNames(labels)); err != nil {
			return nil, err
		}
		// GitHub accepts an update of a scale set's labels and keeps
		// the old ones, so the set is deleted and made again.
		attrs := []any{slog.String("name", pool.Name), slog.Int("id", existing.ID),
			slog.Any("labels", labelNames(existing.Labels)), slog.Any("configLabels", labelNames(labels))}
		if st := existing.Statistics; st != nil && st.TotalAssignedJobs > 0 {
			// What becomes of jobs assigned to a deleted set isn't
			// documented: say how many there are.
			attrs = append(attrs, slog.Int("assignedJobs", st.TotalAssignedJobs))
		}
		log.Warn("Re-creating the scale set to change its labels", attrs...)
		// Recorded first, so a start that fails anywhere after the
		// delete still holds the next one.
		if err := guard.recreating(pool.Name, existing.ID, labelNames(labels)); err != nil {
			return nil, fmt.Errorf("record the re-create of scale set %q before deleting it: %w; not deleting it", pool.Name, err)
		}
		if err := client.DeleteRunnerScaleSet(ctx, existing.ID); err != nil {
			return nil, fmt.Errorf("delete scale set %q to change its labels: %w", pool.Name, err)
		}
	}
	made, err := client.CreateRunnerScaleSet(ctx, want)
	if err != nil {
		return nil, fmt.Errorf("create scale set %q: %w", pool.Name, err)
	}
	// What GitHub holds for the set just made, read back: a server without
	// custom labels keeps only the name.
	created, err := client.GetRunnerScaleSetByID(ctx, made.ID)
	if err != nil {
		return nil, fmt.Errorf("look up scale set %q (id %d) after creating it: %w", pool.Name, made.ID, err)
	}
	if created == nil {
		return nil, fmt.Errorf("scale set %q (id %d) not found after creating it", pool.Name, made.ID)
	}
	if !sameLabels(created.Labels, labels) {
		if err := guard.block(pool.Name, created.ID, labelNames(labels)); err != nil {
			log.Error("Can't record that the scale set's labels weren't kept", slog.String("name", pool.Name), slog.Any("error", err))
		}
		return nil, fmt.Errorf("%w: scale set %q holds labels %v after creating it with %v; the server may not allow custom labels",
			errLabelsNotKept, pool.Name, labelNames(created.Labels), labelNames(labels))
	}
	if existing != nil {
		if err := guard.recreated(pool.Name, created.ID, labelNames(labels)); err != nil {
			log.Error("Can't record the scale set's re-creation", slog.String("name", pool.Name), slog.Any("error", err))
		}
		log.Info("Scale set re-created with its new labels", slog.String("name", pool.Name),
			slog.Int("oldID", existing.ID), slog.Int("newID", created.ID), slog.Any("labels", labelNames(created.Labels)))
	}
	return created, nil
}

// errLabelsNotKept means GitHub doesn't hold a scale set's labels as created.
// Starting again would delete and create the set again with the same result,
// so the controller exits with exitLabelsNotKept. launchd restarts it all the
// same, so the re-create guard, not the supervisor, is what stops a loop.
var errLabelsNotKept = errors.New("labels not kept")

const exitLabelsNotKept = 3

// scaleSetClient is the part of GitHub's scale set API ensureScaleSet uses.
type scaleSetClient interface {
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, runnerScaleSetName string) (*scaleset.RunnerScaleSet, error)
	GetRunnerScaleSetByID(ctx context.Context, runnerScaleSetID int) (*scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, runnerScaleSet *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	DeleteRunnerScaleSet(ctx context.Context, runnerScaleSetID int) error
}

// scaleSetLabels are the labels the pool's scale set registers, which
// workflows name in runs-on: its labels when it has any, and otherwise its
// name alone.
func scaleSetLabels(pool Pool) []scaleset.Label {
	if len(pool.Labels) == 0 {
		return []scaleset.Label{{Name: pool.Name}}
	}
	labels := make([]scaleset.Label, len(pool.Labels))
	for i, l := range pool.Labels {
		labels[i] = scaleset.Label{Name: l}
	}
	return labels
}

// labelNames lists a scale set's labels by name, sorted.
func labelNames(ls []scaleset.Label) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Name
	}
	slices.Sort(out)
	return out
}

// sameLabels compares label names ignoring case, as runs-on matches them, so
// a server that changes a label's case doesn't make its set look changed.
func sameLabels(a, b []scaleset.Label) bool {
	return sameLabelNames(labelNames(a), labelNames(b))
}

// listen polls the scale set's message queue until ctx is done, opening a
// new session whenever the old one breaks (network loss, sleep, restarts).
func (c *poolController) listen(ctx context.Context) {
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := c.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 2*time.Minute {
			backoff = 5 * time.Second
		}
		c.log.Warn("Listener stopped; reconnecting", slog.Any("error", err), slog.Duration("in", backoff))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (c *poolController) listenOnce(ctx context.Context) error {
	// A session left by a crashed run blocks new ones until GitHub expires
	// it, so creation errors are retried by the caller's backoff.
	session, err := c.client.MessageSessionClient(ctx, c.scaleSet.ID, c.owner)
	if err != nil {
		return fmt.Errorf("create message session: %w", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = session.Close(cctx)
	}()

	l, err := listener.New(session, listener.Config{
		ScaleSetID: c.scaleSet.ID,
		MaxRunners: c.capacity(c.demand(ctx)),
		Logger:     c.listenerLog.With(slog.String("pool", c.pool.Name)),
	})
	if err != nil {
		return err
	}
	c.capacityOut = l
	c.log.Info("Listening for jobs", slog.Int("scaleSetID", c.scaleSet.ID))
	return l.Run(ctx, c)
}

// The listener acquires jobs and calls these handlers one at a time, ending
// each batch (and each idle long poll) with HandleDesiredRunnerCount.

func (c *poolController) HandleJobStarted(ctx context.Context, j *scaleset.JobStarted) error {
	c.log.Info("Job started", slog.String("runner", j.RunnerName),
		slog.String("repo", j.OwnerName+"/"+j.RepositoryName), slog.String("job", j.JobDisplayName))
	if r := c.lookup(j.RunnerName); r != nil {
		r.setState(stateBusy)
	}
	return nil
}

func (c *poolController) HandleJobCompleted(ctx context.Context, j *scaleset.JobCompleted) error {
	c.log.Info("Job finished", slog.String("runner", j.RunnerName), slog.String("result", j.Result))
	if r := c.lookup(j.RunnerName); r != nil {
		// Stop counting it now, not once its VM is gone, so the next
		// reconcile doesn't see a phantom surplus.
		r.setState(stateDone)
		r.markCompleted()
	}
	return nil
}

// HandleDesiredRunnerCount runs before every long poll, which sends GitHub
// the capacity it leaves behind.
func (c *poolController) HandleDesiredRunnerCount(ctx context.Context, assigned int) (int, error) {
	need := c.demand(ctx)
	desired := min(c.capacity(need), c.pool.MinIdle+assigned)
	c.reconcile(ctx, desired, need)
	c.advertise(c.capacity(need), need)
	return desired, nil
}

// demand is what one of the pool's VMs takes from the host now. With a disk
// budget, the image's size is read afresh each time, since pulling an image
// again can change its disk.
func (c *poolController) demand(ctx context.Context) Demand {
	if c.hostConfig.DiskBudgetGB > 0 {
		if size, _, err := c.tart.ImageSize(ctx, c.pool.Image); err != nil {
			c.log.Warn("Can't tell the image's disk size; charging the size read before", slog.Any("error", err))
		} else {
			c.imageBytes.Store(size)
		}
	}
	return c.hostConfig.Demand(c.pool, c.imageBytes.Load())
}

// capacity is how many jobs the pool takes from GitHub: one for each of its
// runners, plus what the host adds (Host.Extra), within max_runners. A pool
// whose VM can't fit even an empty host takes none, so its jobs stay in
// GitHub's queue for other hosts.
func (c *poolController) capacity(need Demand) int {
	if !c.host.FitsEmpty(need) {
		return 0
	}
	n := c.active() + c.host.Extra(c.key, need)
	if c.pool.MaxRunners > 0 {
		n = min(n, c.pool.MaxRunners)
	}
	return n
}

// advertise sets the capacity the next long poll sends.
func (c *poolController) advertise(capacity int, need Demand) {
	if c.capacityOut != nil {
		c.capacityOut.SetMaxRunners(capacity)
	}
	if capacity != c.advertised {
		c.log.Debug("Capacity", slog.Int("jobs", capacity))
		c.advertised = capacity
	}
	if tooBig := !c.host.FitsEmpty(need); tooBig != c.tooBig {
		c.tooBig = tooBig
		if tooBig {
			c.log.Error("The pool's VM can't fit even an empty host, so it takes no jobs", slog.String("vm", need.String()))
		} else {
			c.log.Info("The pool's VM fits the host again")
		}
	}
}

// active counts the pool's runners: waiting for room, booting, idle or busy.
func (c *poolController) active() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.runners {
		if r.getState() != stateDone {
			n++
		}
	}
	return n
}

// reconcile starts runners up to desired at once, and retires runners only
// down to what keepFor says: after a drop in demand, they stay for
// takeBackGrace in case it was a take-back. A pool whose VM no longer fits an
// empty host retires them down to desired at once.
func (c *poolController) reconcile(ctx context.Context, desired int, need Demand) {
	c.mu.Lock()
	var pending, idle []*runner
	active := 0
	for _, r := range c.runners {
		switch r.getState() {
		case statePending:
			pending = append(pending, r)
		case stateIdle:
			idle = append(idle, r)
		case stateDone:
			continue
		}
		active++
	}
	c.mu.Unlock()

	// GitHub takes back a job whose runner hasn't come yet and assigns it
	// again about a second later. Runners kept through that keep their
	// VMs' places in the host's queue, with the time they have waited and
	// any hold they have, instead of starting over. A pool whose VM no
	// longer fits an empty host has nothing to keep them for.
	keep := c.keepFor(desired)
	if !c.host.FitsEmpty(need) {
		keep = desired
	}
	switch {
	case desired > active:
		c.log.Info("Scaling up", slog.Int("active", active), slog.Int("desired", desired))
		for range desired - active {
			c.spawn(need)
		}
	case keep < active:
		surplus := active - keep
		// Runners that haven't registered yet can go without asking GitHub.
		// The newest go first: the oldest may be holding the host, and
		// its time waited would go with it.
		slices.SortFunc(pending, func(a, b *runner) int { return b.request.since.Compare(a.request.since) })
		for _, r := range pending {
			if surplus == 0 {
				return
			}
			r.mu.Lock()
			registered := r.runnerID != 0
			r.mu.Unlock()
			if registered {
				idle = append(idle, r)
				continue
			}
			c.log.Info("Scaling down", slog.String("runner", r.name), slog.String("state", "pending"))
			r.setState(stateDone)
			r.cancel()
			c.host.Withdraw(r.request)
			surplus--
		}
		// GitHub refuses to remove a runner it has just handed a job, which
		// is exactly the guard needed here.
		for _, r := range idle {
			if surplus == 0 {
				return
			}
			r.mu.Lock()
			id := r.runnerID
			r.mu.Unlock()
			if err := c.client.RemoveRunner(ctx, int64(id)); err != nil {
				c.log.Debug("Runner not removable; keeping it", slog.String("runner", r.name), slog.Any("error", err))
				continue
			}
			c.log.Info("Scaling down", slog.String("runner", r.name), slog.String("state", "idle"))
			r.setState(stateDone)
			r.cancel()
			surplus--
		}
	}
}

// spawn starts a runner. Its VM is queued on the host before spawn returns,
// so the capacity worked out next counts it.
func (c *poolController) spawn(need Demand) {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := runnerName(c.pool.Name, hex.EncodeToString(suffix))

	ctx, cancel := context.WithCancel(c.runnersCtx)
	r := &runner{
		name:      name,
		vm:        vmName(c.prefix, c.deployment, name),
		cancel:    cancel,
		finished:  make(chan struct{}),
		completed: make(chan struct{}),
		request:   c.host.Request(c.key, need),
	}
	c.mu.Lock()
	c.runners[name] = r
	c.mu.Unlock()

	run := c.runVM
	if c.startVM != nil {
		run = c.startVM
	}
	c.wg.Go(func() {
		defer cancel()
		run(ctx, r)
	})
}

func (c *poolController) lookup(name string) *runner {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.runners[name]
}

func (c *poolController) forget(r *runner) {
	c.mu.Lock()
	delete(c.runners, r.name)
	c.mu.Unlock()
}

// drain stops runners that aren't working on a job right away, gives busy
// ones up to timeout to finish, then destroys whatever is left.
func (c *poolController) drain(timeout time.Duration) {
	c.mu.Lock()
	runners := make([]*runner, 0, len(c.runners))
	for _, r := range c.runners {
		runners = append(runners, r)
	}
	c.mu.Unlock()

	deadline := time.After(timeout)
	for _, r := range runners {
		if r.getState() != stateBusy {
			r.cancel()
		}
	}
	for _, r := range runners {
		select {
		case <-r.finished:
		case <-deadline:
			c.log.Warn("Drain timeout reached; destroying busy runners")
			for _, r := range runners {
				r.cancel()
			}
			c.wg.Wait()
			return
		}
	}
	c.wg.Wait()
}

// maxRunnerName is the longest runner name GitHub is taken to accept. It is
// presumed, not documented: GitHub documents 64 characters for its hosted
// runners' names.
const maxRunnerName = 64

// runnerName is a runner's name on GitHub: <pool>-<random>, the random part
// 8 hex digits.
func runnerName(pool, suffix string) string {
	return pool + "-" + suffix
}

// runnerNameLen is how long the names of a pool's runners are.
func runnerNameLen(pool string) int {
	return len(runnerName(pool, "01234567"))
}

// vmName is the Tart VM's and its log's name: <prefix>-<deployment>-<runner>.
// Deployment names have no dashes, so the deployment, and the runner's name,
// can be read back from a leftover VM's name.
func vmName(prefix, deployment, runner string) string {
	return fmt.Sprintf("%s-%s-%s", prefix, deployment, runner)
}

// vmDeployment returns the deployment a VM name belongs to and the runner name
// in it, and whether the name has this controller's prefix at all.
func vmDeployment(prefix, name string) (deployment, runner string, ours bool) {
	rest, ok := strings.CutPrefix(name, prefix+"-")
	if !ok {
		return "", "", false
	}
	deployment, runner, _ = strings.Cut(rest, "-")
	return deployment, runner, true
}

// leftoverRunnerNames are the names a leftover VM's runner may be registered
// under: its own, and the whole VM name, which earlier versions registered.
func leftoverRunnerNames(prefix, vm string) []string {
	if _, runner, ours := vmDeployment(prefix, vm); ours && runner != "" {
		return []string{runner, vm}
	}
	return []string{vm}
}

// cleanupLeftovers deletes VMs left behind by a previous run (a crash, a
// power loss) along with their runner registrations. Every VM with this
// controller's prefix is deleted, including ones from deployments that have
// since been removed; their registrations are left for GitHub to expire.
func cleanupLeftovers(ctx context.Context, log *slog.Logger, tart *Tart, clients map[string]*scaleset.Client, prefix string) error {
	vms, err := tart.List(ctx, "local")
	if err != nil {
		return err
	}
	for _, vm := range vms {
		deployment, _, ours := vmDeployment(prefix, vm.Name)
		if !ours {
			continue
		}
		log.Info("Removing leftover VM", slog.String("vm", vm.Name))
		_ = tart.Stop(ctx, vm.Name)
		if err := tart.Delete(ctx, vm.Name); err != nil {
			log.Error("Failed to delete leftover VM", slog.String("vm", vm.Name), slog.Any("error", err))
		}
		client := clients[deployment]
		if client == nil {
			continue
		}
		for _, runner := range leftoverRunnerNames(prefix, vm.Name) {
			ref, err := client.GetRunnerByName(ctx, runner)
			if err != nil {
				if !isNotFound(err) {
					log.Warn("Failed to look up leftover runner", slog.String("runner", runner), slog.Any("error", err))
				}
				continue
			}
			if ref == nil {
				continue
			}
			if err := client.RemoveRunner(ctx, int64(ref.ID)); err != nil {
				log.Warn("Failed to remove leftover runner", slog.String("runner", runner), slog.Any("error", err))
			}
			break
		}
	}
	return nil
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "ephemeral-runners"
	}
	return h
}

// isNotFound reports whether a scaleset API error means the runner is
// already gone. Some 404s come back without a typed exception body.
func isNotFound(err error) bool {
	return errors.Is(err, scaleset.RunnerNotFoundError) || strings.Contains(err.Error(), `status="404`)
}

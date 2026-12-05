package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"
)

// maxSlots bounds concurrent VMs; each slot owns one fixed MAC address.
const maxSlots = 250

// Host hands out this Mac's capacity to VMs from every pool: shared memory
// and vCPU budgets, a disk budget when one is set, the macOS guest cap, and
// network slots.
//
// Admission is greedy: waiting requests are granted oldest first among those
// that fit, so a small VM starts while a bigger one waits for room. A request
// that has waited hold_after without fitting holds the host: nothing else
// starts until it does, so a big VM isn't starved by a stream of small ones.
// One request holds at a time, the oldest overdue one when the hold
// starts, until it starts or is given up. A macOS request that waits for a
// macOS slot holds no one: other macOS requests can't start without a slot
// either, and Linux guests don't use one. Once a slot is free, it holds as
// any other request does.
type Host struct {
	mu        sync.Mutex
	clock     clock
	log       *slog.Logger
	total     Demand
	free      Demand
	slots     [maxSlots]bool
	holdAfter time.Duration
	waiting   []*hostRequest
	// hold is the request holding the host, if any, since holdStart.
	hold      *hostRequest
	holdStart time.Time
	stopTimer func() bool
}

// Demand is what one VM takes from the host's budgets, or, as a host's
// total, the budgets themselves.
type Demand struct {
	// MemoryMB is the pool's memory_mb plus vm_overhead_mb.
	MemoryMB int
	CPU      int
	// DiskBytes is the most the VM's disk can grow to. A host's total of 0
	// means disk isn't counted.
	DiskBytes int64
	// MacOS is 1 for a macOS guest, which takes one of the max_macos_vms.
	MacOS int
	// Slots is the network slots: one per VM.
	Slots int
}

func (d Demand) String() string {
	s := fmt.Sprintf("%d MB, %d vCPU", d.MemoryMB, d.CPU)
	if d.DiskBytes > 0 {
		s += fmt.Sprintf(", %d GB disk", (d.DiskBytes+999_999_999)/1_000_000_000)
	}
	if d.MacOS > 0 {
		s += fmt.Sprintf(", %d macOS", d.MacOS)
	}
	return s
}

// count is how many VMs of size need fit in d, a host's free capacity or
// its budgets. countDisk says whether the host counts disk.
func (d Demand) count(need Demand, countDisk bool) int {
	n := math.MaxInt
	if need.MemoryMB > 0 {
		n = min(n, d.MemoryMB/need.MemoryMB)
	}
	if need.CPU > 0 {
		n = min(n, d.CPU/need.CPU)
	}
	if countDisk && need.DiskBytes > 0 {
		n = min(n, int(d.DiskBytes/need.DiskBytes))
	}
	if need.MacOS > 0 {
		n = min(n, d.MacOS/need.MacOS)
	}
	if need.Slots > 0 {
		n = min(n, d.Slots/need.Slots)
	}
	return max(n, 0)
}

// exceeds reports whether d is more than total on any budget the host
// counts.
func (d Demand) exceeds(total Demand, countDisk bool) bool {
	return d.MemoryMB > total.MemoryMB || d.CPU > total.CPU || (countDisk && d.DiskBytes > total.DiskBytes) ||
		d.MacOS > total.MacOS || d.Slots > total.Slots
}

// errNeverFits means a VM can't fit even an empty host, so waiting would
// never end.
var errNeverFits = errors.New("one VM can't fit even an empty host")

type hostRequest struct {
	pool  string
	need  Demand
	since time.Time
	// done is closed once the request is granted (lease) or declined (err).
	done  chan struct{}
	lease *Lease
	err   error
}

// Lease is capacity held by one VM. Release returns it.
type Lease struct {
	Slot int
	need Demand
}

// NewHost makes a host with these budgets. A request that has waited
// holdAfter without fitting holds the host; 0 never holds.
func NewHost(budget HostBudget, holdAfter time.Duration, log *slog.Logger) *Host {
	return newHost(budget, holdAfter, log, realClock{})
}

func newHost(budget HostBudget, holdAfter time.Duration, log *slog.Logger, c clock) *Host {
	return &Host{clock: c, log: log, total: budget.total(), free: budget.total(), holdAfter: holdAfter}
}

// countsDisk reports whether the host has a disk budget.
func (h *Host) countsDisk() bool { return h.total.DiskBytes > 0 }

// asVM is need as the host charges it: one network slot, and disk only with
// a disk budget.
func (h *Host) asVM(need Demand) Demand {
	need.Slots = 1
	if !h.countsDisk() {
		need.DiskBytes = 0
	}
	return need
}

// FitsEmpty reports whether one VM of size need fits the host when nothing
// else runs.
func (h *Host) FitsEmpty(need Demand) bool {
	return h.total.count(h.asVM(need), h.countsDisk()) >= 1
}

// Request queues a VM for pool and returns at once; Wait collects the grant.
// A VM that can't fit even an empty host is declined straight away, so it
// never holds the host.
func (h *Host) Request(pool string, need Demand) *hostRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	need = h.asVM(need)
	r := &hostRequest{pool: pool, need: need, since: h.clock.Now(), done: make(chan struct{})}
	if !h.FitsEmpty(need) {
		r.err = fmt.Errorf("%s: %w (%s, against budgets of %s)", pool, errNeverFits, need, h.total)
		close(r.done)
		h.log.Error("Declined a VM that can't fit even an empty host", slog.String("pool", pool),
			slog.String("vm", need.String()), slog.String("budget", h.total.String()))
		return r
	}
	h.waiting = append(h.waiting, r)
	h.admitLocked()
	return r
}

// Wait blocks until r is granted or declined, or ctx is done. A request
// given up on leaves the queue, and ends its hold if it held the host.
func (h *Host) Wait(ctx context.Context, r *hostRequest) (*Lease, error) {
	select {
	case <-r.done:
		return r.lease, r.err
	case <-ctx.Done():
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case r.lease != nil:
		// Granted as ctx ended: nobody will use it.
		h.returnLocked(r.lease)
		r.lease = nil
	case r.err != nil:
		return nil, r.err
	default:
		h.waiting = slices.DeleteFunc(h.waiting, func(w *hostRequest) bool { return w == r })
	}
	h.admitLocked()
	return nil, ctx.Err()
}

// Withdraw takes r out of the queue at once if it is still waiting, so the
// capacity worked out next doesn't count it. Its Wait returns
// context.Canceled. A granted request is left to its Wait's caller.
func (h *Host) Withdraw(r *hostRequest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-r.done:
		return // granted or declined
	default:
	}
	h.waiting = slices.DeleteFunc(h.waiting, func(w *hostRequest) bool { return w == r })
	r.err = context.Canceled
	close(r.done)
	h.admitLocked()
}

// Acquire requests a VM and waits for it.
func (h *Host) Acquire(ctx context.Context, pool string, need Demand) (*Lease, error) {
	return h.Wait(ctx, h.Request(pool, need))
}

func (h *Host) Release(l *Lease) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.returnLocked(l)
	h.admitLocked()
}

// returnLocked gives a lease's capacity and network slot back. Callers hold
// h.mu.
func (h *Host) returnLocked(l *Lease) {
	h.free = h.free.plus(l.need)
	h.slots[l.Slot] = false
}

// Extra is how many more jobs pool should take from GitHub than it runs or
// waits to start: the VMs of size need the host would start now, or the
// pool's next job, held in hand, when none would. Nothing starts for a pool
// while another pool's request holds the host. For a macOS pool, what would
// start is at most the free macOS slots.
func (h *Host) Extra(pool string, need Demand) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	startable := 0
	if h.hold == nil || h.hold.pool == pool {
		startable = h.free.count(h.asVM(need), h.countsDisk())
	}
	waiting := 0
	for _, r := range h.waiting {
		if r.pool == pool {
			waiting++
		}
	}
	return inHandExtra(startable, waiting)
}

// inHandExtra is a pool's capacity beyond the VMs it runs or waits for:
// what would start now, or else one job held in hand while the pool has
// nothing waiting. That job is how the host times the hold for a pool that
// doesn't fit; GitHub keeps every other job in its queue, for any host.
func inHandExtra(startable, waiting int) int {
	if startable > 0 {
		return startable
	}
	if waiting == 0 {
		return 1
	}
	return 0
}

// admitLocked grants every waiting request it can, oldest first, unless the
// oldest overdue request doesn't fit: that one holds the host. Callers hold
// h.mu.
func (h *Host) admitLocked() {
	now := h.clock.Now()
	for {
		grant, hold := h.nextLocked(now)
		if grant == nil {
			h.setHoldLocked(hold, now)
			break
		}
		slot := slices.Index(h.slots[:], false)
		h.slots[slot] = true
		h.free = h.free.minus(grant.need)
		grant.lease = &Lease{Slot: slot, need: grant.need}
		h.waiting = slices.DeleteFunc(h.waiting, func(w *hostRequest) bool { return w == grant })
		close(grant.done)
	}
	h.armTimerLocked(now)
}

// nextLocked returns the request to grant next, if any, or else the one
// holding the host, if any. A hold stays with its request until it starts
// or is given up, and nothing else starts meanwhile, older requests
// included: an older request waiting for a macOS guest holds no one, so it
// mustn't take the room a hold is gathering.
func (h *Host) nextLocked(now time.Time) (grant, hold *hostRequest) {
	if h.hold != nil && slices.Contains(h.waiting, h.hold) {
		if h.free.count(h.hold.need, h.countsDisk()) >= 1 {
			return h.hold, nil
		}
		return nil, h.hold
	}
	for _, r := range h.waiting {
		fits := h.free.count(r.need, h.countsDisk()) >= 1
		if h.overdue(r, now) {
			if fits {
				return r, nil
			}
			if h.waitsForMacOSSlotLocked(r) {
				continue
			}
			return nil, r
		}
		if fits {
			return r, nil
		}
	}
	return nil, nil
}

// overdue reports whether r has waited hold_after.
func (h *Host) overdue(r *hostRequest, now time.Time) bool {
	return h.holdAfter > 0 && now.Sub(r.since) >= h.holdAfter
}

// waitsForMacOSSlotLocked reports whether r is a macOS request with no
// macOS slot free. Holding the host wouldn't free one sooner, so it holds
// no one. Callers hold h.mu.
func (h *Host) waitsForMacOSSlotLocked(r *hostRequest) bool {
	return r.need.MacOS > 0 && h.free.MacOS < r.need.MacOS
}

func (h *Host) setHoldLocked(hold *hostRequest, now time.Time) {
	if hold == h.hold {
		return
	}
	if h.hold != nil {
		d := now.Sub(h.holdStart)
		// started is false when the held VM was given up instead.
		h.log.Info(fmt.Sprintf("Hold released after %s", d.Round(time.Second)), slog.String("pool", h.hold.pool),
			slog.Bool("started", h.hold.lease != nil))
	}
	h.hold = hold
	if hold != nil {
		h.holdStart = now
		h.log.Info(fmt.Sprintf("Holding for %s since %s", hold.pool, now.UTC().Format(time.RFC3339)),
			slog.String("pool", hold.pool), slog.String("vm", hold.need.String()),
			slog.Duration("waited", now.Sub(hold.since).Round(time.Second)))
	}
}

// armTimerLocked wakes admission when the next waiting request reaches
// hold_after. While a request holds, releases and cancellations drive it,
// as they do for an overdue macOS request waiting for a macOS slot.
func (h *Host) armTimerLocked(now time.Time) {
	if h.stopTimer != nil {
		h.stopTimer()
		h.stopTimer = nil
	}
	if h.holdAfter <= 0 || h.hold != nil {
		return
	}
	var next time.Time
	for _, r := range h.waiting {
		if !h.overdue(r, now) && (next.IsZero() || r.since.Before(next)) {
			next = r.since
		}
	}
	if next.IsZero() {
		return
	}
	h.stopTimer = h.clock.AfterFunc(next.Add(h.holdAfter).Sub(now), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.admitLocked()
	})
}

func (d Demand) plus(o Demand) Demand {
	return Demand{MemoryMB: d.MemoryMB + o.MemoryMB, CPU: d.CPU + o.CPU, DiskBytes: d.DiskBytes + o.DiskBytes,
		MacOS: d.MacOS + o.MacOS, Slots: d.Slots + o.Slots}
}

func (d Demand) minus(o Demand) Demand {
	return Demand{MemoryMB: d.MemoryMB - o.MemoryMB, CPU: d.CPU - o.CPU, DiskBytes: d.DiskBytes - o.DiskBytes,
		MacOS: d.MacOS - o.MacOS, Slots: d.Slots - o.Slots}
}

// clock is time as the host sees it, so tests can move it.
type clock interface {
	Now() time.Time
	// AfterFunc calls f in its own goroutine after d; stop cancels it.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }

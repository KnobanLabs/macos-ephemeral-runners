package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
)

type runnerState int

const (
	statePending runnerState = iota // waiting for capacity, booting, registering
	stateIdle                       // registered and listening for a job
	stateBusy                       // running a job
	stateDone                       // tearing down; no longer counted
)

func (s runnerState) String() string {
	return [...]string{"pending", "idle", "busy", "done"}[s]
}

// runner is one VM serving exactly one job.
type runner struct {
	// name is the runner's name on GitHub, vm its Tart VM's and log's.
	name     string
	vm       string
	cancel   context.CancelFunc
	finished chan struct{} // closed once the VM is gone
	// request is the VM's place in the host's queue.
	request *hostRequest

	mu        sync.Mutex
	state     runnerState
	runnerID  int
	busySince time.Time
	completed chan struct{} // closed when GitHub reports the job finished
	closeOnce sync.Once
}

func (r *runner) getState() runnerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func (r *runner) setState(s runnerState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == stateDone {
		return
	}
	r.state = s
	if s == stateBusy {
		r.busySince = time.Now()
	}
}

func (r *runner) markCompleted() { r.closeOnce.Do(func() { close(r.completed) }) }

const (
	guestAgentTimeout = 3 * time.Minute
	listenTimeout     = 5 * time.Minute
	pollInterval      = 2 * time.Second
	timeoutInterval   = 30 * time.Second
	failureBackoff    = 15 * time.Second
	cleanupTimeout    = 2 * time.Minute
)

// guestLauncher runs inside the VM via `tart exec`, with the runner's JIT
// config on stdin, and stays in the foreground: the exec session lasts
// exactly as long as the runner, which exits after its single job. The
// guest agent kills anything left behind when the session ends, so the
// runner can't be detached anyway.
//
// $1 is the runner directory and $2 the user to run as. The JIT config is a
// registration credential, so it arrives on stdin rather than in argv.
//
// Jobs get git that never prompts, as on GitHub-hosted runners. The images
// configure Git Credential Manager, which otherwise waits forever for a
// sign-in nobody can give, and a job that runs git without credentials
// hangs until its timeout. sudo resets the environment, so on that path the
// variables go through env.
const guestLauncher = `set -eu
IFS= read -r JIT
cd "$1"
if [ "$(id -u)" -eq 0 ] && [ "$2" != root ]; then
  exec sudo -u "$2" -H env GCM_INTERACTIVE=never GIT_TERMINAL_PROMPT=0 ACTIONS_RUNNER_INPUT_JITCONFIG="$JIT" ./run.sh < /dev/null
fi
GCM_INTERACTIVE=never GIT_TERMINAL_PROMPT=0 ACTIONS_RUNNER_INPUT_JITCONFIG="$JIT" exec ./run.sh < /dev/null
`

// guestSetDNSMacOS points every network service in a macOS guest at the DNS
// servers given as its arguments. On Softnet, isolated VMs can't reach the
// gateway DHCP names as their DNS server, so without this nothing resolves.
const guestSetDNSMacOS = `set -eu
/usr/sbin/networksetup -listallnetworkservices | tail -n +2 | sed "s/^\*//" | while IFS= read -r s; do
  /usr/bin/sudo -n /usr/sbin/networksetup -setdnsservers "$s" "$@"
done
`

// guestSetDNSLinux does the same in a Linux guest, through systemd-resolved.
// The routing domain "~." sends every lookup through resolved's stub to these
// servers alone, even after a lease renewal names the gateway again. Programs
// that read /run/systemd/resolve/resolv.conf, as Docker does, get these
// servers listed first.
const guestSetDNSLinux = `set -eu
d=/etc/systemd/resolved.conf.d
/usr/bin/sudo -n mkdir -p "$d"
printf '[Resolve]\nDNS=%s\nDomains=~.\n' "$*" | /usr/bin/sudo -n tee "$d/ephemeral-runners-dns.conf" >/dev/null
/usr/bin/sudo -n systemctl restart systemd-resolved
`

// guestSetDNS is the script that points the pool's guests at its DNS servers.
func (p Pool) guestSetDNS() string {
	if p.isMacOS() {
		return guestSetDNSMacOS
	}
	return guestSetDNSLinux
}

// guestReserveMacOS leaves $1 GB (10^9 bytes) free on a macOS guest's data
// volume, where jobs run, as on GitHub's standard hosted runners. Tart can't
// shrink a disk, so an APFS volume in the same container reserves the space
// above that instead: a reserve takes its size from every other volume in
// the container, and writes nothing. The volume is never mounted, so jobs
// can't store files in it.
const guestReserveMacOS = `set -eu
target=$(($1 * 1000000000))
avail() { echo $(($(df -kP /System/Volumes/Data | awk 'NR == 2 { print $4 }') * 1024)); }
free=$(avail)
if [ "$free" -lt "$target" ]; then
  echo "EPH-RESERVE short=$((target - free))"
  exit 0
fi
reserve=$((free - target))
if [ "$reserve" -gt 0 ]; then
  container=$(/usr/sbin/diskutil info -plist /System/Volumes/Data | /usr/bin/plutil -extract APFSContainerReference raw -o - -)
  /usr/bin/sudo -n /usr/sbin/diskutil apfs addVolume "$container" APFS EphReserve -reserve "$reserve" -nomount >/dev/null
fi
echo "EPH-RESERVE free=$(avail) reserved=$reserve"
`

// guestReserveLinux gives a Linux guest a $2 MiB swap file, as GitHub's
// Ubuntu runners have, and then leaves $1 GB (10^9 bytes) free on its root
// filesystem, where jobs run. The space above that goes into a file that
// fallocate marks allocated without writing it, made immutable so a job
// can't delete it by accident. Either step is skipped when its value is 0.
// A guest whose image already turns swap on keeps that swap, and a swap
// file that can't be made is left out; either is logged.
const guestReserveLinux = `set -eu
target=$(($1 * 1000000000))
if [ "$2" -gt 0 ]; then
  if [ -n "$(/usr/sbin/swapon --noheadings --show=NAME)" ]; then
    echo "EPH-RESERVE swap kept"
  elif ! { /usr/bin/sudo -n fallocate -l "${2}MiB" /swapfile &&
    /usr/bin/sudo -n chmod 0600 /swapfile &&
    /usr/bin/sudo -n mkswap /swapfile >/dev/null &&
    /usr/bin/sudo -n swapon /swapfile; }; then
    echo "EPH-RESERVE swap failed"
    /usr/bin/sudo -n rm -f /swapfile
  fi
fi
[ "$target" -gt 0 ] || exit 0
avail() { df -B1 --output=avail / | tail -n 1 | tr -d ' '; }
free=$(avail)
if [ "$free" -lt "$target" ]; then
  echo "EPH-RESERVE short=$((target - free))"
  exit 0
fi
reserve=$((free - target))
if [ "$reserve" -gt 0 ]; then
  /usr/bin/sudo -n install -d -m 0700 /var/lib/eph-reserve
  /usr/bin/sudo -n fallocate -l "$reserve" /var/lib/eph-reserve/reserve
  /usr/bin/sudo -n chmod 0000 /var/lib/eph-reserve/reserve
  /usr/bin/sudo -n chattr +i /var/lib/eph-reserve/reserve
fi
echo "EPH-RESERVE free=$(avail) reserved=$reserve"
`

// guestReserve is the command that sizes the pool's guests' free disk and
// swap like GitHub's standard hosted runners, or nil when the pool turns
// both off.
func (p Pool) guestReserve() []string {
	free, swap := strconv.Itoa(p.freeDiskGB()), strconv.Itoa(p.swapMB())
	switch {
	case p.isMacOS() && p.freeDiskGB() > 0:
		return []string{"/bin/sh", "-c", guestReserveMacOS, "eph", free}
	case !p.isMacOS() && (p.freeDiskGB() > 0 || p.swapMB() > 0):
		return []string{"/bin/sh", "-c", guestReserveLinux, "eph", free, swap}
	}
	return nil
}

// runVM takes a runner from capacity to teardown. It never returns until the
// VM is deleted and its registration is gone.
func (c *poolController) runVM(ctx context.Context, r *runner) {
	log := c.log.With(slog.String("runner", r.name), slog.String("vm", r.vm))
	defer close(r.finished)

	err := c.serve(ctx, log, r)
	switch {
	case ctx.Err() != nil:
		log.Info("Runner stopped")
	case err != nil:
		log.Error("Runner failed", slog.Any("error", err))
		// Keep counting this runner as pending for a moment so a broken
		// image or GitHub outage doesn't become a tight clone/boot loop.
		// Scaling down can still cancel it.
		r.mu.Lock()
		if r.state != stateDone {
			r.state = statePending
		}
		r.runnerID = 0
		r.mu.Unlock()
		select {
		case <-time.After(failureBackoff):
		case <-ctx.Done():
		}
	}
	r.setState(stateDone)
	c.forget(r)
}

func (c *poolController) serve(ctx context.Context, log *slog.Logger, r *runner) error {
	lease, err := c.host.Wait(ctx, r.request)
	if err != nil {
		return err
	}
	defer c.host.Release(lease)
	// Pulling the image again while this VM waited can have grown its disk
	// past what it was charged; it then goes back for the next poll to
	// charge afresh.
	if need := c.demand(ctx); need.DiskBytes > lease.need.DiskBytes {
		return fmt.Errorf("the image's disk grew to %s while this VM waited, past the %s it was charged", need, lease.need)
	}

	// The check at startup isn't enough: a Softnet upgraded while the
	// controller runs has lost its setuid bit, and every VM would boot only
	// to fail. It comes after the host's grant, which can take hours.
	if c.pool.isolated() {
		if err := CheckSoftnet(); err != nil {
			return err
		}
	}

	// Everything below runs on cleanup even if ctx is canceled.
	cleanupCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	}

	log.Info("Creating VM", slog.String("image", c.pool.Image), slog.Int("slot", lease.Slot))
	start := time.Now()
	if err := c.tart.Clone(ctx, c.pool.Image, r.vm); err != nil {
		return err
	}
	defer func() {
		cctx, cancel := cleanupCtx()
		defer cancel()
		_ = c.tart.Stop(cctx, r.vm)
		if err := c.tart.Delete(cctx, r.vm); err != nil {
			log.Error("Failed to delete VM", slog.Any("error", err))
			return
		}
		log.Info("VM deleted")
	}()
	if err := c.tart.Configure(ctx, r.vm, c.pool.CPU, c.pool.MemoryMB, c.pool.DiskGB, lease.Slot); err != nil {
		return err
	}

	vmLog, err := os.Create(filepath.Join(c.logDir, r.vm+".log"))
	if err != nil {
		return err
	}
	defer func() {
		vmLog.Close()
		os.Remove(vmLog.Name())
	}()
	// Everything written to the VM's log goes through vmOut, which caps it:
	// the job controls much of what the VM, its commands and its runner print.
	vmOut := &cappedWriter{w: vmLog, limit: vmLogMax, log: log}
	exited, err := c.tart.Start(r.vm, c.pool.tartRunArgs(), vmOut)
	if err != nil {
		return err
	}
	if err := c.waitGuestAgent(ctx, r.vm, exited); err != nil {
		return err
	}
	log.Info("VM booted", slog.Duration("took", time.Since(start).Round(time.Second)))
	if len(c.pool.DNS) > 0 {
		if _, err := c.tart.Exec(ctx, r.vm, nil, append([]string{"/bin/sh", "-c", c.pool.guestSetDNS(), "eph"}, c.pool.DNS...)...); err != nil {
			return fmt.Errorf("set guest DNS: %w", err)
		}
	}
	// A guest left with more free disk or less swap than asked still runs
	// its job: a workflow that checks its runner sees the difference.
	if argv := c.pool.guestReserve(); argv != nil {
		out, err := c.tart.Exec(ctx, r.vm, nil, argv...)
		vmOut.Write(out)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			log.Warn("Failed to reserve disk space", slog.Any("error", err))
		} else {
			log.Info("Sized guest disk and swap", slog.String("result", strings.TrimSpace(string(out))))
		}
	}

	jit, err := c.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: r.name}, c.scaleSet.ID)
	if err != nil {
		return fmt.Errorf("generate JIT config: %w", err)
	}
	r.mu.Lock()
	r.runnerID = jit.Runner.ID
	r.mu.Unlock()
	defer func() {
		// An ephemeral runner deregisters itself after its job; this
		// catches the ones that never got that far. The VM goes first so
		// GitHub doesn't refuse because a job is still running on it.
		cctx, cancel := cleanupCtx()
		defer cancel()
		_ = c.tart.Stop(cctx, r.vm)
		err := c.client.RemoveRunner(cctx, int64(jit.Runner.ID))
		if err != nil && !isNotFound(err) {
			log.Warn("Failed to remove runner registration", slog.Any("error", err))
		}
	}()

	ready := make(chan struct{})
	runnerOut := &watchWriter{w: vmOut, needle: []byte("Listening for Jobs"), found: ready}
	runnerExited, err := c.tart.ExecAsync(r.vm, strings.NewReader(jit.EncodedJITConfig+"\n"), runnerOut,
		"sh", "-c", guestLauncher, "eph", c.pool.RunnerDir, c.pool.RunnerUser)
	if err != nil {
		return fmt.Errorf("start runner: %w", err)
	}
	listenDeadline := time.After(listenTimeout)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ready:
	case err := <-runnerExited:
		return fmt.Errorf("runner exited before connecting to GitHub (%v); runner log:\n%s", err, logTail(vmLog.Name()))
	case err := <-exited:
		return fmt.Errorf("VM exited before the runner connected (%v); runner log:\n%s", err, logTail(vmLog.Name()))
	case <-listenDeadline:
		return fmt.Errorf("runner did not connect within %s; runner log:\n%s", listenTimeout, logTail(vmLog.Name()))
	}
	r.setState(stateIdle)
	log.Info("Runner ready", slog.Duration("took", time.Since(start).Round(time.Second)))

	timeoutCheck := time.NewTicker(timeoutInterval)
	defer timeoutCheck.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.completed:
			log.Info("Job completed")
			return nil
		case err := <-runnerExited:
			log.Info("Runner exited", slog.Any("exit", err))
			return nil
		case err := <-exited:
			log.Info("VM shut down", slog.Any("exit", err))
			return nil
		case <-timeoutCheck.C:
			r.mu.Lock()
			since := r.busySince
			r.mu.Unlock()
			if !since.IsZero() && c.jobTimeout > 0 && time.Since(since) > c.jobTimeout {
				return fmt.Errorf("job exceeded job_timeout of %s", c.jobTimeout)
			}
		}
	}
}

func (c *poolController) waitGuestAgent(ctx context.Context, name string, exited <-chan error) error {
	deadline := time.Now().Add(guestAgentTimeout)
	for {
		if _, err := c.tart.Exec(ctx, name, nil, "true"); err == nil {
			return nil
		} else if time.Now().After(deadline) {
			return fmt.Errorf("guest agent not reachable after %s: %w", guestAgentTimeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-exited:
			return fmt.Errorf("VM exited while booting: %v", err)
		case <-time.After(pollInterval):
		}
	}
}

// watchWriter copies to w and closes found the first time needle appears.
type watchWriter struct {
	w      io.Writer
	needle []byte
	found  chan struct{}
	tail   []byte
	seen   bool
}

func (w *watchWriter) Write(p []byte) (int, error) {
	if !w.seen {
		// Keep enough of the previous write to catch a needle split
		// across two writes.
		buf := append(w.tail, p...)
		if bytes.Contains(buf, w.needle) {
			w.seen = true
			close(w.found)
		} else {
			w.tail = append([]byte(nil), buf[max(0, len(buf)-len(w.needle)):]...)
		}
	}
	return w.w.Write(p)
}

func logTail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "(unavailable)"
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return strings.Join(lines[max(0, len(lines)-20):], "\n")
}

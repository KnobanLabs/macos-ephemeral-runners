package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Tart wraps the tart CLI.
type Tart struct {
	Bin string
}

func (t *Tart) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, t.Bin, args...)
	cmd.Stdin = stdin
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("tart %s: %w: %s", args[0], err, strings.TrimSpace(out.String()))
	}
	return out.Bytes(), nil
}

// output runs tart and returns its stdout alone, for output it parses, so a
// warning on stderr can't break it.
func (t *Tart) output(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, t.Bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tart %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (t *Tart) Clone(ctx context.Context, image, name string) error {
	_, err := t.run(ctx, nil, "clone", image, name)
	return err
}

// Configure sets the VM's CPU and memory and pins its MAC address. Every
// clone otherwise gets a fresh MAC, and macOS's DHCP server keeps a lease
// for each one until its pool runs dry.
func (t *Tart) Configure(ctx context.Context, name string, cpu, memoryMB, diskGB, slot int) error {
	args := []string{"set", name, "--cpu", strconv.Itoa(cpu), "--memory", strconv.Itoa(memoryMB)}
	if diskGB > 0 {
		args = append(args, "--disk-size", strconv.Itoa(diskGB))
	}
	if _, err := t.run(ctx, nil, args...); err != nil {
		return err
	}
	path := filepath.Join(tartHome(), "vms", name, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read VM config: %w", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse VM config: %w", err)
	}
	// Locally administered unicast range, one address per slot.
	cfg["macAddress"] = fmt.Sprintf("02:eb:00:00:%02x:%02x", slot>>8, slot&0xff)
	data, err = json.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// startWaitDelay is how long Start's Wait waits, once Tart has exited, for
// the output Tart's own children may still be writing.
const startWaitDelay = 5 * time.Second

// Start boots the VM headless, without audio and without a keyboard or
// pointer. The returned channel yields once the VM has shut down, however that
// happens.
//
// Tart passes audio through to the host by default, input included, so every
// VM would ask macOS for the Mac's microphone. Jobs need no sound, and no one
// types into or points at a runner's VM, so it gets no input devices either.
func (t *Tart) Start(name string, extraArgs []string, log io.Writer) (<-chan error, error) {
	args := append([]string{"run", name, "--no-graphics", "--no-audio", "--no-keyboard", "--no-pointer"}, extraArgs...)
	cmd := exec.Command(t.Bin, args...)
	cmd.Stdout = log
	cmd.Stderr = log
	// A log that isn't a file reaches Tart through a pipe, which a process
	// Tart started, such as Softnet, can hold open after Tart exits. Wait
	// stops waiting for it soon after, so the channel still says when the VM
	// is gone. Tart that exited cleanly still reports no error.
	cmd.WaitDelay = startWaitDelay
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tart run: %w", err)
	}
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
		exited <- err
	}()
	return exited, nil
}

// Exec runs argv inside the VM through the Tart guest agent. stdin, when
// non-nil, is streamed to the guest command.
func (t *Tart) Exec(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error) {
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, name)
	args = append(args, argv...)
	return t.run(ctx, stdin, args...)
}

func (t *Tart) Stop(ctx context.Context, name string) error {
	_, err := t.run(ctx, nil, "stop", "--timeout", "5", name)
	return err
}

func (t *Tart) Delete(ctx context.Context, name string) error {
	_, err := t.run(ctx, nil, "delete", name)
	return err
}

type tartVM struct {
	Name   string `json:"Name"`
	Source string `json:"Source"`
	State  string `json:"State"`
	// Disk is the VM's disk size and Size the space it takes on this Mac,
	// both in whole GB of 10^9 bytes, or null when Tart can't tell.
	Disk json.RawMessage `json:"Disk"`
	Size json.RawMessage `json:"Size"`
}

func (t *Tart) List(ctx context.Context, source string) ([]tartVM, error) {
	out, err := t.output(ctx, "list", "--source", source, "--format", "json")
	if err != nil {
		return nil, err
	}
	var vms []tartVM
	if err := json.Unmarshal(out, &vms); err != nil {
		return nil, fmt.Errorf("parse tart list: %w", err)
	}
	return vms, nil
}

// ImageSize reads a local VM's or pulled image's disk size and the space it
// takes on this Mac, in bytes, from `tart list`, which covers both (`tart
// get` opens local VMs only). Tart sizes disks in whole GB of 10^9 bytes: a
// raw disk exactly, an ASIF one through diskutil's decimal G, which can add
// one 512-byte sector. So the disk size it reports, rounded down, is short
// by a sector at most. The space taken, which it also rounds down, is taken
// as the next GB up, and as the disk size when Tart doesn't report it.
func (t *Tart) ImageSize(ctx context.Context, name string) (disk, used int64, err error) {
	out, err := t.output(ctx, "list", "--format", "json")
	if err != nil {
		return 0, 0, err
	}
	var vms []tartVM
	if err := json.Unmarshal(out, &vms); err != nil {
		return 0, 0, fmt.Errorf("parse tart list: %w", err)
	}
	for _, vm := range vms {
		if vm.Name != name {
			continue
		}
		gb, ok := tartGB(vm.Disk)
		if !ok {
			return 0, 0, fmt.Errorf("tart list reports no disk size for %s", name)
		}
		disk = int64(math.Floor(gb)) * 1_000_000_000
		if gb, ok := tartGB(vm.Size); ok {
			return disk, (int64(math.Floor(gb)) + 1) * 1_000_000_000, nil
		}
		return disk, disk, nil
	}
	return 0, 0, fmt.Errorf("tart list has no %s", name)
}

// tartGB reads a size Tart reports in GB, a number or a string such as
// "17.234".
func tartGB(raw json.RawMessage) (float64, bool) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw)
	}
	gb, err := strconv.ParseFloat(s, 64)
	if err != nil || gb <= 0 {
		return 0, false
	}
	return gb, true
}

func tartHome() string {
	if h := os.Getenv("TART_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".tart")
}

// ExecAsync starts argv inside the VM and returns at once. The channel
// yields when the guest command exits or the VM goes away.
func (t *Tart) ExecAsync(name string, stdin io.Reader, out io.Writer, argv ...string) (<-chan error, error) {
	args := append([]string{"exec", "-i", name}, argv...)
	cmd := exec.Command(t.Bin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tart exec: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}

// CheckSoftnet fails unless Softnet can isolate VMs: Tart runs it from PATH,
// and it needs root to set up the VM network (it drops root straight after),
// which comes from being owned by root with the setuid bit. A Homebrew
// upgrade installs a fresh binary without it.
func CheckSoftnet() error {
	path, err := exec.LookPath("softnet")
	if err != nil {
		return fmt.Errorf("softnet not found on PATH, needed for isolated networking: brew install openai/tools/softnet")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(real)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 || info.Mode()&os.ModeSetuid == 0 {
		return fmt.Errorf("softnet (%s) must be owned by root with the setuid bit for isolated networking; run: sudo chown root:wheel %s && sudo chmod u+s %s", real, real, real)
	}
	// Softnet before 0.23.0 has no --version, so a failure here means it's
	// too old.
	out, err := exec.Command(real, "--version").Output()
	if err != nil {
		return fmt.Errorf("softnet --version failed (%w), so softnet (%s) is likely too old for isolated networking, which needs %s: upgrade it as \"Upgrading Softnet\" in README.md says (unpin, upgrade, set root and the setuid bit, pin)", err, real, minSoftnet)
	}
	return checkSoftnetVersion(string(out))
}

// minSoftnet is the first Softnet that reports its version and whose rules
// understand @host, which isolated pools use to keep VMs off this Mac.
const minSoftnet = "0.23.0 or later"

// checkSoftnetVersion fails unless `softnet --version` printed 0.23.0 or later.
func checkSoftnetVersion(out string) error {
	fields := strings.Fields(out)
	if len(fields) == 2 && fields[0] == "softnet" {
		v, _, _ := strings.Cut(fields[1], "-")
		var major, minor, patch int
		if n, _ := fmt.Sscanf(v, "%d.%d.%d", &major, &minor, &patch); n == 3 {
			if major > 0 || minor >= 23 {
				return nil
			}
			return fmt.Errorf("softnet %s is too old for isolated networking, which needs %s: upgrade it as \"Upgrading Softnet\" in README.md says (unpin, upgrade, set root and the setuid bit, pin)", v, minSoftnet)
		}
	}
	return fmt.Errorf("can't read softnet's version from %q; isolated networking needs Homebrew's Softnet, %s", strings.TrimSpace(out), minSoftnet)
}

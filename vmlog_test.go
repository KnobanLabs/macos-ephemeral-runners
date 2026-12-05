package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// A VM's log stops at vmLogMax, however much is written to it, while the
// writer still takes everything and the runner's needle is still seen.
func TestVMLogCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vm.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var logs bytes.Buffer
	found := make(chan struct{})
	vmOut := &cappedWriter{w: f, limit: vmLogMax, log: slog.New(slog.NewTextHandler(&logs, nil))}
	w := &watchWriter{w: vmOut, needle: []byte("Listening for Jobs"), found: found}

	chunk := bytes.Repeat([]byte("x"), 64<<10)
	for written := 0; written < 24<<20; written += len(chunk) {
		if written == 20<<20 {
			// The needle arrives long after the cap, split across writes.
			for _, part := range []string{"\nListening f", "or Jobs\n"} {
				if n, err := w.Write([]byte(part)); n != len(part) || err != nil {
					t.Fatalf("Write past the cap = %d, %v", n, err)
				}
			}
		}
		if n, err := w.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("Write at %d bytes = %d, %v; want all taken, no error", written, n, err)
		}
	}
	select {
	case <-found:
	default:
		t.Fatal("the needle after the cap was missed")
	}
	checkCappedLog(t, path, &logs)
}

// At the boundary: output that fills the log up to the cap's notice is
// written whole; one byte more caps it.
func TestVMLogCapBoundary(t *testing.T) {
	const limit = 200
	room := limit - len(vmLogCapped)
	for _, c := range []struct {
		write  int
		capped bool
	}{{room - 1, false}, {room, false}, {room + 1, true}, {10 * limit, true}} {
		var out, logs bytes.Buffer
		w := &cappedWriter{w: &out, limit: limit, log: slog.New(slog.NewTextHandler(&logs, nil))}
		// Two writes, so the cap can fall inside the second.
		first := min(c.write, 7)
		for _, n := range []int{first, c.write - first} {
			if got, err := w.Write(bytes.Repeat([]byte("y"), n)); got != n || err != nil {
				t.Fatalf("%d bytes: Write = %d, %v", c.write, got, err)
			}
		}
		capped := strings.HasSuffix(out.String(), vmLogCapped)
		if capped != c.capped || out.Len() > limit || (capped && out.Len() != limit) || (!capped && out.Len() != c.write) {
			t.Errorf("%d bytes: log of %d bytes, capped %v; want capped %v, at most %d", c.write, out.Len(), capped, c.capped, limit)
		}
		if logged := strings.Contains(logs.String(), "reached its cap"); logged != c.capped {
			t.Errorf("%d bytes: cap logged %v", c.write, logged)
		}
	}
}

// A log that can't be written, as on a full disk, never fails the writer:
// Tart's output would otherwise lose its pipe and Tart would die with it.
func TestVMLogWriteErrorIgnored(t *testing.T) {
	const limit = 200
	var logs bytes.Buffer
	out := &shortWriter{}
	w := &cappedWriter{w: out, limit: limit, log: slog.New(slog.NewTextHandler(&logs, nil))}
	for range 20 {
		if n, err := w.Write(bytes.Repeat([]byte("f"), 30)); n != 30 || err != nil {
			t.Fatalf("Write = %d, %v; want all taken, no error", n, err)
		}
	}
	if out.n > limit {
		t.Errorf("wrote %d bytes, over the %d cap", out.n, limit)
	}
	if n := strings.Count(logs.String(), "Failed to write"); n != 1 {
		t.Errorf("write failure logged %d times, want once:\n%s", n, logs.String())
	}
	if n := strings.Count(logs.String(), "reached its cap"); n != 1 {
		t.Errorf("cap logged %d times, want once:\n%s", n, logs.String())
	}
}

// Output that arrives after the log is closed, as a VM stops, is dropped
// without a warning.
func TestVMLogClosedQuiet(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "vm.log"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	var logs bytes.Buffer
	w := &cappedWriter{w: f, limit: vmLogMax, log: slog.New(slog.NewTextHandler(&logs, nil))}
	if n, err := w.Write([]byte("late\n")); n != 5 || err != nil {
		t.Fatalf("Write = %d, %v; want all taken, no error", n, err)
	}
	if logs.Len() != 0 {
		t.Errorf("logged for a closed log:\n%s", logs.String())
	}
}

// shortWriter takes half of each write and fails the rest, as a disk that
// fills mid-write does.
type shortWriter struct{ n int }

func (w *shortWriter) Write(p []byte) (int, error) {
	w.n += len(p) / 2
	return len(p) / 2, syscall.ENOSPC
}

// The cap belongs to the VM log alone: a watchWriter writing anywhere else
// still writes everything.
func TestWatchWriterNotCapped(t *testing.T) {
	var out bytes.Buffer
	w := &watchWriter{w: &out, needle: []byte("Listening for Jobs"), found: make(chan struct{})}
	big := bytes.Repeat([]byte("z"), vmLogMax+1)
	if n, err := w.Write(big); n != len(big) || err != nil || out.Len() != len(big) {
		t.Fatalf("Write = %d, %v; wrote %d", n, err, out.Len())
	}
}

// Every path into a VM's log at once, as serve wires them: Tart's output,
// a guest command's output written directly, and the runner's output through
// a watchWriter. Each writes well over the cap, and the file still stops at
// it, with the needle seen after the cap.
func TestVMLogCapAllWriters(t *testing.T) {
	dir := t.TempDir()
	// Both stand-ins print 12 MiB to stdout and 12 MiB to stderr; the runner's
	// prints the needle after.
	tart := filepath.Join(dir, "tart")
	script := "#!/bin/sh\nhead -c 12582912 /dev/zero | tr '\\0' o\nhead -c 12582912 /dev/zero | tr '\\0' e >&2\n" +
		"[ \"$1\" != exec ] || echo 'Listening for Jobs'\n"
	if err := os.WriteFile(tart, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "vm.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var logs bytes.Buffer
	vmOut := &cappedWriter{w: f, limit: vmLogMax, log: slog.New(slog.NewTextHandler(&logs, nil))}
	ready := make(chan struct{})
	runnerOut := &watchWriter{w: vmOut, needle: []byte("Listening for Jobs"), found: ready}

	tc := &Tart{Bin: tart}
	vmExited, err := tc.Start("eph-vm", nil, vmOut)
	if err != nil {
		t.Fatal(err)
	}
	runnerExited, err := tc.ExecAsync("eph-vm", nil, runnerOut, "runner")
	if err != nil {
		t.Fatal(err)
	}
	var direct sync.WaitGroup
	direct.Go(func() {
		chunk := bytes.Repeat([]byte("d"), 64<<10)
		for range 20 << 20 / len(chunk) {
			if n, err := vmOut.Write(chunk); n != len(chunk) || err != nil {
				t.Errorf("direct Write = %d, %v", n, err)
				return
			}
		}
	})
	for name, exited := range map[string]<-chan error{"tart run": vmExited, "tart exec": runnerExited} {
		if err := <-exited; err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	direct.Wait()
	select {
	case <-ready:
	default:
		t.Fatal("the runner's needle after the cap was missed")
	}
	checkCappedLog(t, path, &logs)
}

// checkCappedLog checks that the log at path is exactly vmLogMax bytes,
// ending with the notice, and that the cap was logged once.
func checkCappedLog(t *testing.T, path string, logs *bytes.Buffer) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != vmLogMax {
		t.Fatalf("VM log is %d bytes, want exactly the %d cap", len(data), vmLogMax)
	}
	if !strings.HasSuffix(string(data), vmLogCapped) {
		t.Fatal("the capped log doesn't end by saying so")
	}
	if n := strings.Count(logs.String(), "reached its cap"); n != 1 {
		t.Fatalf("cap logged %d times, want once:\n%s", n, logs.String())
	}
}

// Tart's output reaches a capped log through a pipe. A process Tart started
// that outlives it keeps that pipe open; Start still reports Tart's exit soon
// after, as clean when it was.
func TestStartReportsExitWhileChildHoldsOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	tart := filepath.Join(dir, "tart")
	if err := os.WriteFile(tart, []byte("#!/bin/sh\nsleep 60 &\necho $! > '"+pidFile+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	vmOut := &cappedWriter{w: &bytes.Buffer{}, limit: vmLogMax, log: slog.New(slog.DiscardHandler)}
	exited, err := (&Tart{Bin: tart}).Start("eph-vm", nil, vmOut)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("Tart exited cleanly, but Start reported %v", err)
		}
	case <-time.After(startWaitDelay + 20*time.Second):
		t.Fatal("Start didn't report Tart's exit while its child held the output open")
	}
}

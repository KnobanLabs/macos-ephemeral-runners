package main

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
)

// vmLogMax caps a VM's log, which lives on the host's disk in the log
// directory, apart from the VM's own disk.
const vmLogMax = 16 << 20

// vmLogCapped ends a VM log that reached its cap.
const vmLogCapped = "\n[VM log capped at 16 MiB; later output dropped]\n"

// cappedWriter writes at most limit bytes to w, the last of them
// vmLogCapped, and drops the rest. It never makes a writer wait or fail,
// whether for what it drops or for a write to w that fails. Several writers
// may use it at once: Tart's output, a guest command's and the runner's all
// go to one VM log.
type cappedWriter struct {
	w     io.Writer
	limit int
	// log hears once that the limit was reached, and once that a write to
	// w failed.
	log *slog.Logger

	mu      sync.Mutex
	written int
	capped  bool
	failed  bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.capped {
		return len(p), nil
	}
	room := max(0, w.limit-len(vmLogCapped)-w.written)
	if len(p) <= room {
		w.write(p)
		return len(p), nil
	}
	w.capped = true
	w.write(p[:room])
	w.write([]byte(vmLogCapped))
	w.log.Warn("The VM's log reached its cap; later output is dropped", slog.Int("capBytes", w.limit))
	return len(p), nil
}

// write writes p to w and counts what it wrote. A failed write is logged
// and otherwise ignored: the log only helps diagnose the VM, and an error
// would make os/exec stop copying Tart's output and close its pipe, which
// kills Tart, and the VM with it, the next time it prints.
func (w *cappedWriter) write(p []byte) {
	n, err := w.w.Write(p)
	w.written += n
	// Output that arrives after serve closed the file, as the VM stops, is
	// no failure worth a warning.
	if err != nil && !w.failed && !errors.Is(err, os.ErrClosed) {
		w.failed = true
		w.log.Warn("Failed to write the VM's log; output that can't be written is dropped", slog.Any("error", err))
	}
}

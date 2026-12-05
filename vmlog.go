package main

import (
	"io"
	"log/slog"
	"sync"
)

// vmLogMax caps a VM's log, which lives on the host's disk in the log
// directory, apart from the VM's own disk.
const vmLogMax = 16 << 20

// vmLogCapped ends a VM log that reached its cap.
const vmLogCapped = "\n[VM log capped at 16 MiB; later output dropped]\n"

// cappedWriter writes at most limit bytes to w, the last of them
// vmLogCapped, and drops the rest. It never makes a writer wait or fail for
// what it drops. Several writers may use it at once: Tart's output, a guest
// command's and the runner's all go to one VM log.
type cappedWriter struct {
	w     io.Writer
	limit int
	// log hears once that the limit was reached.
	log *slog.Logger

	mu      sync.Mutex
	written int
	capped  bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.capped {
		return len(p), nil
	}
	room := max(0, w.limit-len(vmLogCapped)-w.written)
	if len(p) <= room {
		n, err := w.w.Write(p)
		w.written += n
		return n, err
	}
	w.capped = true
	n, err := w.w.Write(p[:room])
	w.written += n
	if err == nil {
		var m int
		m, err = io.WriteString(w.w, vmLogCapped)
		w.written += m
	}
	w.log.Warn("The VM's log reached its cap; later output is dropped", slog.Int("capBytes", w.limit), slog.Any("error", err))
	if err != nil {
		return n, err
	}
	return len(p), nil
}

package runtime

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// Where events go.
//
// DynLog writes its own output instead of going through the standard logger,
// so an application that replaces the default logger (slog.SetDefault, zap,
// logrus…) cannot reformat or escape events. Every event is one JSON object
// on its own line, beginning with {"type":"dynlog_event".
//
// Two modes:
//
//   - shared: "stderr" (also "shared") or "stdout". Events are interleaved with
//     the application's own output. Convenient, but the stream is shared: if
//     its reader falls behind, the pipe fills and the application's own log
//     writes block. DynLog backs off in this mode (see backoff below).
//   - separate: "separate" (./dynlog-events.jsonl) or any file path. Events
//     never touch the application's streams, so a slow or missing reader
//     cannot slow the application down.
//
// The choice is made, in order of precedence, by:
//
//  1. POST /v1/output while running (dl output <mode>),
//  2. DYNLOG_OUTPUT at process start,
//  3. the default compiled in with `dynlog build -output=<mode>`,
//  4. otherwise "stderr".
var defaultOutput = "stderr" // set at build time via -ldflags -X

const (
	separateDefaultFile = "dynlog-events.jsonl"
	// In shared mode, a flush slower than this means the stream's reader is
	// behind; DynLog then stops writing for backoffPause so its events do not
	// compete with the application's own output.
	backoffThreshold = 50 * time.Millisecond
	backoffPause     = time.Second
)

type outputTarget struct {
	Spec string `json:"output"` // as requested: stderr, stdout, separate, or a path
	Mode string `json:"mode"`   // shared | separate
	Path string `json:"path,omitempty"`
	w    io.Writer
	file *os.File
}

var (
	eventQueue     = make(chan *Capture, queueSize)
	eventsWritten  atomic.Uint64
	droppedBackoff atomic.Uint64 // events skipped while backing off a slow shared stream
	writerStarted  atomic.Bool
	currentOutput  atomic.Pointer[outputTarget]
	flushRequests  = make(chan chan struct{})
	outputRequests = make(chan outputRequest)
)

type outputRequest struct {
	target *outputTarget
	done   chan struct{}
}

func openOutput(spec string) (*outputTarget, error) {
	spec = strings.TrimSpace(spec)
	switch spec {
	case "", "stderr", "shared":
		return &outputTarget{Spec: "stderr", Mode: "shared", w: os.Stderr}, nil
	case "stdout":
		return &outputTarget{Spec: "stdout", Mode: "shared", w: os.Stdout}, nil
	case "separate":
		spec = separateDefaultFile
	}
	path := strings.TrimPrefix(spec, "file:")
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open event file: %w", err)
	}
	return &outputTarget{Spec: spec, Mode: "separate", Path: path, w: file, file: file}, nil
}

// configureOutput runs once at startup, before the writer exists.
func configureOutput() {
	spec, source := os.Getenv("DYNLOG_OUTPUT"), "DYNLOG_OUTPUT"
	if strings.TrimSpace(spec) == "" {
		spec, source = defaultOutput, "build default"
	}
	target, err := openOutput(spec)
	if err != nil {
		log.Printf("DYNLOG: cannot use output %q from %s (%v); writing events to stderr", spec, source, err)
		target, _ = openOutput("stderr")
	}
	currentOutput.Store(target)
}

// SetOutput switches where events go, while the process runs. Events already
// queued are written to the old destination first.
func SetOutput(spec string) (*outputTarget, error) {
	target, err := openOutput(spec)
	if err != nil {
		return nil, err
	}
	startBackground() // the writer owns the destination; make sure it exists
	done := make(chan struct{})
	outputRequests <- outputRequest{target: target, done: done}
	<-done
	return target, nil
}

// writeEvents is the only goroutine that writes events. It drains the queue
// in batches: everything already queued goes out in one buffered write, then
// one flush. A burst costs one system call instead of one per event, and a
// lone event is still written immediately.
func writeEvents() {
	target := currentOutput.Load()
	w := bufio.NewWriterSize(target.w, 64*1024)
	var backoffUntil time.Time

	write := func(c *Capture) {
		if !backoffUntil.IsZero() {
			if time.Now().Before(backoffUntil) {
				droppedBackoff.Add(1)
				releaseCapture(c)
				return
			}
			backoffUntil = time.Time{}
		}
		_, _ = w.Write(c.buf)
		releaseCapture(c)
		eventsWritten.Add(1)
	}
	flush := func() {
		started := time.Now()
		_ = w.Flush()
		if target.Mode == "shared" && time.Since(started) > backoffThreshold {
			backoffUntil = time.Now().Add(backoffPause)
		}
	}
	drainAndFlush := func() {
		for {
			select {
			case next := <-eventQueue:
				write(next)
			default:
				flush()
				return
			}
		}
	}

	for {
		select {
		case c := <-eventQueue:
			write(c)
			drainAndFlush()
		case done := <-flushRequests:
			drainAndFlush()
			close(done)
		case request := <-outputRequests:
			drainAndFlush()
			previous := target
			target = request.target
			w.Reset(target.w)
			backoffUntil = time.Time{}
			currentOutput.Store(target)
			if previous.file != nil {
				_ = previous.file.Close()
			}
			close(request.done)
		}
	}
}

// Flush writes every event queued so far, waiting at most two seconds. The
// compiler inserts `defer Flush()` at the top of main.main, so short-lived
// programs do not exit before their last events are written. (os.Exit and
// log.Fatal skip deferred calls; events queued just before them can be lost.)
func Flush() {
	if !writerStarted.Load() {
		return
	}
	done := make(chan struct{})
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	select {
	case flushRequests <- done:
	case <-timeout.C:
		return
	}
	select {
	case <-done:
	case <-timeout.C:
	}
}

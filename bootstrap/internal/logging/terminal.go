package logging

import (
	"bytes"
	"io"
	"sync"
	"time"
)

// stallLimit is how long a stopping run waits on a terminal that takes nothing.
var stallLimit = 5 * time.Second

var (
	stopping     = make(chan struct{})
	stoppingOnce sync.Once
)

// StopWaitingForTerminal makes terminal writes give up on a reader that has
// stopped reading. Until then they block, so that a pager loses nothing.
func StopWaitingForTerminal() {
	stoppingOnce.Do(func() { close(stopping) })
}

// terminalWriter reports every write as done. A terminal or pipe that is closed
// or full must not stop what is written to the log file, nor the copying of a
// child process's output, which would then die or stall on its next line.
type terminalWriter struct {
	w       io.Writer
	mu      sync.Mutex
	pending chan struct{} // closed when the write in progress returns
	stalled bool
}

func (t *terminalWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending != nil && !t.await() {
		return len(p), nil
	}
	// A write that is given up on outlives this call, and p with it.
	data, done := bytes.Clone(p), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = t.w.Write(data)
	}()
	t.pending = done
	t.await()
	return len(p), nil
}

// await reports whether the write in progress returned. Once one was given up
// on, later calls only look, so that each line does not wait out the limit.
func (t *terminalWriter) await() bool {
	var limit <-chan time.Time
	if !t.stalled {
		select {
		case <-t.pending:
		case <-stopping:
			limit = time.After(stallLimit)
		}
	}
	if limit != nil {
		select {
		case <-t.pending:
		case <-limit:
		}
	}
	select {
	case <-t.pending:
		t.pending, t.stalled = nil, false
		return true
	default:
		t.stalled = true
		return false
	}
}

// lossyWriter reports every write as done, so that a log file that cannot be
// written does not stop the copying of a child process's output.
type lossyWriter struct{ w io.Writer }

func (l lossyWriter) Write(p []byte) (int, error) {
	_, _ = l.w.Write(p)
	return len(p), nil
}

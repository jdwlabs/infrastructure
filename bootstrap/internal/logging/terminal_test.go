package logging

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// pausedReader takes nothing until resumed.
type pausedReader struct {
	resume chan struct{}
	mu     sync.Mutex
	got    bytes.Buffer
}

func (r *pausedReader) Write(p []byte) (int, error) {
	<-r.resume
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.got.Write(p)
}

func (r *pausedReader) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.got.String()
}

func TestTerminalWriterWaitsForAPausedReaderUntilTheRunStops(t *testing.T) {
	limit := stallLimit
	stallLimit = 100 * time.Millisecond
	t.Cleanup(func() {
		stallLimit = limit
	})
	reader := &pausedReader{resume: make(chan struct{})}
	terminal := &terminalWriter{w: reader}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = terminal.Write([]byte("first\n"))
	}()
	select {
	case <-done:
		t.Fatal("gave up on the reader while the run was going")
	case <-time.After(3 * stallLimit):
	}

	resume := StopWaitingForTerminal()
	t.Cleanup(resume)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting on the reader")
	}
	started := time.Now()
	for range 100 {
		_, _ = terminal.Write([]byte("dropped\n"))
	}
	assert.Less(t, time.Since(started), 10*stallLimit, "each write waited out the limit")

	close(reader.resume)
	assert.Eventually(t, func() bool { return reader.String() == "first\n" }, 5*time.Second, 10*time.Millisecond)
	_, _ = terminal.Write([]byte("after\n"))
	assert.Equal(t, "first\nafter\n", reader.String())
}

func TestTerminalWriterWaitsAgainOnceTheStopIsOver(t *testing.T) {
	limit := stallLimit
	stallLimit = 100 * time.Millisecond
	t.Cleanup(func() { stallLimit = limit })
	StopWaitingForTerminal()()
	reader := &pausedReader{resume: make(chan struct{})}
	terminal := &terminalWriter{w: reader}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = terminal.Write([]byte("line\n"))
	}()

	select {
	case <-done:
		t.Fatal("gave up on the reader while the run was going")
	case <-time.After(3 * stallLimit):
	}
	close(reader.resume)
	<-done
	assert.Equal(t, "line\n", reader.String())
}

package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
)

// brokenPipe is never read. Being notified of SIGPIPE is what turns a write to
// a closed stdout or stderr into an error instead of the end of the process.
var brokenPipe = make(chan os.Signal, 1)

// signalContext is cancelled when the operator asks the run to stop, by Ctrl-C,
// SIGTERM or the terminal closing.
func signalContext() (context.Context, context.CancelFunc) {
	stopOn := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// Under nohup the terminal closing is meant to leave the run going.
	if !signal.Ignored(syscall.SIGHUP) {
		stopOn = append(stopOn, syscall.SIGHUP)
	}
	// Never undone: the error report and the vault seal are still to be
	// written after the command returns.
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	// The operator's own stop, unlike a time limit, ends the run, so nothing
	// waits for a paused pager from here on.
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, stopOn...)
	go func() {
		<-stopped
		logging.StopWaitingForTerminal()
	}()
	return signal.NotifyContext(context.Background(), stopOn...)
}

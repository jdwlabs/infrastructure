package terraform

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"go.uber.org/zap"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
)

// stopGrace is how long an interrupted command that holds the state lock gets to
// finish its work in flight and write the state before it is killed.
var stopGrace = 10 * time.Minute

// readStopGrace is the same for commands that write no state.
var readStopGrace = 10 * time.Second

const unsafeState = "the state may be missing its last changes and the state lock may still be held; " +
	"run `terraform plan` before anything else"

// tfCmd runs Terraform so that a cancel interrupts it and waits for it, rather
// than killing it outright.
type tfCmd struct {
	*exec.Cmd
	ctx         context.Context
	name        string
	logger      *zap.Logger
	locks       bool
	cancelledAt time.Time
	warned      chan struct{}
}

// command builds an exec.Cmd rooted in the terraform directory
func (r *Runner) command(ctx context.Context, args ...string) *tfCmd {
	cmd := execCommandContext(ctx, "terraform", args...)
	cmd.Dir = r.dir
	c := &tfCmd{Cmd: cmd, ctx: ctx, name: args[0], logger: r.logger}
	cmd.WaitDelay = readStopGrace
	switch c.name {
	case "init", "plan", "apply", "destroy":
		c.locks = true
		cmd.WaitDelay = stopGrace
	}
	isolate(cmd)
	cmd.Cancel = func() error {
		c.cancelledAt = time.Now()
		err := interrupt(cmd.Process)
		logging.StopWaitingForTerminal()
		// WaitDelay starts only once this returns, so it must not log itself.
		c.warned = make(chan struct{})
		go func() {
			defer close(c.warned)
			r.logger.Warn("stopping terraform and waiting for it to exit; leave it running",
				zap.String("command", c.name), zap.Duration("killed_after", cmd.WaitDelay))
		}()
		return err
	}
	return c
}

func (c *tfCmd) Run() error { return c.finish(c.Cmd.Run()) }

func (c *tfCmd) Output() ([]byte, error) {
	out, err := c.Cmd.Output()
	return out, c.finish(err)
}

func (c *tfCmd) CombinedOutput() ([]byte, error) {
	out, err := c.Cmd.CombinedOutput()
	return out, c.finish(err)
}

// finish clears up after a cancelled run and says what it left behind.
func (c *tfCmd) finish(err error) error {
	if c.cancelledAt.IsZero() {
		return err
	}
	killTree(c.Process)
	<-c.warned

	var outcome string
	switch {
	case !c.locks:
		outcome = "was cancelled"
	case c.ProcessState != nil && c.ProcessState.Success():
		outcome = "was cancelled, but had finished its work"
	case time.Since(c.cancelledAt) >= c.WaitDelay:
		outcome = fmt.Sprintf("did not exit within %s and was killed: %s", c.WaitDelay, unsafeState)
	case c.ProcessState == nil || c.ProcessState.ExitCode() == -1:
		outcome = "was ended by a signal before it could finish: " + unsafeState
	default:
		outcome = "was interrupted and exited with an error: see its own output for what it finished, " +
			"and if it left errored.tfstate, the state was not uploaded"
	}
	// The error only reaches stderr, which may be gone by now.
	c.logger.Warn(fmt.Sprintf("terraform %s %s", c.name, outcome))
	return fmt.Errorf("terraform %s %s: %w", c.name, outcome, errors.Join(c.ctx.Err(), err))
}

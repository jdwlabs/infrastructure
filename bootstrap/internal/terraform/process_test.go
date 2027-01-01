//go:build !windows

package terraform

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
)

// fakeProcess puts a shell script on PATH as terraform. It runs in the returned
// directory and marks itself ready once its traps are set.
func fakeProcess(t *testing.T, script string) (*Runner, string) {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "terraform"), []byte("#!/bin/sh\n"+script), 0755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	runner := NewRunner(dir, zaptest.NewLogger(t))
	runner.SetOutput(io.Discard)
	return runner, dir
}

func setGrace(t *testing.T, d time.Duration) {
	t.Helper()
	locked, read := stopGrace, readStopGrace
	stopGrace, readStopGrace = d, d
	t.Cleanup(func() { stopGrace, readStopGrace = locked, read })
}

// cancelOnceReady starts call and cancels it when the fake is ready.
func cancelOnceReady(t *testing.T, dir string, call func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("terraform was never stopped")
		return nil
	}
}

const waitForever = ": > ready\nwhile :; do sleep 0.05; done\n"

func TestCancelInterruptsAndWaitsForAnOrderlyExit(t *testing.T) {
	runner, dir := fakeProcess(t, `trap 'sleep 1; : > state-written; exit 1' INT
`+waitForever)

	err := cancelOnceReady(t, dir, func(ctx context.Context) error { return runner.Apply(ctx, "plan") })

	require.ErrorIs(t, err, context.Canceled)
	assert.FileExists(t, filepath.Join(dir, "state-written"))
	assert.ErrorContains(t, err, "exited with an error")
	assert.ErrorContains(t, err, "errored.tfstate")
}

func TestCancelKillsAHangingTerraformAfterTheLimit(t *testing.T) {
	setGrace(t, time.Second)
	runner, dir := fakeProcess(t, `trap ': > interrupted' INT
`+waitForever)

	started := time.Now()
	err := cancelOnceReady(t, dir, func(ctx context.Context) error { return runner.Apply(ctx, "plan") })

	require.ErrorIs(t, err, context.Canceled)
	assert.GreaterOrEqual(t, time.Since(started), time.Second)
	assert.FileExists(t, filepath.Join(dir, "interrupted"))
	assert.ErrorContains(t, err, "was killed")
	assert.ErrorContains(t, err, "state lock may still be held")
}

func TestCancelDoesNotReportALimitThatNeverPassed(t *testing.T) {
	// No trap: the interrupt ends it, as it does before Terraform handles it.
	runner, dir := fakeProcess(t, ": > ready\nexec sleep 60\n")

	err := cancelOnceReady(t, dir, func(ctx context.Context) error { return runner.Apply(ctx, "plan") })

	assert.ErrorContains(t, err, "ended by a signal")
	assert.ErrorContains(t, err, "state lock may still be held")
	assert.NotContains(t, err.Error(), "did not exit within")
}

// stuckLog is a log sink that takes nothing until released.
type stuckLog struct{ release chan struct{} }

func (s stuckLog) Write(p []byte) (int, error) {
	<-s.release
	return len(p), nil
}

func (s stuckLog) Sync() error { return nil }

func TestBlockedLoggingStopsNeitherTheInterruptNorTheLimit(t *testing.T) {
	setGrace(t, time.Second)
	runner, dir := fakeProcess(t, `trap ': > interrupted' INT
echo $$ > pid
`+waitForever)
	log := stuckLog{release: make(chan struct{})}
	runner.logger = zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), log, zap.WarnLevel))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runner.Apply(ctx, "plan") }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	data, err := os.ReadFile(filepath.Join(dir, "pid"))
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })

	cancel()

	assert.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "interrupted"))
		return err == nil && syscall.Kill(pid, 0) != nil
	}, 5*time.Second, 20*time.Millisecond, "terraform was not interrupted and then killed")
	close(log.release)
	assert.ErrorContains(t, <-done, "was killed")
}

func TestCancelLeavesNoChildProcess(t *testing.T) {
	setGrace(t, time.Second)
	// A provider plugin: a child that ignores the interrupt.
	runner, dir := fakeProcess(t, `trap 'exit 1' INT
sleep 60 >/dev/null 2>&1 &
echo $! > child
`+waitForever)

	err := cancelOnceReady(t, dir, func(ctx context.Context) error { return runner.Apply(ctx, "plan") })
	require.Error(t, err)

	data, err := os.ReadFile(filepath.Join(dir, "child"))
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 20*time.Millisecond,
		"child process outlived the cancelled run")
}

func TestTerraformIsOutOfTheTerminalProcessGroup(t *testing.T) {
	runner, dir := fakeProcess(t, "ps -o pgid= $$ > pgid\n")
	require.NoError(t, runner.Apply(context.Background(), "plan"))

	data, err := os.ReadFile(filepath.Join(dir, "pgid"))
	require.NoError(t, err)
	assert.NotEqual(t, strconv.Itoa(syscall.Getpgrp()), strings.TrimSpace(string(data)))
}

func TestApplyWithRetryDoesNotRetryACancelledApply(t *testing.T) {
	runner, dir := fakeProcess(t, `trap 'exit 1' INT
echo run >> runs
`+waitForever)

	err := cancelOnceReady(t, dir, func(ctx context.Context) error {
		return runner.ApplyWithRetry(ctx, "plan", 3, time.Millisecond)
	})

	assert.ErrorContains(t, err, "was interrupted")
	data, readErr := os.ReadFile(filepath.Join(dir, "runs"))
	require.NoError(t, readErr)
	assert.Equal(t, "run\n", string(data))
}

func TestCancelReportsHowTerraformReallyEnded(t *testing.T) {
	for name, tt := range map[string]struct {
		script, want string
		call         func(context.Context, *Runner) error
	}{
		// A child left holding the output pipe makes the wait outlast the limit.
		"exited by itself, reported late": {
			script: "trap 'exit 1' INT\nsleep 30 &\ntouch ready\nwait\n",
			want:   "exited with an error",
			call:   func(ctx context.Context, r *Runner) error { return r.Apply(ctx, "plan") },
		},
		"a plan that found changes": {
			script: "trap 'exit 2' INT\ntouch ready\nwhile :; do sleep 0.1; done\n",
			want:   "had finished its work",
			call: func(ctx context.Context, r *Runner) error {
				_, err := r.command(ctx, "plan", "-detailed-exitcode").Output()
				return err
			},
		},
		"a read that had to be killed": {
			script: "trap '' INT\ntouch ready\nwhile :; do sleep 0.1; done\n",
			want:   "was killed",
			call: func(ctx context.Context, r *Runner) error {
				_, err := r.command(ctx, "show").Output()
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			setGrace(t, 500*time.Millisecond)
			runner, dir := fakeProcess(t, tt.script)

			err := cancelOnceReady(t, dir, func(ctx context.Context) error { return tt.call(ctx, runner) })

			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestApplyWithRetrySaysItWasCancelledBetweenAttempts(t *testing.T) {
	runner, dir := fakeProcess(t, `touch ready
exit 1
`)

	err := cancelOnceReady(t, dir, func(ctx context.Context) error {
		return runner.ApplyWithRetry(ctx, "plan", 3, time.Minute)
	})

	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "cancelled before terraform apply was tried again, and attempt 1 failed")
}

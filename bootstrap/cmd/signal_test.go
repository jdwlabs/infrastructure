//go:build !windows

package cmd

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/terraform"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockingTerraform holds a lock while it applies and prints throughout, as the
// real one does. Interrupted, it prints some more before it writes the state
// and releases the lock, so it must survive printing once nothing reads.
const lockingTerraform = `#!/bin/sh
stop=0
trap 'stop=1' INT
: > lock
n=0
while [ $stop = 0 ] && [ $n -lt 200 ]; do
	echo "still applying" >&2
	: > ready
	sleep 0.05
	n=$((n + 1))
	[ -e finish ] && break
done
i=0
while [ $i -lt 5 ]; do
	echo "finishing $i"
	sleep 0.1
	i=$((i + 1))
done
if [ $stop = 1 ]; then echo interrupted > state; else echo complete > state; fi
rm lock
exit $stop
`

// planningTerraform is a plan that reports what it was doing when interrupted.
const planningTerraform = `#!/bin/sh
trap 'echo "interrupted while refreshing"; exit 1' INT
: > ready
n=0
while [ $n -lt 400 ]; do sleep 0.05; n=$((n + 1)); done
`

// TestApplyHelperProcess is a talops that applies: the commands' signal handling
// around a real run session and Terraform runner.
func TestApplyHelperProcess(t *testing.T) {
	dir := os.Getenv("GO_APPLY_HELPER_DIR")
	if dir == "" {
		return
	}
	ctx, cancel := signalContext()
	defer cancel()
	session, err := logging.NewRunSession(&types.Config{LogDir: filepath.Join(dir, "logs"), LogLevel: "info"})
	if err != nil {
		os.Exit(2)
	}
	runner := terraform.NewRunner(dir, session.Logger)
	runner.SetOutput(session.Console)
	switch os.Getenv("GO_APPLY_HELPER_COMMAND") {
	case "init":
		err = runner.Init(ctx)
	case "plan":
		_, err = runner.Plan(ctx, "plan")
	default:
		err = runner.Apply(ctx, "plan")
	}
	session.Close(err)
	os.Exit(0)
}

// stopApply starts an apply whose stderr is a pipe, lets stop act on it, and
// returns the state Terraform wrote and what the console log holds.
func stopApply(t *testing.T, ignoreHangup bool, stop func(t *testing.T, dir string, pid int, stderr io.Closer)) (state, console string) {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "terraform"), []byte(lockingTerraform), 0755))

	args := []string{os.Args[0], "-test.run=^TestApplyHelperProcess$"}
	if ignoreHangup {
		args = append([]string{"/bin/sh", "-c", `trap '' HUP; exec "$0" "$@"`}, args...)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "GO_APPLY_HELPER_DIR="+dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Its own group, as a shell gives a job, so a signal to it misses this test.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	go func() {
		lines := bufio.NewScanner(stderr)
		for lines.Scan() {
		}
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil
	}, 20*time.Second, 10*time.Millisecond)

	stop(t, dir, cmd.Process.Pid, stderr)

	assert.Eventually(t, func() bool {
		_, lockErr := os.Stat(filepath.Join(dir, "lock"))
		_, stateErr := os.Stat(filepath.Join(dir, "state"))
		return os.IsNotExist(lockErr) && stateErr == nil
	}, 20*time.Second, 20*time.Millisecond, "the state was not written or the lock is still held")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		assert.NoError(t, err, "talops did not end by itself")
	case <-time.After(20 * time.Second):
		t.Fatal("talops did not end")
	}

	written, _ := os.ReadFile(filepath.Join(dir, "state"))
	return strings.TrimSpace(string(written)), consoleLog(t, dir)
}

func consoleLog(t *testing.T, dir string) string {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(dir, "logs", "*", "*", "console.log"))
	require.NoError(t, err)
	require.Len(t, logs, 1)
	logged, err := os.ReadFile(logs[0])
	require.NoError(t, err)
	return string(logged)
}

func TestClosingTheTerminalLetsTerraformFinish(t *testing.T) {
	state, console := stopApply(t, false, func(t *testing.T, _ string, pid int, stderr io.Closer) {
		require.NoError(t, stderr.Close())
		require.NoError(t, syscall.Kill(-pid, syscall.SIGHUP))
	})

	assert.Equal(t, "interrupted", state)
	assert.Contains(t, console, "finishing 4")
	assert.Contains(t, console, "terraform apply was interrupted")
}

func TestClosingTheTerminalLogsHowACapturedCommandEnded(t *testing.T) {
	for _, command := range []string{"init", "plan"} {
		t.Run(command, func(t *testing.T) {
			bin, dir := t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "terraform"), []byte(planningTerraform), 0755))
			cmd := exec.Command(os.Args[0], "-test.run=^TestApplyHelperProcess$")
			cmd.Env = append(os.Environ(), "GO_APPLY_HELPER_DIR="+dir, "GO_APPLY_HELPER_COMMAND="+command,
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			stderr, err := cmd.StderrPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
			require.Eventually(t, func() bool {
				_, err := os.Stat(filepath.Join(dir, "ready"))
				return err == nil
			}, 20*time.Second, 10*time.Millisecond)

			require.NoError(t, stderr.Close())
			require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP))
			require.NoError(t, cmd.Wait())

			logged := consoleLog(t, dir)
			assert.Contains(t, logged, "interrupted while refreshing")
			assert.Contains(t, logged, "terraform "+command+" was interrupted")
		})
	}
}

func TestCtrlCThatAlsoStopsTeeLetsTerraformFinish(t *testing.T) {
	state, console := stopApply(t, false, func(t *testing.T, _ string, pid int, stderr io.Closer) {
		require.NoError(t, stderr.Close())
		require.NoError(t, syscall.Kill(-pid, syscall.SIGINT))
	})

	assert.Equal(t, "interrupted", state)
	assert.Contains(t, console, "finishing 4")
}

// chattyTerraform prints more than a pipe holds before it writes the state.
const chattyTerraform = `#!/bin/sh
stop=0
trap 'stop=1' INT
: > ready
while [ $stop = 0 ]; do sleep 0.05; done
i=0
while [ $i -lt 3000 ]; do
	echo "finishing $i ................................................................"
	i=$((i + 1))
done
echo interrupted > state
exit 1
`

func TestAReaderThatNeverReadsDoesNotStallAStoppedRun(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "terraform"), []byte(chattyTerraform), 0755))
	cmd := exec.Command(os.Args[0], "-test.run=^TestApplyHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_APPLY_HELPER_DIR="+dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Held open and never read.
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stderr.Close() })
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil
	}, 20*time.Second, 10*time.Millisecond)

	require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGINT))

	done := make(chan error, 1)
	go func() {
		state, err := cmd.Process.Wait()
		if err == nil && !state.Success() {
			err = errors.New(state.String())
		}
		done <- err
	}()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("talops did not end")
	}
	assert.FileExists(t, filepath.Join(dir, "state"))
	logged := consoleLog(t, dir)
	assert.Contains(t, logged, "finishing 2999")
	assert.Contains(t, logged, "terraform apply was interrupted")
}

func TestHangupUnderNohupLeavesTheRunGoing(t *testing.T) {
	state, _ := stopApply(t, true, func(t *testing.T, dir string, pid int, _ io.Closer) {
		require.NoError(t, syscall.Kill(-pid, syscall.SIGHUP))
		time.Sleep(500 * time.Millisecond)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "finish"), nil, 0644))
	})

	assert.Equal(t, "complete", state)
}

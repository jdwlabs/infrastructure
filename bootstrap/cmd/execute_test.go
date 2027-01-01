//go:build !windows

package cmd

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExecuteHelperProcess is a talops command that fails.
func TestExecuteHelperProcess(t *testing.T) {
	dir := os.Getenv("GO_EXECUTE_HELPER_DIR")
	if dir == "" {
		return
	}
	os.Args = []string{"talops", "infra", "plan", "--log-level", "error", "--log-dir", filepath.Join(dir, "logs"),
		"--terraform-dir", dir}
	if err := Execute(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// waitingTerraform fails validation, but not before the file "go" is there.
const waitingTerraform = `#!/bin/sh
[ "$1" = validate ] || exit 0
here=$(dirname "$0")
: > "$here/ready"
while [ ! -e "$here/go" ]; do sleep 0.05; done
exit 1
`

// fill writes to a pipe until it takes nothing more.
func fill(t *testing.T, writer *os.File) {
	t.Helper()
	fd := int(writer.Fd())
	require.NoError(t, syscall.SetNonblock(fd, true))
	for _, size := range []int{4096, 1} {
		for {
			if _, err := syscall.Write(fd, make([]byte, size)); err != nil {
				break
			}
		}
	}
	require.NoError(t, syscall.SetNonblock(fd, false))
}

func TestTheSummaryIsWrittenBeforeTheErrorIsPrinted(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "terraform"), []byte(waitingTerraform), 0755))
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = reader.Close(), writer.Close() })

	cmd := exec.Command(os.Args[0], "-test.run=^TestExecuteHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_EXECUTE_HELPER_DIR="+dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Dir = dir
	cmd.Stderr = writer
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	// What comes before the failure is read, and nothing after it.
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = io.Copy(io.Discard, reader)
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(bin, "ready"))
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, reader.SetReadDeadline(time.Now()))
	<-read
	require.NoError(t, reader.SetReadDeadline(time.Time{}))
	fill(t, writer)
	require.NoError(t, writer.Close())
	require.NoError(t, os.WriteFile(filepath.Join(bin, "go"), nil, 0644))

	assert.Eventually(t, func() bool {
		written, _ := filepath.Glob(filepath.Join(dir, "logs", "*", "*", "SUMMARY.txt"))
		return len(written) == 1
	}, 10*time.Second, 20*time.Millisecond, "the summary waits on a pager")

	printed, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Error(t, cmd.Wait())
	assert.Contains(t, string(printed), "Error: ")
}

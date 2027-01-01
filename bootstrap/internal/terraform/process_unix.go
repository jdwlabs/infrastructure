//go:build !windows

package terraform

import (
	"os"
	"os/exec"
	"syscall"
)

// isolate gives Terraform its own process group. A Ctrl-C at the terminal would
// otherwise reach it directly as well as through interrupt, and Terraform
// abandons its work on the second interrupt.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// interrupt signals Terraform alone: its provider plugins must stay up while it
// finishes the operations in flight.
func interrupt(p *os.Process) error {
	return p.Signal(os.Interrupt)
}

// killTree kills whatever is left of Terraform's process group.
func killTree(p *os.Process) {
	_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
}

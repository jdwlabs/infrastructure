package terraform

import (
	"os"
	"os/exec"
)

// A process cannot be sent an interrupt on Windows. A console Ctrl-C reaches
// Terraform by itself, as long as it stays in the console's process group.
func isolate(*exec.Cmd) {}

func interrupt(*os.Process) error { return nil }

func killTree(*os.Process) {}

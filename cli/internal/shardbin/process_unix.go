//go:build !windows

package shardbin

import (
	"os/exec"
	"syscall"
)

// Interrupt both go run and the shard even if a supervisor signals only world.
// go run waits for the shard to finish writing its final snapshot on SIGINT.
func manageShard(cmd *exec.Cmd, serving bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	signal := syscall.SIGKILL
	if serving {
		signal = syscall.SIGINT
	}

	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, signal) }
}

package shardbin

import "os/exec"

// The console delivers Ctrl+C to the process tree.
func manageShard(cmd *exec.Cmd, serving bool) {
	if serving {
		cmd.Cancel = nil
	}
}

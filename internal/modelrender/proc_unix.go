//go:build unix

package modelrender

import (
	"os/exec"
	"syscall"
)

// killGroup makes cmd run in a process group of its own and kills the whole group when the
// context ends, so a shell wrapper does not leave openscad running
func killGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

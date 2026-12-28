//go:build windows

package runner

import "os/exec"

func startPTY(c *exec.Cmd, cols, rows int) (*debugProcess, error) {
	return startPipes(c)
}

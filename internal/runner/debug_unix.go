//go:build !windows

package runner

import (
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

func startPTY(c *exec.Cmd, cols, rows int) (*debugProcess, error) {
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	c.WaitDelay = 5 * time.Second
	ptmx, err := pty.StartWithSize(c, &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
	})
	if err != nil {
		return nil, err
	}
	var killOnce sync.Once
	kill := func() {
		killOnce.Do(func() {
			_ = ptmx.Close()
			if c.Process != nil {
				_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			}
		})
	}
	return &debugProcess{
		stdin:  ptmx,
		stdout: ptmx,
		pty:    true,
		resize: func(cols, rows int) error {
			if cols <= 0 || rows <= 0 {
				return nil
			}
			return pty.Setsize(ptmx, &pty.Winsize{
				Cols: uint16(cols),
				Rows: uint16(rows),
			})
		},
		wait: func() (int, error) {
			return exitCode(c.Wait())
		},
		kill: kill,
	}, nil
}

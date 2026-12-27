//go:build !windows

package runner

import (
	"errors"
	"os"
	"syscall"
)

// lockFile opens path and locks it until it is closed or the process ends. The
// lock isn't passed on to processes that this one starts.
func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	// the last owner may have removed it in between
	have, err1 := f.Stat()
	now, err2 := os.Stat(path)
	if err := errors.Join(err1, err2); err != nil {
		f.Close()
		return nil, err
	}
	if !os.SameFile(have, now) {
		f.Close()
		return nil, errLocked
	}
	return f, nil
}

//go:build !windows

package patient

import (
	"errors"
	"syscall"
)

// pidAlive reports whether a process with the given PID currently exists.
func pidAlive(pid int) bool {
	if pid <= 1 {
		return true
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

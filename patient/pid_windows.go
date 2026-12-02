//go:build windows

package patient

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// pidAlive reports whether a process with the given PID currently exists on Windows.
func pidAlive(pid int) bool {
	if pid <= 1 {
		return true
	}
	out, code, _, err := runCommand(
		context.Background(),
		5*time.Second,
		2048,
		"tasklist",
		"/FI", fmt.Sprintf("PID eq %d", pid),
		"/NH",
	)
	if err != nil || code != 0 {
		return true
	}
	return strings.Contains(out, fmt.Sprintf("%d", pid))
}

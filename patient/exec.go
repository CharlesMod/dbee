package patient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultCmdTimeout     = 15 * time.Second
	defaultMaxOutputBytes = 4096
)

var (
	reServiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@._-]{0,127}$`)
	reUserName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reHostName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$`)
)

// limitedBuffer caps captured stdout/stderr so a noisy command cannot exhaust
// memory or flood a small model's context window.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		return l.buf.Write(p)
	}
	rem := l.limit - l.buf.Len()
	if rem <= 0 {
		l.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = l.buf.Write(p[:rem])
		l.truncated = true
		return len(p), nil
	}
	return l.buf.Write(p)
}

func runCommand(
	ctx context.Context,
	timeout time.Duration,
	maxBytes int,
	name string,
	args ...string,
) (string, int, bool, error) {
	if timeout <= 0 {
		timeout = defaultCmdTimeout
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxOutputBytes
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, name, args...)
	out := &limitedBuffer{limit: maxBytes}
	cmd.Stdout = out
	cmd.Stderr = out

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
			err = nil
		} else {
			exitCode = 1
		}
	}
	return out.buf.String(), exitCode, out.truncated, err
}

// ValidServiceName enforces a strict allowlist for systemd/launchd/Windows service names.
func ValidServiceName(name string) bool {
	if !reServiceName.MatchString(name) {
		return false
	}
	if strings.Contains(name, "..") || strings.HasPrefix(name, "-") {
		return false
	}
	return true
}

// ValidPID parses a positive user process ID (> 1; PID 0 and PID 1 are refused).
func ValidPID(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 1 || n > 4194304 {
		return 0, false
	}
	return n, true
}

// ValidHost validates a hostname or IP literal without whitespace, options, or shell chars.
func ValidHost(host string) bool {
	if !reHostName.MatchString(host) {
		return false
	}
	if strings.HasPrefix(host, "-") || strings.Contains(host, "..") {
		return false
	}
	return true
}

// ValidUser validates an SSH username without leading dashes or shell chars.
func ValidUser(user string) bool {
	return reUserName.MatchString(user)
}

// ValidSafeStaleFilePath verifies that p is an absolute, clean path inside one
// of allowedRoots with a .pid or .lock suffix, never a symlink escaping the root.
func ValidSafeStaleFilePath(p string, allowedRoots []string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("path is required")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be absolute", p)
	}
	clean := filepath.Clean(p)
	if strings.Contains(clean, "..") {
		return "", fmt.Errorf("path %q contains parent traversal", p)
	}
	lower := strings.ToLower(filepath.Base(clean))
	if !strings.HasSuffix(lower, ".pid") && !strings.HasSuffix(lower, ".lock") {
		return "", fmt.Errorf("path %q must end with .pid or .lock", clean)
	}

	inRoot := false
	for _, root := range allowedRoots {
		if root == "" {
			continue
		}
		rc := filepath.Clean(root)
		rel, err := filepath.Rel(rc, clean)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			inRoot = true
			break
		}
	}
	if !inRoot {
		return "", fmt.Errorf("path %q is outside allowed temporary roots", clean)
	}

	fi, err := os.Lstat(clean)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("refusing symlink %q", clean)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("refusing non-regular file %q", clean)
	}
	return clean, nil
}

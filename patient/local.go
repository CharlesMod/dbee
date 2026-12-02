package patient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/CharlesMod/DBee/doctor"
)

var (
	_ doctor.Patient = (*Local)(nil)
	_ doctor.Patient = (*SSH)(nil)
	_ doctor.Gate    = (*PolicyGate)(nil)
	_ doctor.Watcher = (*JournalWatcher)(nil)
	_ doctor.Watcher = (*LogWatcher)(nil)
	_ doctor.Probe   = (*EndpointProbe)(nil)
)

// Local inspects and treats the local operating system using narrow, argv-only
// commands (no shell interpolation) and Go standard library readers where possible.
type Local struct {
	HostID           string
	CmdTimeout       time.Duration
	MaxOutputBytes   int
	AllowedServices  []string
	AllowedTempRoots []string
	WatchService     string
	HealthURL        string
}

// ID returns this host's stable identifier.
func (l *Local) ID() string {
	if l.HostID != "" {
		return l.HostID
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "local"
}

// Platform returns the local OS name.
func (l *Local) Platform() string {
	return runtime.GOOS
}

func (l *Local) timeout() time.Duration {
	if l.CmdTimeout > 0 {
		return l.CmdTimeout
	}
	return defaultCmdTimeout
}

func (l *Local) maxBytes() int {
	if l.MaxOutputBytes > 0 {
		return l.MaxOutputBytes
	}
	return defaultMaxOutputBytes
}

func (l *Local) tempRoots() []string {
	if len(l.AllowedTempRoots) > 0 {
		return l.AllowedTempRoots
	}
	roots := []string{os.TempDir()}
	if runtime.GOOS != "windows" {
		roots = append(roots, "/run", "/var/run", "/tmp")
	}
	return roots
}

// Looks returns the narrow read-only inspections available on this host.
func (l *Local) Looks() []doctor.ActSpec {
	return []doctor.ActSpec{
		{
			ID:      "disk_free",
			Summary: "Show mounted filesystem disk usage and available space.",
			Tier:    doctor.TierFree,
		},
		{
			ID:      "memory_load",
			Summary: "Show memory availability and system load averages.",
			Tier:    doctor.TierFree,
		},
		{
			ID:      "open_fds",
			Summary: "Count open file descriptors for a given PID (defaults to current host summary).",
			Tier:    doctor.TierFree,
			Params: []doctor.ParamSpec{
				{Name: "pid", Description: "Numeric process ID (> 1) to inspect"},
			},
		},
		{
			ID:      "listening_ports",
			Summary: "List TCP/UDP listening sockets and owning processes.",
			Tier:    doctor.TierFree,
		},
		{
			ID:      "process_list",
			Summary: "List top running processes with PID, CPU, memory, and state.",
			Tier:    doctor.TierFree,
		},
		{
			ID:      "service_status",
			Summary: "Inspect the status of a named system service.",
			Tier:    doctor.TierFree,
			Params: []doctor.ParamSpec{
				{Name: "service", Description: "Exact service unit or name", Required: true},
			},
		},
		{
			ID:      "service_logs",
			Summary: "Read recent bounded log lines for a named system service.",
			Tier:    doctor.TierFree,
			Params: []doctor.ParamSpec{
				{Name: "service", Description: "Exact service unit or name", Required: true},
				{Name: "lines", Description: "Number of recent lines (1-100, default 40)"},
			},
		},
	}
}

// Cures returns the safe, bounded reversible remedies available on this host.
func (l *Local) Cures() []doctor.ActSpec {
	return []doctor.ActSpec{
		{
			ID:         "service_restart",
			Summary:    "Restart a validated system service and record an undo handle.",
			Tier:       doctor.TierReversible,
			Reversible: true,
			Params: []doctor.ParamSpec{
				{Name: "service", Description: "Exact service unit or name", Required: true},
			},
		},
		{
			ID:         "clear_stale_pid",
			Summary:    "Back up and remove a stale .pid/.lock file in an allowed temp/run root after verifying its PID is dead.",
			Tier:       doctor.TierReversible,
			Reversible: true,
			Params: []doctor.ParamSpec{
				{Name: "path", Description: "Absolute path to stale .pid or .lock file", Required: true},
			},
		},
	}
}

// CheckHealth performs an objective health reading for sig.
func (l *Local) CheckHealth(ctx context.Context, sig doctor.Signal) (doctor.Health, error) {
	now := time.Now().UTC()

	if l.HealthURL != "" {
		return checkHTTPHealth(ctx, l.HealthURL, l.timeout(), l.maxBytes())
	}

	svc := l.WatchService
	if svc == "" && strings.HasPrefix(sig.FaultKey, "unit:") {
		svc = strings.TrimPrefix(sig.FaultKey, "unit:")
	}
	if svc != "" {
		if !ValidServiceName(svc) {
			return doctor.Health{
				Healthy:   false,
				Summary:   fmt.Sprintf("invalid service name %q", svc),
				ExitCode:  2,
				CheckedAt: now,
			}, nil
		}
		return l.checkServiceHealth(ctx, svc)
	}

	if sig.Kind == "disk_full" || strings.HasPrefix(sig.FaultKey, "disk:") {
		res, err := l.lookDiskFree(ctx)
		if err != nil {
			return doctor.Health{}, err
		}
		full := strings.Contains(res.Output, "100%")
		summary := "filesystems have available space"
		code := 0
		if full {
			summary = "one or more filesystems report 100% usage"
			code = 1
		}
		return doctor.Health{
			Healthy:   !full && res.ExitCode == 0,
			Summary:   summary,
			Details:   res.Output,
			ExitCode:  code,
			CheckedAt: now,
		}, nil
	}

	// Generic host check: verify disk_free succeeds and no filesystem is at 100%.
	res, err := l.lookDiskFree(ctx)
	if err != nil {
		return doctor.Health{}, err
	}
	full := strings.Contains(res.Output, "100%")
	if full {
		return doctor.Health{
			Healthy:   false,
			Summary:   "filesystem at 100% capacity",
			Details:   res.Output,
			ExitCode:  1,
			CheckedAt: now,
		}, nil
	}
	return doctor.Health{
		Healthy:   res.ExitCode == 0,
		Summary:   "basic local host checks passed",
		Details:   res.Output,
		ExitCode:  res.ExitCode,
		CheckedAt: now,
	}, nil
}

// RunLook executes one declared read-only look.
func (l *Local) RunLook(ctx context.Context, call doctor.ActCall) (doctor.ActResult, error) {
	switch call.ActID {
	case "disk_free":
		return l.lookDiskFree(ctx)
	case "memory_load":
		return l.lookMemoryLoad(ctx)
	case "open_fds":
		return l.lookOpenFDs(ctx, call.Args["pid"])
	case "listening_ports":
		return l.lookListeningPorts(ctx)
	case "process_list":
		return l.lookProcessList(ctx)
	case "service_status":
		return l.lookServiceStatus(ctx, call.Args["service"])
	case "service_logs":
		return l.lookServiceLogs(ctx, call.Args["service"], call.Args["lines"])
	default:
		return doctor.ActResult{}, fmt.Errorf("local: unknown look %q", call.ActID)
	}
}

// RunCure executes one declared reversible cure and returns its undo handle.
func (l *Local) RunCure(ctx context.Context, call doctor.ActCall) (doctor.ActResult, error) {
	switch call.ActID {
	case "service_restart":
		return l.cureServiceRestart(ctx, call.Args["service"])
	case "clear_stale_pid":
		return l.cureClearStalePID(ctx, call.Args["path"])
	default:
		return doctor.ActResult{}, fmt.Errorf("local: unknown cure %q", call.ActID)
	}
}

func (l *Local) lookDiskFree(ctx context.Context) (doctor.ActResult, error) {
	switch runtime.GOOS {
	case "windows":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "wmic", "logicaldisk", "get", "caption,freespace,size")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	default:
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "df", "-hP")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	}
}

func (l *Local) lookMemoryLoad(ctx context.Context) (doctor.ActResult, error) {
	switch runtime.GOOS {
	case "linux":
		var b strings.Builder
		if load, err := os.ReadFile("/proc/loadavg"); err == nil {
			b.WriteString("loadavg: ")
			b.WriteString(strings.TrimSpace(string(load)))
			b.WriteByte('\n')
		}
		if mem, err := os.ReadFile("/proc/meminfo"); err == nil {
			lines := strings.Split(string(mem), "\n")
			for _, ln := range lines {
				if strings.HasPrefix(ln, "MemTotal:") ||
					strings.HasPrefix(ln, "MemFree:") ||
					strings.HasPrefix(ln, "MemAvailable:") ||
					strings.HasPrefix(ln, "SwapTotal:") ||
					strings.HasPrefix(ln, "SwapFree:") {
					b.WriteString(ln)
					b.WriteByte('\n')
				}
			}
		}
		if b.Len() > 0 {
			return doctor.ActResult{ExitCode: 0, Output: b.String()}, nil
		}
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "free", "-m")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	case "darwin":
		out1, code1, trunc1, err1 := runCommand(ctx, l.timeout(), l.maxBytes()/2, "sysctl", "-n", "vm.loadavg")
		out2, code2, trunc2, err2 := runCommand(ctx, l.timeout(), l.maxBytes()/2, "vm_stat")
		if err1 != nil && err2 != nil {
			return doctor.ActResult{}, err1
		}
		code := code1
		if code == 0 {
			code = code2
		}
		return doctor.ActResult{
			ExitCode:  code,
			Output:    "loadavg: " + strings.TrimSpace(out1) + "\n" + out2,
			Truncated: trunc1 || trunc2,
		}, nil
	default:
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "wmic", "OS", "get", "FreePhysicalMemory,TotalVisibleMemorySize")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	}
}

func (l *Local) lookOpenFDs(ctx context.Context, pidStr string) (doctor.ActResult, error) {
	if strings.TrimSpace(pidStr) == "" {
		if runtime.GOOS == "linux" {
			data, err := os.ReadFile("/proc/sys/fs/file-nr")
			if err == nil {
				return doctor.ActResult{
					ExitCode: 0,
					Output:   "kernel file-nr (allocated free max): " + strings.TrimSpace(string(data)),
				}, nil
			}
		}
		return doctor.ActResult{ExitCode: 0, Output: "pass pid=<num> to inspect open descriptors for a specific process"}, nil
	}

	pid, ok := ValidPID(pidStr)
	if !ok {
		return doctor.ActResult{}, fmt.Errorf("invalid pid %q", pidStr)
	}
	if runtime.GOOS == "linux" {
		entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
		if err != nil {
			return doctor.ActResult{ExitCode: 1, Output: err.Error()}, nil
		}
		return doctor.ActResult{
			ExitCode: 0,
			Output:   fmt.Sprintf("pid %d open_fds=%d", pid, len(entries)),
		}, nil
	}
	out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "lsof", "-nP", "-p", strconv.Itoa(pid))
	return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
}

func (l *Local) lookListeningPorts(ctx context.Context) (doctor.ActResult, error) {
	switch runtime.GOOS {
	case "linux":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "ss", "-tulpn")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	case "darwin":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "lsof", "-iTCP", "-sTCP:LISTEN", "-nP")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	default:
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "netstat", "-ano")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	}
}

func (l *Local) lookProcessList(ctx context.Context) (doctor.ActResult, error) {
	switch runtime.GOOS {
	case "linux":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "ps", "-eo", "pid,ppid,user,%cpu,%mem,stat,comm", "--sort=-%mem")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	case "darwin":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "ps", "-axo", "pid,ppid,user,%cpu,%mem,stat,comm")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	default:
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "tasklist")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	}
}

func (l *Local) lookServiceStatus(ctx context.Context, svc string) (doctor.ActResult, error) {
	if !ValidServiceName(svc) {
		return doctor.ActResult{}, fmt.Errorf("invalid service name %q", svc)
	}
	switch runtime.GOOS {
	case "linux":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "systemctl", "status", "--no-pager", "--", svc)
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{"service:" + svc}}, err
	case "darwin":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "launchctl", "list", svc)
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{"service:" + svc}}, err
	default:
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "sc", "query", svc)
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{"service:" + svc}}, err
	}
}

func (l *Local) lookServiceLogs(ctx context.Context, svc, linesStr string) (doctor.ActResult, error) {
	if !ValidServiceName(svc) {
		return doctor.ActResult{}, fmt.Errorf("invalid service name %q", svc)
	}
	lines := 40
	if strings.TrimSpace(linesStr) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(linesStr)); err == nil && n >= 1 && n <= 100 {
			lines = n
		}
	}
	switch runtime.GOOS {
	case "linux":
		out, code, trunc, err := runCommand(
			ctx, l.timeout(), l.maxBytes(),
			"journalctl", "-u", svc, "-n", strconv.Itoa(lines), "--no-pager",
		)
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{"service:" + svc}}, err
	case "darwin":
		out, code, trunc, err := runCommand(
			ctx, l.timeout(), l.maxBytes(),
			"log", "show", "--last", "10m", "--style", "compact", "--predicate", fmt.Sprintf(`process == "%s"`, svc),
		)
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{"service:" + svc}}, err
	default:
		out, code, trunc, err := runCommand(
			ctx, l.timeout(), l.maxBytes(),
			"wevtutil", "qe", "System", "/c:"+strconv.Itoa(lines), "/rd:true", "/f:text",
		)
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{"service:" + svc}}, err
	}
}

func (l *Local) checkServiceHealth(ctx context.Context, svc string) (doctor.Health, error) {
	now := time.Now().UTC()
	switch runtime.GOOS {
	case "linux":
		out, code, _, err := runCommand(ctx, l.timeout(), l.maxBytes(), "systemctl", "is-active", "--", svc)
		if err != nil {
			return doctor.Health{}, err
		}
		state := strings.TrimSpace(out)
		healthy := code == 0 && state == "active"
		return doctor.Health{
			Healthy:   healthy,
			Summary:   fmt.Sprintf("service %s state: %s", svc, state),
			Details:   out,
			ExitCode:  code,
			CheckedAt: now,
		}, nil
	case "darwin":
		out, code, _, err := runCommand(ctx, l.timeout(), l.maxBytes(), "launchctl", "list", svc)
		if err != nil {
			return doctor.Health{}, err
		}
		healthy := code == 0 && !strings.Contains(out, `"LastExitStatus" = 1;`)
		return doctor.Health{
			Healthy:   healthy,
			Summary:   fmt.Sprintf("launchctl service %s exit=%d", svc, code),
			Details:   out,
			ExitCode:  code,
			CheckedAt: now,
		}, nil
	default:
		out, code, _, err := runCommand(ctx, l.timeout(), l.maxBytes(), "sc", "query", svc)
		if err != nil {
			return doctor.Health{}, err
		}
		healthy := code == 0 && strings.Contains(out, "RUNNING")
		return doctor.Health{
			Healthy:   healthy,
			Summary:   fmt.Sprintf("windows service %s running=%t", svc, healthy),
			Details:   out,
			ExitCode:  code,
			CheckedAt: now,
		}, nil
	}
}

func (l *Local) serviceAllowed(svc string) bool {
	if len(l.AllowedServices) == 0 {
		return true
	}
	for _, a := range l.AllowedServices {
		if a == svc {
			return true
		}
	}
	return false
}

func (l *Local) cureServiceRestart(ctx context.Context, svc string) (doctor.ActResult, error) {
	if !ValidServiceName(svc) {
		return doctor.ActResult{}, fmt.Errorf("invalid service name %q", svc)
	}
	if !l.serviceAllowed(svc) {
		return doctor.ActResult{}, fmt.Errorf("service %q is not in AllowedServices", svc)
	}

	prior, _ := l.checkServiceHealth(ctx, svc)
	wasActive := prior.Healthy

	switch runtime.GOOS {
	case "linux":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "systemctl", "restart", "--", svc)
		undoSummary := fmt.Sprintf("systemctl stop -- %s (if service was previously inactive)", svc)
		var undo func(context.Context) error
		if !wasActive {
			undo = func(uCtx context.Context) error {
				_, uCode, _, uErr := runCommand(uCtx, l.timeout(), 1024, "systemctl", "stop", "--", svc)
				if uErr != nil {
					return uErr
				}
				if uCode != 0 {
					return fmt.Errorf("systemctl stop exited %d", uCode)
				}
				return nil
			}
		} else {
			undoSummary = fmt.Sprintf("service %s was previously active; no stop rollback needed", svc)
		}
		return doctor.ActResult{
			ExitCode:    code,
			Output:      out,
			Truncated:   trunc,
			Touches:     []string{"service:" + svc},
			UndoSummary: undoSummary,
			Undo:        undo,
		}, err

	case "darwin":
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "launchctl", "kickstart", "-k", svc)
		return doctor.ActResult{
			ExitCode:    code,
			Output:      out,
			Truncated:   trunc,
			Touches:     []string{"service:" + svc},
			UndoSummary: "launchd manages restart state for " + svc,
		}, err

	default:
		_, _, _, _ = runCommand(ctx, l.timeout(), l.maxBytes(), "sc", "stop", svc)
		out, code, trunc, err := runCommand(ctx, l.timeout(), l.maxBytes(), "sc", "start", svc)
		var undo func(context.Context) error
		if !wasActive {
			undo = func(uCtx context.Context) error {
				_, _, _, uErr := runCommand(uCtx, l.timeout(), 1024, "sc", "stop", svc)
				return uErr
			}
		}
		return doctor.ActResult{
			ExitCode:    code,
			Output:      out,
			Truncated:   trunc,
			Touches:     []string{"service:" + svc},
			UndoSummary: "sc stop " + svc + " if previously inactive",
			Undo:        undo,
		}, err
	}
}

func (l *Local) cureClearStalePID(_ context.Context, rawPath string) (doctor.ActResult, error) {
	clean, err := ValidSafeStaleFilePath(rawPath, l.tempRoots())
	if err != nil {
		return doctor.ActResult{}, err
	}

	raw, err := os.ReadFile(clean)
	if err != nil {
		return doctor.ActResult{}, err
	}
	if len(raw) > 256 {
		return doctor.ActResult{}, fmt.Errorf("refusing to clear %q: file size %d exceeds stale PID/lock safety cap", clean, len(raw))
	}

	text := strings.TrimSpace(string(raw))
	if text != "" {
		firstField := strings.Fields(text)[0]
		if pid, ok := ValidPID(firstField); ok && pidAlive(pid) {
			return doctor.ActResult{}, fmt.Errorf("refusing to remove %q: PID %d is still running", clean, pid)
		}
	}

	// Write backup before removing the file so Undo can restore it atomically.
	backupPath := filepath.Join(filepath.Dir(clean), "."+filepath.Base(clean)+".dbee-backup")
	if err := os.WriteFile(backupPath, raw, 0o600); err != nil {
		return doctor.ActResult{}, fmt.Errorf("creating backup before removal: %w", err)
	}
	if err := os.Remove(clean); err != nil {
		_ = os.Remove(backupPath)
		return doctor.ActResult{}, err
	}

	undo := func(_ context.Context) error {
		if _, statErr := os.Stat(backupPath); statErr != nil {
			return errors.New("backup file no longer present")
		}
		return os.Rename(backupPath, clean)
	}

	return doctor.ActResult{
		ExitCode:    0,
		Output:      fmt.Sprintf("backed up %s -> %s and removed stale lock/PID file", clean, backupPath),
		Touches:     []string{clean},
		UndoSummary: fmt.Sprintf("restore %s from %s", clean, backupPath),
		Undo:        undo,
	}, nil
}

func checkHTTPHealth(ctx context.Context, url string, timeout time.Duration, maxBytes int) (doctor.Health, error) {
	now := time.Now().UTC()
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return doctor.Health{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return doctor.Health{
			Healthy:   false,
			Summary:   fmt.Sprintf("HTTP probe failed for %s: %v", url, err),
			ExitCode:  1,
			CheckedAt: now,
		}, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)))
	healthy := resp.StatusCode >= 200 && resp.StatusCode < 300
	code := 0
	if !healthy {
		code = 1
	}
	return doctor.Health{
		Healthy:   healthy,
		Summary:   fmt.Sprintf("HTTP %d from %s", resp.StatusCode, url),
		Details:   string(body),
		ExitCode:  code,
		CheckedAt: now,
	}, nil
}

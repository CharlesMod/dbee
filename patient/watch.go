package patient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/CharlesMod/DBee/doctor"
)

var (
	reUnitFailed = regexp.MustCompile(`(?:Failed to start|entered failed state|Failed with result|Main process exited, code=(?:exited|killed), status=[1-9])`)
	reUnitName   = regexp.MustCompile(`\b([A-Za-z0-9@._-]+\.service)\b`)
	reOOMLine    = regexp.MustCompile(`(?:Out of memory: Killed process|oom-kill:|OOM killed)`)
)

// JournalWatcher follows systemd's journal stream (event-driven, zero polling)
// and emits Signals when a unit fails or an OOM kill occurs.
type JournalWatcher struct {
	Target  string
	Service string // optional filter for one unit
}

// Name identifies this watcher.
func (w *JournalWatcher) Name() string {
	return "journald"
}

// Watch streams journald JSON events until ctx is cancelled.
func (w *JournalWatcher) Watch(ctx context.Context, out chan<- doctor.Signal) error {
	args := []string{"-f", "-o", "json", "--no-pager", "-n", "0"}
	if w.Service != "" {
		if !ValidServiceName(w.Service) {
			return fmt.Errorf("journald: invalid service name %q", w.Service)
		}
		args = append(args, "-u", w.Service)
	}

	cmd := exec.CommandContext(ctx, "journalctl", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		msg := journalString(entry["MESSAGE"])
		if msg == "" {
			continue
		}
		unit := journalString(entry["UNIT"])
		if unit == "" {
			unit = journalString(entry["_SYSTEMD_UNIT"])
		}

		var sig *doctor.Signal
		now := time.Now().UTC()
		if reOOMLine.MatchString(msg) {
			subj := matchUnit(msg, unit)
			if subj == "" {
				subj = "kernel"
			}
			sig = &doctor.Signal{
				Target:   w.Target,
				FaultKey: "oom:" + subj,
				Kind:     "oom",
				Summary:  fmt.Sprintf("OOM kill observed for %s", subj),
				Evidence: msg,
				At:       now,
			}
		} else if reUnitFailed.MatchString(msg) {
			subj := matchUnit(msg, unit)
			if subj == "" {
				subj = w.Service
			}
			if subj == "" {
				subj = "unknown"
			}
			sig = &doctor.Signal{
				Target:   w.Target,
				FaultKey: "unit:" + strings.TrimSuffix(subj, ".service"),
				Kind:     "unit_failed",
				Summary:  fmt.Sprintf("unit %s failed", subj),
				Evidence: msg,
				At:       now,
			}
		}

		if sig != nil {
			select {
			case out <- *sig:
			case <-ctx.Done():
				_ = cmd.Wait()
				return ctx.Err()
			}
		}
	}

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return waitErr
}

// LogWatcher follows a plain log file via tail -F (event-driven across rotations)
// and emits Signals for lines matching Pattern.
type LogWatcher struct {
	Target  string
	Path    string
	Pattern string
}

// Name identifies this watcher.
func (w *LogWatcher) Name() string {
	return "log:" + w.Path
}

// Watch tails Path from its end and emits Signals when lines match Pattern.
func (w *LogWatcher) Watch(ctx context.Context, out chan<- doctor.Signal) error {
	pat := w.Pattern
	if pat == "" {
		pat = `(?i)\b(error|fatal|panic|crit|no space left)\b`
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, "tail", "-F", "-n", "0", "--", w.Path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !re.MatchString(line) {
			continue
		}
		sig := doctor.Signal{
			Target:   w.Target,
			FaultKey: "log:" + w.Path,
			Kind:     "log_match",
			Summary:  fmt.Sprintf("matching error line in %s", w.Path),
			Evidence: line,
			At:       time.Now().UTC(),
		}
		select {
		case out <- sig:
		case <-ctx.Done():
			_ = cmd.Wait()
			return ctx.Err()
		}
	}

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return waitErr
}

// EndpointProbe is a caller-triggered HTTP health Probe (zero background polling).
type EndpointProbe struct {
	Target  string
	URL     string
	Timeout time.Duration
}

// Name identifies this probe.
func (p *EndpointProbe) Name() string {
	return "http:" + p.URL
}

// Check executes one bounded HTTP GET and returns a Signal if the endpoint is unhealthy.
func (p *EndpointProbe) Check(ctx context.Context) ([]doctor.Signal, error) {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	h, err := checkHTTPHealth(ctx, p.URL, timeout, 1024)
	if err != nil {
		return nil, err
	}
	if h.Healthy {
		return nil, nil
	}
	return []doctor.Signal{{
		Target:   p.Target,
		FaultKey: "endpoint:" + p.URL,
		Kind:     "endpoint_down",
		Summary:  h.Summary,
		Evidence: h.Details,
		At:       h.CheckedAt,
	}}, nil
}

func journalString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		buf := make([]byte, 0, len(x))
		for _, item := range x {
			if f, ok := item.(float64); ok {
				buf = append(buf, byte(f))
			}
		}
		return string(buf)
	default:
		return ""
	}
}

func matchUnit(msg, fallback string) string {
	if m := reUnitName.FindStringSubmatch(msg); len(m) == 2 {
		return m[1]
	}
	if m := reUnitName.FindStringSubmatch(fallback); len(m) == 2 {
		return m[1]
	}
	return fallback
}

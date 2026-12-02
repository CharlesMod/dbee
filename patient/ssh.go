package patient

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/CharlesMod/DBee/doctor"
)

// SSH inspects and treats a remote POSIX host over OpenSSH with strict option
// hardening (BatchMode=yes, StrictHostKeyChecking=yes, "--" target terminator,
// and allowlist-only parameter validation so no shell metacharacters can cross
// the SSH boundary).
type SSH struct {
	Host            string
	User            string
	Port            int
	IdentityFile    string
	KnownHostsFile  string
	AllowedServices []string
	WatchService    string
	CmdTimeout      time.Duration
	MaxOutputBytes  int
}

// ID returns the remote host identity.
func (s *SSH) ID() string {
	if s.User != "" {
		return s.User + "@" + s.Host
	}
	return s.Host
}

// Platform returns the remote platform tag.
func (s *SSH) Platform() string {
	return "ssh-linux"
}

func (s *SSH) timeout() time.Duration {
	if s.CmdTimeout > 0 {
		return s.CmdTimeout
	}
	return defaultCmdTimeout
}

func (s *SSH) maxBytes() int {
	if s.MaxOutputBytes > 0 {
		return s.MaxOutputBytes
	}
	return defaultMaxOutputBytes
}

func (s *SSH) validateTarget() (string, error) {
	if !ValidHost(s.Host) {
		return "", fmt.Errorf("ssh: invalid host %q", s.Host)
	}
	if s.User != "" && !ValidUser(s.User) {
		return "", fmt.Errorf("ssh: invalid user %q", s.User)
	}
	if s.Port < 0 || s.Port > 65535 {
		return "", fmt.Errorf("ssh: invalid port %d", s.Port)
	}
	if s.User != "" {
		return s.User + "@" + s.Host, nil
	}
	return s.Host, nil
}

func (s *SSH) runRemote(ctx context.Context, remoteArgs ...string) (string, int, bool, error) {
	target, err := s.validateTarget()
	if err != nil {
		return "", 1, false, err
	}

	args := []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ConnectTimeout=8",
	}
	if s.Port > 0 {
		args = append(args, "-p", strconv.Itoa(s.Port))
	}
	if s.IdentityFile != "" {
		args = append(args, "-i", s.IdentityFile)
	}
	if s.KnownHostsFile != "" {
		args = append(args, "-o", "UserKnownHostsFile="+s.KnownHostsFile)
	}
	// "--" ensures target can never be parsed as an ssh option.
	args = append(args, "--", target)
	args = append(args, remoteArgs...)

	return runCommand(ctx, s.timeout(), s.maxBytes(), "ssh", args...)
}

// Looks returns the read-only inspections supported over SSH.
func (s *SSH) Looks() []doctor.ActSpec {
	return []doctor.ActSpec{
		{ID: "disk_free", Summary: "Show remote filesystem disk usage.", Tier: doctor.TierFree},
		{ID: "memory_load", Summary: "Show remote memory and load average.", Tier: doctor.TierFree},
		{ID: "listening_ports", Summary: "List remote listening sockets.", Tier: doctor.TierFree},
		{ID: "process_list", Summary: "List top remote processes.", Tier: doctor.TierFree},
		{
			ID:      "service_status",
			Summary: "Inspect systemd status of a named remote service.",
			Tier:    doctor.TierFree,
			Params:  []doctor.ParamSpec{{Name: "service", Description: "Exact service unit name", Required: true}},
		},
		{
			ID:      "service_logs",
			Summary: "Read recent bounded journal lines for a named remote service.",
			Tier:    doctor.TierFree,
			Params: []doctor.ParamSpec{
				{Name: "service", Description: "Exact service unit name", Required: true},
				{Name: "lines", Description: "Recent line count (1-100, default 40)"},
			},
		},
	}
}

// Cures returns the reversible remedies supported over SSH.
func (s *SSH) Cures() []doctor.ActSpec {
	return []doctor.ActSpec{
		{
			ID:         "service_restart",
			Summary:    "Restart a validated remote systemd service with an undo handle.",
			Tier:       doctor.TierReversible,
			Reversible: true,
			Params:     []doctor.ParamSpec{{Name: "service", Description: "Exact service unit name", Required: true}},
		},
	}
}

// CheckHealth checks the target remote service or basic remote filesystem health.
func (s *SSH) CheckHealth(ctx context.Context, sig doctor.Signal) (doctor.Health, error) {
	now := time.Now().UTC()
	svc := s.WatchService
	if svc == "" && strings.HasPrefix(sig.FaultKey, "unit:") {
		svc = strings.TrimPrefix(sig.FaultKey, "unit:")
	}
	if svc != "" {
		if !ValidServiceName(svc) {
			return doctor.Health{Healthy: false, Summary: fmt.Sprintf("invalid service name %q", svc), ExitCode: 2, CheckedAt: now}, nil
		}
		out, code, _, err := s.runRemote(ctx, "systemctl", "is-active", "--", svc)
		if err != nil {
			return doctor.Health{}, err
		}
		state := strings.TrimSpace(out)
		return doctor.Health{
			Healthy:   code == 0 && state == "active",
			Summary:   fmt.Sprintf("remote service %s state: %s", svc, state),
			Details:   out,
			ExitCode:  code,
			CheckedAt: now,
		}, nil
	}

	out, code, _, err := s.runRemote(ctx, "df", "-hP")
	if err != nil {
		return doctor.Health{}, err
	}
	full := strings.Contains(out, "100%")
	return doctor.Health{
		Healthy:   code == 0 && !full,
		Summary:   fmt.Sprintf("remote df exit=%d full=%t", code, full),
		Details:   out,
		ExitCode:  code,
		CheckedAt: now,
	}, nil
}

// RunLook executes one declared read-only remote command.
func (s *SSH) RunLook(ctx context.Context, call doctor.ActCall) (doctor.ActResult, error) {
	switch call.ActID {
	case "disk_free":
		out, code, trunc, err := s.runRemote(ctx, "df", "-hP")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	case "memory_load":
		out, code, trunc, err := s.runRemote(ctx, "free", "-m")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	case "listening_ports":
		out, code, trunc, err := s.runRemote(ctx, "ss", "-tulpn")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	case "process_list":
		out, code, trunc, err := s.runRemote(ctx, "ps", "-eo", "pid,ppid,user,%cpu,%mem,stat,comm", "--sort=-%mem")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc}, err
	case "service_status":
		svc := call.Args["service"]
		if !ValidServiceName(svc) {
			return doctor.ActResult{}, fmt.Errorf("ssh: invalid service name %q", svc)
		}
		out, code, trunc, err := s.runRemote(ctx, "systemctl", "status", "--no-pager", "--", svc)
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{s.ID() + ":" + svc}}, err
	case "service_logs":
		svc := call.Args["service"]
		if !ValidServiceName(svc) {
			return doctor.ActResult{}, fmt.Errorf("ssh: invalid service name %q", svc)
		}
		lines := 40
		if n, err := strconv.Atoi(strings.TrimSpace(call.Args["lines"])); err == nil && n >= 1 && n <= 100 {
			lines = n
		}
		out, code, trunc, err := s.runRemote(ctx, "journalctl", "-u", svc, "-n", strconv.Itoa(lines), "--no-pager")
		return doctor.ActResult{ExitCode: code, Output: out, Truncated: trunc, Touches: []string{s.ID() + ":" + svc}}, err
	default:
		return doctor.ActResult{}, fmt.Errorf("ssh: unknown look %q", call.ActID)
	}
}

// RunCure executes one declared remote reversible cure.
func (s *SSH) RunCure(ctx context.Context, call doctor.ActCall) (doctor.ActResult, error) {
	if call.ActID != "service_restart" {
		return doctor.ActResult{}, fmt.Errorf("ssh: unknown cure %q", call.ActID)
	}
	svc := call.Args["service"]
	if !ValidServiceName(svc) {
		return doctor.ActResult{}, fmt.Errorf("ssh: invalid service name %q", svc)
	}
	if len(s.AllowedServices) > 0 {
		allowed := false
		for _, a := range s.AllowedServices {
			if a == svc {
				allowed = true
				break
			}
		}
		if !allowed {
			return doctor.ActResult{}, fmt.Errorf("ssh: service %q is not in AllowedServices", svc)
		}
	}

	priorOut, priorCode, _, _ := s.runRemote(ctx, "systemctl", "is-active", "--", svc)
	wasActive := priorCode == 0 && strings.TrimSpace(priorOut) == "active"

	out, code, trunc, err := s.runRemote(ctx, "systemctl", "restart", "--", svc)
	var undo func(context.Context) error
	undoSummary := fmt.Sprintf("remote service %s was active prior to restart", svc)
	if !wasActive {
		undoSummary = fmt.Sprintf("systemctl stop -- %s on %s", svc, s.ID())
		undo = func(uCtx context.Context) error {
			_, uCode, _, uErr := s.runRemote(uCtx, "systemctl", "stop", "--", svc)
			if uErr != nil {
				return uErr
			}
			if uCode != 0 {
				return fmt.Errorf("remote systemctl stop exited %d", uCode)
			}
			return nil
		}
	}
	return doctor.ActResult{
		ExitCode:    code,
		Output:      out,
		Truncated:   trunc,
		Touches:     []string{s.ID() + ":" + svc},
		UndoSummary: undoSummary,
		Undo:        undo,
	}, err
}

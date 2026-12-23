package doctor

import (
	"fmt"
	"slices"
	"time"
)

const (
	eosWarnWindowDays      = 90
	longUptimeDays         = 30
	highSwapMiB            = 2048
	dnsWarnThreshold       = time.Second
	dnsProxyFailThreshold  = 2 * time.Second
	severityOK             = "ok"
	severityWarn           = "warn"
	severityFail           = "fail"
	severityInsufficientEv = "insufficient_evidence"

	catRemoteDesktop = "remote_desktop"
	catGrant         = "grant"
	catAgentCeiling  = "agent_ceiling"
	catDNSLatency    = "dns_latency"
	hintRebootWindow = "schedule a coordinated reboot window using wskit doctor reboot-plan"
)

// LifecycleResult captures the AC-2 90-day OS end-of-support evaluation.
type LifecycleResult struct {
	OSName        string `json:"os_name"`
	DaysRemaining int    `json:"days_remaining"`
	Severity      string `json:"severity"`
	Detail        string `json:"detail"`
}

// EvaluateOSLifecycle checks whether eosDate is within 90 days of now (AC-2).
func EvaluateOSLifecycle(osName string, now, eosDate time.Time) LifecycleResult {
	if eosDate.IsZero() {
		return LifecycleResult{
			OSName:   osName,
			Severity: severityInsufficientEv,
			Detail:   "end-of-support date unknown",
		}
	}
	days := int(eosDate.Sub(now).Hours() / 24)
	if days < 0 {
		return LifecycleResult{
			OSName:        osName,
			DaysRemaining: days,
			Severity:      severityFail,
			Detail:        fmt.Sprintf("%s end-of-support passed %d day(s) ago", osName, -days),
		}
	}
	if days <= eosWarnWindowDays {
		return LifecycleResult{
			OSName:        osName,
			DaysRemaining: days,
			Severity:      severityWarn,
			Detail:        fmt.Sprintf("%s reaches end-of-support in %d day(s) (within 90-day warning window)", osName, days),
		}
	}
	return LifecycleResult{
		OSName:        osName,
		DaysRemaining: days,
		Severity:      severityOK,
		Detail:        fmt.Sprintf("%s supported for %d more day(s)", osName, days),
	}
}

// PolicyFinding reports one AC-8 declared-configuration finding.
type PolicyFinding struct {
	Category string `json:"category"`
	Severity string `json:"severity"`
	Detail   string `json:"detail"`
}

// ObservedPolicy captures live host policy observations evaluated against the
// declared fleet configuration (AC-8).
type ObservedPolicy struct {
	SSHAccountTopology    string
	ActiveRemoteDesktop   []string
	ActiveGrants          []string
	OutsideCeilingByScope map[string]int
	MacOSQoSCompliant     bool
	NewTerminalInCeiling  bool
}

// EvaluateDeclaredPolicy checks observed host state against declared config
// (AC-8 and AC-9).
func EvaluateDeclaredPolicy(goos string, cfg Config, obs ObservedPolicy) []PolicyFinding {
	var findings []PolicyFinding

	if obs.SSHAccountTopology != "" && obs.SSHAccountTopology != cfg.AccountTopology {
		findings = append(findings, PolicyFinding{
			Category: "ssh_topology",
			Severity: severityFail,
			Detail:   fmt.Sprintf("observed SSH topology %q differs from declared %q", obs.SSHAccountTopology, cfg.AccountTopology),
		})
	}

	for _, svc := range obs.ActiveRemoteDesktop {
		if svc == cfg.RemoteDesktop && cfg.RemoteDesktop != rdNone {
			findings = append(findings, PolicyFinding{
				Category: catRemoteDesktop,
				Severity: severityOK,
				Detail:   fmt.Sprintf("configured remote desktop service %q recognised", svc),
			})
			continue
		}
		findings = append(findings, PolicyFinding{
			Category: catRemoteDesktop,
			Severity: severityFail,
			Detail:   fmt.Sprintf("undeclared remote desktop service %q active (declared: %q)", svc, cfg.RemoteDesktop),
		})
	}

	for _, g := range obs.ActiveGrants {
		if slices.Contains(cfg.DeclaredGrants, g) {
			findings = append(findings, PolicyFinding{
				Category: catGrant,
				Severity: severityOK,
				Detail:   fmt.Sprintf("declared grant %q approved", g),
			})
			continue
		}
		findings = append(findings, PolicyFinding{
			Category: catGrant,
			Severity: severityFail,
			Detail:   fmt.Sprintf("undeclared grant %q active", g),
		})
	}

	if goos == osLinux {
		scopes := make([]string, 0, len(obs.OutsideCeilingByScope))
		for sc := range obs.OutsideCeilingByScope {
			scopes = append(scopes, sc)
		}
		slices.Sort(scopes)
		for _, sc := range scopes {
			n := obs.OutsideCeilingByScope[sc]
			if n > 0 {
				findings = append(findings, PolicyFinding{
					Category: catAgentCeiling,
					Severity: severityWarn,
					Detail:   fmt.Sprintf("scope %s has %d process(es) outside agent-work ceiling; restart that session to place them under the ceiling", sc, n),
				})
			}
		}
	} else if !obs.MacOSQoSCompliant {
		findings = append(findings, PolicyFinding{
			Category: catAgentCeiling,
			Severity: severityWarn,
			Detail:   "macOS agent-work QoS class not applied to agent processes; restart agent manager session",
		})
	}

	if !obs.NewTerminalInCeiling {
		findings = append(findings, PolicyFinding{
			Category: "new_terminal_ceiling",
			Severity: severityWarn,
			Detail:   "new agent terminal did not land in the agent-work ceiling; follow the agent-manager hand-over (EPC-010 AC-11)",
		})
	}

	return findings
}

// HealthFinding reports one AC-10 or AC-11 diagnostic finding without mutating
// the host.
type HealthFinding struct {
	Category    string `json:"category"`
	Severity    string `json:"severity"`
	Detail      string `json:"detail"`
	LikelyCause string `json:"likely_cause,omitempty"`
	FixHint     string `json:"fix_hint,omitempty"`
}

// MemoryHealthInput captures uptime, swap, and pressure metrics (AC-10).
type MemoryHealthInput struct {
	UptimeDays             int
	DesktopSwappedOutMiB   int
	MemoryPressureElevated bool
}

// EvaluateMemoryHealth checks long uptime combined with swap or memory
// pressure (AC-10). Cold swap without pressure is not an error.
func EvaluateMemoryHealth(goos string, in MemoryHealthInput) []HealthFinding {
	var findings []HealthFinding
	if goos == osLinux {
		if in.UptimeDays >= longUptimeDays && in.DesktopSwappedOutMiB >= highSwapMiB && in.MemoryPressureElevated {
			findings = append(findings, HealthFinding{
				Category:    "uptime_swap",
				Severity:    severityWarn,
				Detail:      fmt.Sprintf("uptime %d days with %d MiB desktop swap under memory pressure", in.UptimeDays, in.DesktopSwappedOutMiB),
				LikelyCause: "long-lived desktop session accumulated swapped pages under pressure",
				FixHint:     hintRebootWindow,
			})
		}
		return findings
	}
	if in.UptimeDays >= longUptimeDays && in.MemoryPressureElevated {
		findings = append(findings, HealthFinding{
			Category:    "uptime_memory_pressure",
			Severity:    severityWarn,
			Detail:      fmt.Sprintf("uptime %d days with elevated macOS memory-pressure history", in.UptimeDays),
			LikelyCause: "long-lived macOS session with sustained memory pressure",
			FixHint:     hintRebootWindow,
		})
	}
	return findings
}

// HostHealthInput captures AC-11 process, session, keyring, and DNS timing
// observations.
type HostHealthInput struct {
	RunawayProcesses  []string
	DesktopSessions   int
	AudioStacks       int
	KeyringDaemons    int
	KeyringHealthy    bool
	DNSTimingObserved bool
	DNSLookupDuration time.Duration
}

// EvaluateHostHealth produces read-only AC-11 diagnostics with likely cause
// and fix hints. Slow DNS is diagnosed only when timing evidence is present.
func EvaluateHostHealth(in HostHealthInput) []HealthFinding {
	var findings []HealthFinding

	for _, proc := range in.RunawayProcesses {
		findings = append(findings, HealthFinding{
			Category:    "runaway_process",
			Severity:    severityWarn,
			Detail:      fmt.Sprintf("runaway process detected: %s", RedactString(proc)),
			LikelyCause: "stuck background worker or unclosed agent subprocess",
			FixHint:     "inspect and stop the process cleanly after checking active agent sessions",
		})
	}
	if in.DesktopSessions > 1 {
		findings = append(findings, HealthFinding{
			Category:    "duplicate_desktop_session",
			Severity:    severityWarn,
			Detail:      fmt.Sprintf("%d desktop sessions active for user (expected 1)", in.DesktopSessions),
			LikelyCause: "stale remote-desktop session left behind after reconnect",
			FixHint:     "close the duplicate desktop session cleanly",
		})
	}
	if in.AudioStacks > 1 {
		findings = append(findings, HealthFinding{
			Category:    "duplicate_audio_stack",
			Severity:    severityWarn,
			Detail:      fmt.Sprintf("%d audio stacks active for user (expected 1)", in.AudioStacks),
			LikelyCause: "competing user audio services started across sessions",
			FixHint:     "restart the user session so only one audio stack runs",
		})
	}
	if in.KeyringDaemons > 1 {
		findings = append(findings, HealthFinding{
			Category:    "duplicate_keyring_daemon",
			Severity:    severityWarn,
			Detail:      fmt.Sprintf("%d keyring daemons active for user (expected 1)", in.KeyringDaemons),
			LikelyCause: "multiple login or desktop sessions spawned separate keyring daemons",
			FixHint:     "consolidate to a single login session and unlock the default keyring",
		})
	}
	if !in.KeyringHealthy {
		findings = append(findings, HealthFinding{
			Category:    "keyring_health",
			Severity:    severityFail,
			Detail:      "user keyring or login keychain is locked or unreachable",
			LikelyCause: "headless login did not unlock the login keyring collection",
			FixHint:     "unlock the login keyring or keychain in the user session",
		})
	}

	if !in.DNSTimingObserved {
		findings = append(findings, HealthFinding{
			Category: catDNSLatency,
			Severity: severityInsufficientEv,
			Detail:   "DNS lookup timing not observed (insufficient evidence)",
		})
	} else if in.DNSLookupDuration >= dnsProxyFailThreshold {
		findings = append(findings, HealthFinding{
			Category:    catDNSLatency,
			Severity:    severityFail,
			Detail:      fmt.Sprintf("DNS lookup took %s (>= 2s; Codex managed proxy fails lookups >= 2s as private addresses)", in.DNSLookupDuration.Round(time.Millisecond)),
			LikelyCause: "slow upstream resolver or broken IPv6/search-domain fallback",
			FixHint:     "fix the primary DNS resolver or tailnet MagicDNS latency before running agent tools",
		})
	} else if in.DNSLookupDuration >= dnsWarnThreshold {
		findings = append(findings, HealthFinding{
			Category:    catDNSLatency,
			Severity:    severityWarn,
			Detail:      fmt.Sprintf("DNS lookup took %s (>= 1s warning threshold)", in.DNSLookupDuration.Round(time.Millisecond)),
			LikelyCause: "slow upstream resolver or DNS search-domain timeout",
			FixHint:     "check resolver latency so lookups stay well below 2s",
		})
	}

	return findings
}

// AgentSession describes one running agent terminal for the AC-12 reboot plan.
type AgentSession struct {
	Name          string `json:"name"`
	ResumeCommand string `json:"resume_command"`
}

// RebootPlan is the read-only AC-12 coordinated reboot plan.
type RebootPlan struct {
	OS             string         `json:"os"`
	PauseSteps     []string       `json:"pause_steps"`
	RebootCommand  string         `json:"reboot_command"`
	PostChecks     []string       `json:"post_checks"`
	ResumeSessions []AgentSession `json:"resume_sessions"`
}

// BuildRebootPlan returns a read-only coordinated reboot plan (AC-12).
// The reboot command overrides inhibitors only after the pause steps.
func BuildRebootPlan(goos string, sessions []AgentSession, postChecks []string) RebootPlan {
	rebootCmd := "sudo /usr/bin/systemctl reboot -i"
	if goos == osDarwin {
		rebootCmd = "sudo /sbin/shutdown -r now"
	}
	checks := slices.Clone(postChecks)
	if len(checks) == 0 {
		checks = []string{
			"wskit doctor",
			"verify mesh-vpn and SSH reachability",
		}
	}
	resumed := make([]AgentSession, 0, len(sessions))
	for _, s := range sessions {
		resumed = append(resumed, AgentSession{
			Name:          RedactString(s.Name),
			ResumeCommand: RedactString(s.ResumeCommand),
		})
	}
	return RebootPlan{
		OS: goos,
		PauseSteps: []string{
			"Pause active agent turns and confirm no package-manager transaction is running",
			"Record each agent session resume command below before rebooting",
		},
		RebootCommand:  rebootCmd,
		PostChecks:     checks,
		ResumeSessions: resumed,
	}
}

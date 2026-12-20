package linux

import (
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// KillSource classifies which component terminated a scope or process on Linux.
type KillSource string

// Linux kill sources.
const (
	KillSourceKernelOOM KillSource = "kernel-oom"
	KillSourceOOMD      KillSource = "systemd-oomd"
	KillSourceRunner    KillSource = "runner"

	kernelOOMKillReason = "killed by Linux kernel OOM killer at cgroup MemoryMax"
)

// KillEvent describes one observed OOM or runner termination on Linux.
type KillEvent struct {
	Timestamp     time.Time  `json:"timestamp"`
	Source        KillSource `json:"source"`
	Scope         string     `json:"scope"`
	CgroupPath    string     `json:"cgroup_path,omitempty"`
	Command       string     `json:"command"`
	PID           int        `json:"pid,omitempty"`
	SessionID     string     `json:"session_id,omitempty"`
	ResumeCommand string     `json:"resume_command,omitempty"`
	Reason        string     `json:"reason"`
}

var (
	oomdKillPattern       = regexp.MustCompile(`Killed\s+(/\S+?\.scope)\s+due to\s+(.+)$`)
	kernelMemcgPattern    = regexp.MustCompile(`(?:task_memcg|oom_memcg)=(/\S+?\.scope)`)
	kernelTaskPattern     = regexp.MustCompile(`\btask=([^,\s]+)`)
	kernelPIDPattern      = regexp.MustCompile(`\bpid=([0-9]+)`)
	systemdUnitOOMPattern = regexp.MustCompile(`([a-zA-Z0-9][a-zA-Z0-9._:@-]*\.scope):\s+(?:The kernel OOM killer killed some processes in this unit|Failed with result 'oom-kill')`)
)

// ParseOOMDKillLine extracts a KillEvent from a systemd-oomd journal line.
func ParseOOMDKillLine(line string, ts time.Time) (KillEvent, bool) {
	m := oomdKillPattern.FindStringSubmatch(line)
	if m == nil {
		return KillEvent{}, false
	}
	scope := path.Base(m[1])
	return KillEvent{
		Timestamp:  ts.UTC(),
		Source:     KillSourceOOMD,
		Scope:      scope,
		CgroupPath: m[1],
		Reason:     "killed by systemd-oomd due to " + strings.TrimSpace(m[2]),
	}, true
}

// ParseKernelOOMLine extracts a KillEvent from a Linux kernel oom-kill log line
// or a user-manager systemd OOM kill notification line.
func ParseKernelOOMLine(line string, ts time.Time) (KillEvent, bool) {
	if strings.Contains(line, "oom-kill:") {
		memcgMatch := kernelMemcgPattern.FindStringSubmatch(line)
		if memcgMatch == nil {
			return KillEvent{}, false
		}
		ev := KillEvent{
			Timestamp:  ts.UTC(),
			Source:     KillSourceKernelOOM,
			Scope:      path.Base(memcgMatch[1]),
			CgroupPath: memcgMatch[1],
			Reason:     kernelOOMKillReason,
		}
		if taskMatch := kernelTaskPattern.FindStringSubmatch(line); taskMatch != nil {
			ev.Command = taskMatch[1]
		}
		if pidMatch := kernelPIDPattern.FindStringSubmatch(line); pidMatch != nil {
			if pid, err := strconv.Atoi(pidMatch[1]); err == nil {
				ev.PID = pid
			}
		}
		return ev, true
	}
	if m := systemdUnitOOMPattern.FindStringSubmatch(line); m != nil {
		return KillEvent{
			Timestamp: ts.UTC(),
			Source:    KillSourceKernelOOM,
			Scope:     m[1],
			Reason:    kernelOOMKillReason,
		}, true
	}
	return KillEvent{}, false
}

// JobMetadata holds tracked launch details for a running heavy job scope so
// kernel and systemd-oomd kill events can be correlated with the command and
// session resume command (TSK-045 AC-5).
type JobMetadata struct {
	Scope         string
	Command       string
	PID           int
	SessionID     string
	ResumeCommand string
}

// CorrelateKillEvent enriches ev with command, session, PID, and resume
// metadata from tracked jobs, matching by scope name first and then by PID.
func CorrelateKillEvent(ev KillEvent, tracked []JobMetadata) KillEvent {
	var matched *JobMetadata
	for i := range tracked {
		if ev.Scope != "" && tracked[i].Scope == ev.Scope {
			matched = &tracked[i]
			break
		}
	}
	if matched == nil && ev.PID > 0 {
		for i := range tracked {
			if tracked[i].PID == ev.PID {
				matched = &tracked[i]
				break
			}
		}
	}
	if matched == nil {
		return ev
	}
	if ev.Scope == "" {
		ev.Scope = matched.Scope
	}
	if matched.Command != "" {
		ev.Command = matched.Command
	}
	if ev.PID == 0 {
		ev.PID = matched.PID
	}
	if ev.SessionID == "" {
		ev.SessionID = matched.SessionID
	}
	if ev.ResumeCommand == "" {
		ev.ResumeCommand = matched.ResumeCommand
	}
	return ev
}

// DetectCgroupOOMKill reports a kernel OOM kill when a cgroup's oom_kill or
// oom_group_kill counter increased between two snapshots.
func DetectCgroupOOMKill(before, after CgroupMemoryEvents, scope, command, sessionID, resumeCommand string, now time.Time) (KillEvent, bool) {
	if after.OOMKill <= before.OOMKill && after.OOMGroupKill <= before.OOMGroupKill {
		return KillEvent{}, false
	}
	reason := "killed by Linux kernel OOM killer at job scope MemoryMax"
	if after.OOMGroupKill > before.OOMGroupKill {
		reason = "job scope terminated as a group by Linux kernel OOM killer at MemoryMax"
	}
	return KillEvent{
		Timestamp:     now.UTC(),
		Source:        KillSourceKernelOOM,
		Scope:         scope,
		Command:       command,
		SessionID:     sessionID,
		ResumeCommand: resumeCommand,
		Reason:        reason,
	}, true
}

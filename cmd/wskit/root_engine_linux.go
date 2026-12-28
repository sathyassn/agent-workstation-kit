//go:build linux

package main

import (
	"fmt"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer/sysjob"
)

const (
	linuxRootTopDir    = "/var/lib/agent-workstation-kit"
	linuxRootRunDir    = "/run/agent-workstation-kit"
	linuxRootBackupDir = "/var/backups/agent-workstation-kit"
)

func hostRootLayout() (rootLayout, bool) {
	return rootLayout{
		top:     linuxRootTopDir,
		state:   filepath.Join(linuxRootTopDir, "state"),
		run:     linuxRootRunDir,
		backups: linuxRootBackupDir,
		public:  filepath.Join(linuxRootTopDir, "public"),
		timer:   filepath.Join(linuxRootTopDir, "safety-timer"),
	}, true
}

func timerAdapters(o sysjob.Options) (safetytimer.Job, platform.ConnectionReader, safetytimer.Processes, error) {
	job, err := sysjob.NewSystemd(o)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("set up the safety timer: %w", err)
	}
	return job, linux.ConnectionReader{}, linux.NewProcessInspector(), nil
}

func rootAdapters(rootLayout, folderStep) (engine.Containment, engine.ProcessInspector, error) {
	cont, err := linux.NewContainment()
	if err != nil {
		return nil, nil, fmt.Errorf("init linux containment: %w", err)
	}
	return cont, linux.NewProcessInspector(), nil
}

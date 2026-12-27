//go:build darwin

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer/sysjob"
)

const (
	darwinRootTopDir = "/Library/Application Support/agent-workstation-kit"
	darwinLaunchdDir = "launchd"
)

func hostRootLayout() (rootLayout, bool) {
	return rootLayout{
		top:     darwinRootTopDir,
		state:   filepath.Join(darwinRootTopDir, "state"),
		run:     filepath.Join(darwinRootTopDir, "run"),
		backups: filepath.Join(darwinRootTopDir, "backups"),
		public:  filepath.Join(darwinRootTopDir, "public"),
		timer:   filepath.Join(darwinRootTopDir, "safety-timer"),
	}, true
}

func timerAdapters(o sysjob.Options) (safetytimer.Job, platform.ConnectionReader, safetytimer.Processes, error) {
	job, err := sysjob.NewLaunchd(o)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("set up the safety timer: %w", err)
	}
	return job, darwin.ConnectionReader{}, darwin.NewProcessInspector(), nil
}

func rootAdapters(l rootLayout, step folderStep) (engine.Containment, engine.ProcessInspector, error) {
	plistDir := filepath.Join(l.run, darwinLaunchdDir)
	if err := step(plistDir, privateFolder); err != nil {
		return nil, nil, fmt.Errorf("prepare darwin containment dir: %w", err)
	}
	if _, err := os.Lstat(plistDir); errors.Is(err, fs.ErrNotExist) {
		// Only a command that reads comes here. It starts no job.
		return &darwin.Containment{
			Runner: platform.OSCommandRunner{}, Inspector: darwin.NewProcessInspector(), PlistDir: plistDir, UID: os.Getuid(),
		}, darwin.NewProcessInspector(), nil
	}
	cont, err := darwin.NewContainment(plistDir)
	if err != nil {
		return nil, nil, fmt.Errorf("init darwin containment: %w", err)
	}
	return cont, darwin.NewProcessInspector(), nil
}

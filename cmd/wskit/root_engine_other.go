//go:build !darwin && !linux

package main

import (
	"errors"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer/sysjob"
)

func hostRootLayout() (rootLayout, bool) { return rootLayout{}, false }

func timerAdapters(sysjob.Options) (safetytimer.Job, platform.ConnectionReader, safetytimer.Processes, error) {
	return nil, nil, nil, errors.New("the safety timer is not supported on this platform")
}

func rootAdapters(rootLayout, folderStep) (engine.Containment, engine.ProcessInspector, error) {
	return nil, nil, errors.New("root engine is not supported on this platform")
}

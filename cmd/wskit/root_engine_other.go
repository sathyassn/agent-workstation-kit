//go:build !darwin && !linux

package main

import (
	"context"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

func openDefaultRootEngine(_ context.Context, _ *indexing.Unit) (*engine.Engine, error) {
	return nil, fmt.Errorf("%w: root engine is not supported on this platform", engine.ErrRootApprovalRequired)
}

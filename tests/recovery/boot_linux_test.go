package recovery

import (
	"context"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func bootSession(ctx context.Context) (string, error) { return linux.NewProcessInspector().BootID(ctx) }

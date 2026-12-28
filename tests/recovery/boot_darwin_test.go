package recovery

import (
	"context"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

func bootSession(ctx context.Context) (string, error) {
	return darwin.NewProcessInspector().BootID(ctx)
}

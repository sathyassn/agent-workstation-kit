//go:build !linux

package resourcelimits

import (
	"context"
	"time"
)

func watchScopeMemoryEvents(ctx context.Context, _ string, interval time.Duration, sample func()) {
	sample()
	watchScopeMemoryEventsTicker(ctx, interval, sample)
}

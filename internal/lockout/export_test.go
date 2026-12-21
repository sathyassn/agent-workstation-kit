package lockout

import (
	"context"
	"time"
)

// Fixed limits, for tests at their edges.
const (
	ValidatorTimeout = validatorTimeout
	MaxDropIns       = maxDropIns
	MaxRead          = maxRead
)

// CheckWithTimeout is Check with a shorter validator timeout, so a test of a
// hung validator does not wait the full fixed timeout.
func CheckWithTimeout(ctx context.Context, in Input, timeout time.Duration) (Report, error) {
	return check(ctx, in, timeout)
}

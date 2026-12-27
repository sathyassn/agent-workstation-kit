package heavyjob

import (
	"context"
	"errors"
	"fmt"
)

// Level is the system's memory-pressure level.
type Level string

// Memory-pressure levels. LevelUnknown means that the level could not be
// read; it is never treated as normal in a message.
const (
	LevelNormal   Level = "normal"
	LevelWarn     Level = "warn"
	LevelCritical Level = "critical"
	LevelUnknown  Level = "unknown"
)

// ErrUnknownLevel reports a pressure value that this version does not know.
var ErrUnknownLevel = errors.New("unknown memory-pressure value")

// PressureSource reads the current memory-pressure level.
type PressureSource interface {
	Level(ctx context.Context) (Level, error)
}

// PressureFunc is a function used as a PressureSource.
type PressureFunc func(context.Context) (Level, error)

// Level calls f.
func (f PressureFunc) Level(ctx context.Context) (Level, error) { return f(ctx) }

// The values macOS reports (DISPATCH_MEMORYPRESSURE_* in <dispatch/source.h>).
const (
	macOSNormal   uint32 = 1
	macOSWarn     uint32 = 2
	macOSCritical uint32 = 4
)

// LevelFromMacOS maps the value macOS reports to a Level. A value this
// version does not know is an error, never "normal".
func LevelFromMacOS(value uint32) (Level, error) {
	switch value {
	case macOSNormal:
		return LevelNormal, nil
	case macOSWarn:
		return LevelWarn, nil
	case macOSCritical:
		return LevelCritical, nil
	default:
		return LevelUnknown, fmt.Errorf("%w: %d", ErrUnknownLevel, value)
	}
}

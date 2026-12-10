//go:build !linux && !darwin

package cli

import (
	"errors"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

var errUnsupportedEnginePlatform = errors.New("engine execution is only supported on Linux and macOS")

func defaultRootEnginePaths() (string, string) {
	return "", ""
}

func defaultRootEnginePlatform(_ string) (engine.Containment, engine.ProcessInspector, error) {
	return nil, nil, errUnsupportedEnginePlatform
}

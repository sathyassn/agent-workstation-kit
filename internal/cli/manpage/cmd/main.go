// Command manpage writes the generated wskit manual.
package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/cli/manpage"
	"github.com/sathyassn/agent-workstation-kit/internal/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1) //nolint:forbidigo // code generator CLI entrypoint
	}
}

func run(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New("usage: manpage OUTPUT [WSKIT_BINARY]")
	}
	buildVersion := version.Dev
	if len(args) == 2 {
		// Read the version without executing the binary, which can be cross-built.
		info, err := buildinfo.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("read wskit build info: %w", err)
		}
		buildVersion = version.From(info, true)
	}
	page, err := manpage.Generate(buildVersion)
	if err != nil {
		return fmt.Errorf("render manual: %w", err)
	}
	path := args[0]
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // public documentation directory
		return fmt.Errorf("create manual directory: %w", err)
	}
	if err := os.WriteFile(path, page, 0o644); err != nil { //nolint:gosec // public documentation
		return fmt.Errorf("write manual: %w", err)
	}
	return nil
}

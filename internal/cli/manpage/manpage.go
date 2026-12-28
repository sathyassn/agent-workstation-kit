// Package manpage generates wskit(1) from the CLI command tree.
package manpage

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cpuguy83/go-md2man/v2/md2man"
	"github.com/spf13/cobra"
	"github.com/spf13/cobra/doc"
	"github.com/spf13/pflag"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Generate returns a single section 1 manual for the given wskit build version.
func Generate(buildVersion string) ([]byte, error) {
	root := cli.NewRootCommand(cli.Options{})
	root.InitDefaultHelpCmd()
	var sections strings.Builder
	sections.WriteString("## COMMANDS\n\nThe options above apply to all commands, except that **version**, **resource-limits run** and the **completion** commands refuse the JSON option with exit status 2, because their output has no JSON form yet.\n")
	writeCommands(&sections, root)
	sections.WriteString("\n## EXIT STATUS\n\n")
	for _, code := range contract.AllExitCodes() {
		sections.WriteString("- **" + strconv.Itoa(int(code)) + "**  " + code.Description() + "\n")
	}

	// Cobra supplies the synopsis and root options. All commands are on this
	// page, so clear the children to suppress links to separate manuals.
	root.RemoveCommand(root.Commands()...)
	root.Use += " [command]"
	root.DisableAutoGenTag = true
	// Use the manual's first revision date for reproducible output.
	date := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	header := doc.GenManHeader{Date: &date, Source: root.Name() + " " + buildVersion}
	var page bytes.Buffer
	// Render ASCII hyphens so commands, flags and versions can be copied.
	page.WriteString(".tr -\\-\n")
	if err := doc.GenMan(root, &header, &page); err != nil {
		return nil, fmt.Errorf("generate wskit manual: %w", err)
	}
	return append(page.Bytes(), md2man.Render([]byte(sections.String()))...), nil
}

func writeCommands(out *strings.Builder, parent *cobra.Command) {
	for _, cmd := range parent.Commands() {
		// Cobra's built-in help command is listed in help but is not an
		// available command according to IsAvailableCommand.
		if !cmd.IsAvailableCommand() && (cmd.Name() != "help" || cmd.Hidden) {
			continue
		}
		out.WriteString("\n### " + cmd.CommandPath() + "\n\n")
		out.WriteString("`" + cmd.UseLine() + "`\n\n" + cmd.Short + "\n")
		if cmd.Long != "" && cmd.Long != cmd.Short {
			out.WriteString("\n" + cmd.Long + "\n")
		}
		cmd.NonInheritedFlags().VisitAll(func(flag *pflag.Flag) {
			if flag.Hidden || flag.Deprecated != "" {
				return
			}
			name, usage := pflag.UnquoteUsage(flag)
			option := "--" + flag.Name
			if flag.Shorthand != "" && flag.ShorthandDeprecated == "" {
				option = "-" + flag.Shorthand + ", " + option
			}
			if name != "" {
				option += " " + name
			}
			out.WriteString("\n`" + option + "`\n\n" + usage + "\n")
		})
		if cmd.Example != "" {
			out.WriteString("\n```\n" + cmd.Example + "\n```\n")
		}
		writeCommands(out, cmd)
	}
}

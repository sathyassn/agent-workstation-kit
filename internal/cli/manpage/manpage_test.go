package manpage

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/version"
)

const manualPath = "../../../docs/reference/man/wskit.1"

func TestGeneratedManPageIsCurrent(t *testing.T) {
	t.Parallel()
	fresh, err := Generate(version.Dev)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readManual(t), fresh) {
		t.Fatalf("%s is stale; run `go generate ./internal/cli`", manualPath)
	}
}

func TestManPageIncludesBuildVersion(t *testing.T) {
	t.Parallel()
	const buildVersion = "v1.0.0-alpha.1+dirty"
	page, err := Generate(buildVersion)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(page)) {
		if strings.HasPrefix(line, ".TH ") && strings.Contains(line, `"wskit `+buildVersion+`"`) {
			return
		}
	}
	t.Fatalf("manual title does not include wskit version %q", buildVersion)
}

func TestManPageCoversCommandTree(t *testing.T) {
	t.Parallel()
	page := string(readManual(t))
	if got := strings.Count(page, "\n.TH "); got != 1 {
		t.Fatalf("manual has %d title lines, want 1", got)
	}
	beforeExits, exits, ok := strings.Cut(page, "\n.SH EXIT STATUS\n")
	if !ok {
		t.Fatal("missing EXIT STATUS section")
	}
	root := cli.NewRootCommand(cli.Options{})
	root.InitDefaultHelpCmd()
	root.InitDefaultHelpFlag()
	sections := strings.Split(beforeExits, "\n.SS ")
	commandFlags := map[string]string{root.CommandPath(): sections[0]}
	for _, section := range sections[1:] {
		path, body, _ := strings.Cut(section, "\n")
		if _, exists := commandFlags[path]; exists {
			t.Fatalf("duplicate section for %s", path)
		}
		commandFlags[path] = body
	}
	flagPattern := regexp.MustCompile(`\\fB(?:-[[:alnum:]], )?--([a-z][a-z0-9-]*)(?:\\f[PR]| )`)
	var checkCommand func(*cobra.Command)
	checkCommand = func(cmd *cobra.Command) {
		path := cmd.CommandPath()
		section, found := commandFlags[path]
		if !found {
			t.Errorf("missing command %s", path)
		}
		delete(commandFlags, path)
		var want []string
		cmd.NonInheritedFlags().VisitAll(func(flag *pflag.Flag) {
			if !flag.Hidden && flag.Deprecated == "" {
				want = append(want, flag.Name)
			}
		})
		var got []string
		for _, token := range flagPattern.FindAllStringSubmatch(section, -1) {
			got = append(got, token[1])
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s flags = %v, want %v", path, got, want)
		}
		for _, child := range cmd.Commands() {
			if child.IsAvailableCommand() || (child.Name() == "help" && !child.Hidden) {
				checkCommand(child)
			}
		}
	}
	checkCommand(root)
	for path := range commandFlags {
		t.Errorf("unexpected command %s", path)
	}
	for _, code := range contract.AllExitCodes() {
		line := fmt.Sprintf("\\fB%d\\fP  %s\n", code, code.Description())
		if !strings.Contains(exits, line) {
			t.Errorf("missing exit status %d", code)
		}
	}
}

func readManual(t *testing.T) []byte {
	t.Helper()
	page, err := os.ReadFile(manualPath)
	if err != nil {
		t.Fatalf("read manual: %v; run `go generate ./internal/cli`", err)
	}
	return page
}

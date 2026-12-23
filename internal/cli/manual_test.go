package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	// manualSpan is an inline code span that starts with the wskit program.
	manualSpan = regexp.MustCompile("`wskit ([^`]*)`")
	// manualWord is a command word; upper-case placeholders such as UNIT end
	// the command path.
	manualWord = regexp.MustCompile(`^[a-z][a-z-]*$`)
)

// manualCommands returns every wskit invocation written in text: inline code
// spans, and lines inside fenced code blocks, with shell continuations joined.
func manualCommands(text string) []string {
	var found []string
	fenced, pending := false, ""
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			fenced = !fenced
			pending = ""
			continue
		}
		if fenced {
			if strings.HasSuffix(trimmed, `\`) {
				pending += strings.TrimSuffix(trimmed, `\`) + " "
				continue
			}
			joined := pending + trimmed
			pending = ""
			if rest, ok := strings.CutPrefix(joined, "wskit "); ok {
				found = append(found, rest)
			}
			continue
		}
		for _, m := range manualSpan.FindAllStringSubmatch(line, -1) {
			found = append(found, m[1])
		}
	}
	return found
}

// manualIssues checks one wskit invocation against the command tree: the
// first word must be a command; every flag must be defined on the command it
// reaches or inherited from its parents; a flag that takes a value must have
// one; and every invocation, with or without flags, must pass every required
// flag of the command it reaches.
func manualIssues(root *cobra.Command, invocation string) []string {
	fields := strings.Fields(invocation)
	cmd := root
	for i, word := range fields {
		if strings.HasPrefix(word, "-") || !manualWord.MatchString(word) {
			break
		}
		child := findChild(cmd, word)
		if child == nil {
			if i == 0 {
				return []string{"unknown wskit command " + word}
			}
			break // a positional argument, such as a unit ID
		}
		cmd = child
	}
	var issues []string
	passed := map[string]bool{}
	for i, word := range fields {
		name, ok := strings.CutPrefix(word, "--")
		if !ok || name == "" {
			continue
		}
		name, _, inline := strings.Cut(name, "=")
		passed[name] = true
		f := cmd.Flag(name)
		switch {
		case f == nil:
			issues = append(issues, cmd.CommandPath()+" has no --"+name+" flag")
		case f.NoOptDefVal == "" && !inline && (i+1 == len(fields) || strings.HasPrefix(fields[i+1], "-")):
			issues = append(issues, cmd.CommandPath()+" --"+name+" needs a value")
		}
	}
	for _, set := range []*pflag.FlagSet{cmd.LocalFlags(), cmd.InheritedFlags()} {
		set.VisitAll(func(f *pflag.Flag) {
			if slices.Contains(f.Annotations[cobra.BashCompOneRequiredFlag], "true") && !passed[f.Name] {
				issues = append(issues, cmd.CommandPath()+" needs --"+f.Name)
			}
		})
	}
	return issues
}

// TestManualCommandsMatchTheCLI checks the agent manuals. The recipe in them
// is what a conductor agent runs, so a renamed command or flag must fail here
// before an agent meets it.
func TestManualCommandsMatchTheCLI(t *testing.T) {
	t.Parallel()
	root := NewRootCommand(Options{Version: testVersion})
	manuals := []string{"AGENTS.md", filepath.Join("templates", "private-fleet", "AGENTS.md")}
	for _, name := range manuals {
		data, err := os.ReadFile(filepath.Join("..", "..", name)) //nolint:gosec // fixed repository files
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		commands := manualCommands(string(data))
		if len(commands) == 0 {
			t.Errorf("%s names no wskit command; the conductor recipe is missing", name)
		}
		for _, c := range commands {
			for _, issue := range manualIssues(root, c) {
				t.Errorf("%s: `wskit %s`: %s", name, c, issue)
			}
		}
	}
}

func TestManualIssues(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "known command and flags",
			text: "Run `wskit next --json --plan-file PRIVATE/p.json`.",
		},
		{
			name: "inherited flag with a value",
			text: "`wskit plan --config=FILE --unit shell`",
		},
		{
			name: "unknown command",
			text: "`wskit nxt --json`",
			want: []string{"unknown wskit command nxt"},
		},
		{
			name: "flag of another command",
			text: "`wskit next --export-plan PRIVATE/p.json`",
			want: []string{"wskit next has no --export-plan flag"},
		},
		{
			name: "fenced block with a continuation",
			text: "```bash\nwskit plan \\\n  --exprt-plan P\n```\n",
			want: []string{"wskit plan has no --exprt-plan flag"},
		},
		{
			name: "flag without its value",
			text: "`wskit plan --export-plan`\n`wskit next --plan-file --json`",
			want: []string{"wskit plan --export-plan needs a value", "wskit next --plan-file needs a value"},
		},
		{
			name: "boolean flag needs no value",
			text: "`wskit next --json`",
		},
		{
			name: "placeholder ends the command path",
			text: "`wskit UNIT VERB`",
		},
		{
			name: "prose is not a command",
			text: "The `wskit` binary reads wskit nxt in prose.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Cobra sorts commands and merges parent flags lazily, so each
			// parallel case needs its own tree.
			root := NewRootCommand(Options{Version: testVersion})
			var got []string
			for _, c := range manualCommands(tc.text) {
				got = append(got, manualIssues(root, c)...)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("issues = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestManualIssuesRequiredFlags uses a small tree, because no wskit command
// marks a flag required today; the check must hold once one does.
func TestManualIssuesRequiredFlags(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		invocation string
		want       []string
	}{
		{name: "required flag missing", invocation: "export --json", want: []string{"wskit export needs --to"}},
		{name: "required flag given", invocation: "export --to FILE --json"},
		{name: "required flag given inline", invocation: "export --to=FILE"},
		{name: "command with no flags", invocation: "export", want: []string{"wskit export needs --to"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := &cobra.Command{Use: "wskit"}
			root.PersistentFlags().Bool("json", false, "write JSON")
			export := &cobra.Command{Use: "export", Run: func(*cobra.Command, []string) {}}
			export.Flags().String("to", "", "write here")
			if err := export.MarkFlagRequired("to"); err != nil {
				t.Fatalf("mark required: %v", err)
			}
			root.AddCommand(export)
			if got := manualIssues(root, tc.invocation); !slices.Equal(got, tc.want) {
				t.Errorf("issues = %q, want %q", got, tc.want)
			}
		})
	}
}

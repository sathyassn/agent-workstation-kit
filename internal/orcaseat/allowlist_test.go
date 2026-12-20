package orcaseat_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

func TestValidateAllowsEachPair(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"check bare", []string{"orchestration", "check"}},
		{"check full", []string{"orchestration", "check", "--unread", "--json", "--terminal", "term_1",
			"--types", "worker_done,escalation", "--wait", "--timeout-ms", "60000", "--peek", "--all",
			"--run", "run:abc", "--ack", "msg_1", "--retry-request", "r-1", "--format", "--full", "--help"}},
		{"reply body", []string{"orchestration", "reply", "--id", "msg_1", "--body", "done; $(rm -rf /) | x"}},
		{"reply stdin", []string{"orchestration", "reply", "--id", "msg_1", "--body-file", "-", "--from",
			"orca_session_id:e15e", "--run", "run:1", "--json", "--full"}},
		{"send worker_done", []string{"orchestration", "send", "--from", "orca_session_id:abc",
			"--type", "worker_done", "--subject", "short status", "--body", "three sentences.",
			"--task-id", "task_1", "--dispatch-id", "ctx_1", "--outcome", "succeeded",
			"--files-modified", "a.go,b.go", "--report-path", "/tmp/r.md", "--phase", "build"}},
		{"send escalation", []string{"orchestration", "send", "--to", "dispatch:ctx_1", "--type", "escalation",
			"--priority", "urgent", "--thread-id", "t1", "--for", "x", "--body-file", "-",
			"--interrupt", "--delivery", "immediate", "--retry-request", "rr"}},
		{"send to term", []string{"orchestration", "send", "--to", "term_abc", "--subject", "s"}},
		{"terminal create", []string{"terminal", "create", "--worktree", "path:/srv/x", "--title", "build", "--keep-open", "--json"}},
		{"terminal send", []string{"terminal", "send", "--terminal", "term_1", "--text", "make check", "--enter",
			"--wait-submit", "5000", "--interrupt", "--retry-request", "r1"}},
		{"terminal read", []string{"terminal", "read", "--terminal", "term_1", "--cursor", "42", "--limit", "200", "--screen", "--json"}},
		{"help", []string{"terminal", "read", "--help"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := orcaseat.Validate(tc.args); err != nil {
				t.Fatalf("Validate(%q) = %v, want nil", tc.args, err)
			}
		})
	}
}

func TestValidateRefuses(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string // a fragment of the message
	}{
		// Subcommands outside the six pairs.
		{"no args", nil, "needs a subcommand pair"},
		{"group only", []string{"orchestration"}, "needs a subcommand pair"},
		{"terminal close", []string{"terminal", "close", "--terminal", "term_1"}, "not allowed"},
		{"terminal list", []string{"terminal", "list"}, "not allowed"},
		{"worker-start", []string{"orchestration", "worker-start", "--spec", "x"}, "not allowed"},
		{"dispatch", []string{"orchestration", "dispatch"}, "not allowed"},
		{"ask", []string{"orchestration", "ask", "--question", "q"}, "not allowed"},
		{"bot send", []string{"bot", "send", "--to", "x"}, "not allowed"},
		{"bot list", []string{"bot", "list"}, "not allowed"},
		{"worktree rm", []string{"worktree", "rm", "x"}, "not allowed"},
		{"browser", []string{"browser", "open", "https://example.com"}, "not allowed"},
		{"case variant", []string{"Orchestration", "check"}, "not allowed"},
		{"padded", []string{"orchestration ", "check"}, "not allowed"},
		// Global flags before the subcommand.
		{"global json", []string{"--json", "orchestration", "check"}, "not allowed"},
		{"global pairing", []string{"--pairing-code", "abc", "orchestration", "check"}, "not allowed"},
		{"global environment", []string{"--environment", "remote", "terminal", "read"}, "not allowed"},
		// Unknown or excluded flags.
		{"pairing-code", []string{"orchestration", "check", "--pairing-code", "abc"}, "flag"},
		{"environment", []string{"orchestration", "send", "--environment", "x"}, "flag"},
		{"on", []string{"terminal", "send", "--on", "host", "--text", "x"}, "flag"},
		{"on-client", []string{"terminal", "read", "--on-client", "c"}, "flag"},
		{"file", []string{"orchestration", "send", "--file", "/etc/passwd"}, "flag"},
		{"payload", []string{"orchestration", "send", "--payload", "{}"}, "flag"},
		{"chat", []string{"orchestration", "send", "--chat", "c"}, "flag"},
		{"item", []string{"orchestration", "send", "--item", "i"}, "flag"},
		{"dispatch-capability", []string{"orchestration", "send", "--dispatch-capability", "x"}, "flag"},
		{"create command", []string{"terminal", "create", "--command", "bash"}, "flag"},
		{"create shell", []string{"terminal", "create", "--shell", "/bin/sh"}, "flag"},
		{"create focus", []string{"terminal", "create", "--focus"}, "flag"},
		{"flag from another pair", []string{"terminal", "read", "--text", "x"}, "flag"},
		{"short flag", []string{"terminal", "read", "-t", "term_1"}, "flag"},
		// Smuggling through syntax.
		{"equals form", []string{"orchestration", "reply", "--body=x"}, "flag"},
		{"equals stdin", []string{"orchestration", "reply", "--body-file=-"}, "flag"},
		{"double dash", []string{"orchestration", "check", "--"}, "flag"},
		{"positional", []string{"terminal", "send", "--terminal", "term_1", "extra"}, "argument"},
		{"switch with value", []string{"orchestration", "check", "--json", "true"}, "argument"},
		{"repeated flag", []string{"orchestration", "send", "--body", "a", "--body", "b"}, "more than once"},
		{"missing value", []string{"orchestration", "reply", "--id"}, "needs a value"},
		// Leading-dash values: a value must never read as a flag.
		{"dash body", []string{"orchestration", "reply", "--body", "-rf"}, "value for --body"},
		{"flag as subject", []string{"orchestration", "send", "--subject", "--pairing-code", "abc"}, "value for --subject"},
		{"dash text", []string{"terminal", "send", "--text", "--on"}, "value for --text"},
		{"dash worktree", []string{"terminal", "create", "--worktree", "-x"}, "value for --worktree"},
		{"lone dash body", []string{"orchestration", "reply", "--body", "-"}, "value for --body"},
		// --body-file takes only "-".
		{"body-file path", []string{"orchestration", "reply", "--body-file", "/etc/shadow"}, "value for --body-file"},
		{"body-file relative", []string{"orchestration", "send", "--body-file", "notes.md"}, "value for --body-file"},
		{"body-file double dash", []string{"orchestration", "send", "--body-file", "--"}, "value for --body-file"},
		{"body-file dev stdin", []string{"orchestration", "send", "--body-file", "/dev/stdin"}, "value for --body-file"},
		// Value patterns and choices.
		{"bot recipient", []string{"orchestration", "send", "--to", "bot:chief"}, "value for --to"},
		{"group recipient", []string{"orchestration", "send", "--to", "@all"}, "value for --to"},
		{"type dispatch", []string{"orchestration", "send", "--type", "dispatch"}, "value for --type"},
		{"bad outcome", []string{"orchestration", "send", "--outcome", "maybe"}, "value for --outcome"},
		{"id with space", []string{"terminal", "read", "--terminal", "term 1"}, "value for --terminal"},
		{"id with slash", []string{"orchestration", "reply", "--id", "../x"}, "value for --id"},
		{"number with sign", []string{"terminal", "read", "--limit", "+5"}, "value for --limit"},
		{"number too long", []string{"terminal", "read", "--limit", "1234567890"}, "value for --limit"},
		{"types with space", []string{"orchestration", "check", "--types", "a, b"}, "value for --types"},
		{"recipient newline", []string{"orchestration", "send", "--to", "run:x\nbot:y"}, "value for --to"},
		// NUL bytes anywhere.
		{"nul in value", []string{"orchestration", "reply", "--body", "a\x00--pairing-code"}, "NUL"},
		{"nul in group", []string{"orchestration\x00", "check"}, "NUL"},
		{"nul in flag", []string{"terminal", "read", "--json\x00"}, "NUL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := orcaseat.Validate(tc.args)
			if !errors.Is(err, orcaseat.ErrRefused) {
				t.Fatalf("Validate(%q) = %v, want ErrRefused", tc.args, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate(%q) message %q lacks %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestValidateMessageNeverEchoesLongValues(t *testing.T) {
	secret := strings.Repeat("s", 200) + "TAIL"
	err := orcaseat.Validate([]string{"terminal", "close", secret})
	if err == nil {
		t.Fatal("want refusal")
	}
	long := strings.Repeat("x", 100) + "TAIL"
	err = orcaseat.Validate([]string{"orchestration", "check", long})
	if err == nil || strings.Contains(err.Error(), "TAIL") {
		t.Fatalf("message repeats a long token: %v", err)
	}
	err = orcaseat.Validate([]string{"orchestration", "reply", "--body", "-" + secret})
	if err == nil || strings.Contains(err.Error(), "sss") {
		t.Fatalf("message repeats a refused value: %v", err)
	}
}

func TestAllowedPairsAreExactlySix(t *testing.T) {
	var got []string
	for _, p := range orcaseat.AllowedPairs() {
		got = append(got, p.String())
	}
	want := []string{
		"orchestration check", "orchestration reply", "orchestration send",
		"terminal create", "terminal send", "terminal read",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("AllowedPairs = %q, want %q", got, want)
	}
	if orcaseat.AllowedFlags(orcaseat.Pair{Group: "terminal", Action: "close"}) != nil {
		t.Fatal("terminal close has flags")
	}
}

func TestAllowedFlagsExcludeRemoteAndFileFlags(t *testing.T) {
	forbidden := []string{
		"--pairing-code", "--environment", "--on", "--on-client", "--file", "--payload",
		"--chat", "--item", "--dispatch-capability", "--command", "--shell", "--focus",
	}
	for _, p := range orcaseat.AllowedPairs() {
		flags := orcaseat.AllowedFlags(p)
		if !slices.Contains(flags, "--help") {
			t.Errorf("%s lacks --help", p)
		}
		for _, f := range forbidden {
			if slices.Contains(flags, f) {
				t.Errorf("%s allows %s", p, f)
			}
		}
	}
}

func TestShow(t *testing.T) {
	cases := map[string]string{
		"plain":                   `"plain"`,
		"a\nb\tc\x1b":             `"a?b?c?"`,
		strings.Repeat("y", 45):   `"` + strings.Repeat("y", 40) + `..."`,
		"\u0085next":              `"?next"`,
		string([]byte{0xff, 'a'}): `"?a"`,
	}
	for in, want := range cases {
		if got := orcaseat.Show(in); got != want {
			t.Errorf("Show(%q) = %s, want %s", in, got, want)
		}
	}
}

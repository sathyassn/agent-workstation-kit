package orcaseat

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ErrRefused reports an argument list outside the allowlist. The wrapper
// exits 2 on it before it looks for the Orca CLI.
var ErrRefused = errors.New("refused")

// Pair is one allowed subcommand: a command group and its action.
type Pair struct {
	Group  string
	Action string
}

// String is the pair as typed on the command line.
func (p Pair) String() string { return p.Group + " " + p.Action }

// Command groups, actions and flags that appear in more than one place.
const (
	groupOrchestration = "orchestration"
	groupTerminal      = "terminal"
	actionSend         = "send"

	flagFull         = "--full"
	flagRetryRequest = "--retry-request"
	flagBody         = "--body"
	flagBodyFile     = "--body-file"
	flagFrom         = "--from"
	flagRun          = "--run"
	flagTerminal     = "--terminal"
	flagInterrupt    = "--interrupt"
)

// The allowed pairs.
var (
	pairCheck          = Pair{Group: groupOrchestration, Action: "check"}
	pairReply          = Pair{Group: groupOrchestration, Action: "reply"}
	pairSend           = Pair{Group: groupOrchestration, Action: actionSend}
	pairTerminalCreate = Pair{Group: groupTerminal, Action: "create"}
	pairTerminalSend   = Pair{Group: groupTerminal, Action: actionSend}
	pairTerminalRead   = Pair{Group: groupTerminal, Action: "read"}
)

// valueKind says what a flag accepts.
type valueKind int

const (
	kindSwitch  valueKind = iota // takes no value
	kindText                     // any text without NUL that does not start with "-"
	kindStdin                    // only "-": a body read from stdin, never a file path
	kindPattern                  // matches a fixed pattern
	kindChoice                   // one of a fixed list
)

// rule is what one flag accepts.
type rule struct {
	kind    valueKind
	pattern *regexp.Regexp
	choices []string
}

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@-]{0,199}$`)
	numberPattern = regexp.MustCompile(`^[0-9]{1,9}$`)
	typesPattern  = regexp.MustCompile(`^[a-z_]+(,[a-z_]+)*$`)
	// Recipients a seat may mail: its Run, a Dispatch, an Orca session or a
	// terminal handle. Not bots, groups (@all) or legacy handles.
	recipientPattern = regexp.MustCompile(`^(run:|dispatch:|orca_session_id:|term_)[A-Za-z0-9_.:-]{1,200}$`)
)

var (
	switchRule = rule{kind: kindSwitch}
	textRule   = rule{kind: kindText}
	stdinRule  = rule{kind: kindStdin}
	idRule     = rule{kind: kindPattern, pattern: idPattern}
	numberRule = rule{kind: kindPattern, pattern: numberPattern}
)

func choice(values ...string) rule { return rule{kind: kindChoice, choices: values} }

// allowlist is the table of allowed pairs and their flags. It follows each
// pair's `orca <pair> --help`; a flag Orca adds later stays refused until it
// is added here. Left out on purpose: flags that send the call to another
// Orca server (--pairing-code, --environment, --on, --on-client), flags that
// make the Orca CLI read a file outside the sandbox (--file, --body-file with
// a path), --payload, --chat, --item, --dispatch-capability, --type dispatch,
// bot and group recipients, and terminal create --command, --shell, --focus.
func allowlist() map[Pair]map[string]rule {
	common := func(extra map[string]rule) map[string]rule {
		flags := map[string]rule{"--help": switchRule, "--json": switchRule}
		for name, r := range extra {
			flags[name] = r
		}
		return flags
	}
	return map[Pair]map[string]rule{
		pairCheck: common(map[string]rule{
			flagFull: switchRule, flagTerminal: idRule, flagRun: idRule, "--ack": idRule,
			flagRetryRequest: idRule, "--unread": switchRule, "--peek": switchRule,
			"--all": switchRule, "--types": {kind: kindPattern, pattern: typesPattern},
			"--format": switchRule, "--wait": switchRule, "--timeout-ms": numberRule,
		}),
		pairReply: common(map[string]rule{
			flagFull: switchRule, "--id": idRule, flagBody: textRule, flagBodyFile: stdinRule,
			flagRun: idRule, flagFrom: idRule, flagRetryRequest: idRule,
		}),
		pairSend: common(map[string]rule{
			flagFull: switchRule, "--subject": textRule,
			"--to":  {kind: kindPattern, pattern: recipientPattern},
			"--for": idRule, flagRun: idRule, flagFrom: idRule,
			flagBody: textRule, flagBodyFile: stdinRule,
			"--type": choice("status", "worker_done", "escalation", "handoff", "question",
				"merge_ready", "decision_gate"),
			"--priority":  choice("normal", "high", "urgent"),
			"--thread-id": idRule, "--task-id": idRule, "--dispatch-id": idRule,
			"--outcome":        choice("succeeded", "failed"),
			"--files-modified": textRule, "--report-path": textRule, "--phase": textRule,
			flagRetryRequest: idRule, flagInterrupt: switchRule,
			"--delivery": choice("queue", "immediate"),
		}),
		pairTerminalCreate: common(map[string]rule{
			"--worktree": textRule, "--title": textRule, "--keep-open": switchRule,
		}),
		pairTerminalSend: common(map[string]rule{
			flagTerminal: idRule, "--text": textRule, "--enter": switchRule,
			flagInterrupt: switchRule, "--wait-submit": numberRule, flagRetryRequest: idRule,
		}),
		pairTerminalRead: common(map[string]rule{
			flagTerminal: idRule, "--cursor": numberRule, "--limit": numberRule,
			"--screen": switchRule,
		}),
	}
}

// AllowedPairs lists the allowed pairs in a fixed order.
func AllowedPairs() []Pair {
	return []Pair{pairCheck, pairReply, pairSend, pairTerminalCreate, pairTerminalSend, pairTerminalRead}
}

// AllowedFlags lists the flags allowed for pair, sorted, or nil when the
// pair is not allowed.
func AllowedFlags(p Pair) []string {
	flags, ok := allowlist()[p]
	if !ok {
		return nil
	}
	names := make([]string, 0, len(flags))
	for name := range flags {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Validate checks args, the wrapper's arguments without the program name,
// against the allowlist. It returns nil when every argument is allowed, and
// an error wrapping ErrRefused otherwise. The message never repeats a whole
// value.
func Validate(args []string) error {
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return fmt.Errorf("%w: an argument contains a NUL byte", ErrRefused)
		}
	}
	if len(args) < 2 {
		return fmt.Errorf("%w: needs a subcommand pair, for example: orchestration check", ErrRefused)
	}
	pair := Pair{Group: args[0], Action: args[1]}
	table := allowlist()
	flags, ok := table[pair]
	if !ok {
		names := make([]string, 0, len(table))
		for _, p := range AllowedPairs() {
			names = append(names, p.String())
		}
		return fmt.Errorf("%w: subcommand %s %s is not allowed (allowed: %s)",
			ErrRefused, Show(args[0]), Show(args[1]), strings.Join(names, ", "))
	}
	seen := make(map[string]bool, len(args))
	rest := args[2:]
	for i := 0; i < len(rest); i++ {
		token := rest[i]
		r, known := flags[token]
		if !known {
			what := "argument"
			if strings.HasPrefix(token, "-") {
				what = "flag"
			}
			return fmt.Errorf("%w: %s %s is not allowed for %s", ErrRefused, what, Show(token), pair)
		}
		if seen[token] {
			return fmt.Errorf("%w: flag %s given more than once", ErrRefused, token)
		}
		seen[token] = true
		if r.kind == kindSwitch {
			continue
		}
		i++
		if i >= len(rest) {
			return fmt.Errorf("%w: flag %s needs a value", ErrRefused, token)
		}
		if !r.accepts(rest[i]) {
			return fmt.Errorf("%w: value for %s is not allowed", ErrRefused, token)
		}
	}
	return nil
}

// accepts reports whether value is allowed for the rule.
func (r rule) accepts(value string) bool {
	if r.kind == kindStdin {
		return value == "-"
	}
	// A value that looks like a flag could be read as one by Orca's parser.
	if strings.HasPrefix(value, "-") {
		return false
	}
	switch r.kind {
	case kindText:
		return true
	case kindChoice:
		return slices.Contains(r.choices, value)
	case kindPattern:
		return r.pattern.MatchString(value)
	default:
		return false
	}
}

// Show renders a refused token for a message: printable, quoted and at most
// 40 characters, never a whole long value.
func Show(token string) string {
	var b strings.Builder
	count := 0
	for _, ch := range token {
		if count == 40 {
			b.WriteString("...")
			break
		}
		if ch < 0x20 || ch == 0x7f || (ch >= 0x80 && ch < 0xa0) || ch == '�' {
			ch = '?'
		}
		b.WriteRune(ch)
		count++
	}
	return fmt.Sprintf("%q", b.String())
}

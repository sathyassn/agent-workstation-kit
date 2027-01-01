package agentplacement

import "strings"

// The hook must never end a login, whatever happened to the wrapper. exec has no way
// back, so the hook does not exec the wrapper:
//
//  1. tryScript asks the wrapper whether this shell is inside already, and lets it run
//     one command. Both have startLimit seconds. Without the right answer this shell
//     goes on outside the ceiling and says so.
//  2. This shell becomes startScript, a small sh that starts the wrapper with the new
//     shell and waits. The new shell reports from the block in its startup file. If the
//     wrapper ends before that or needs longer than startLimit, sh becomes a normal
//     shell outside the ceiling, which says so.
//
// That sh stays outside the ceiling and does nothing until the terminal closes.

const (
	// guardVar keeps a placed shell from placing itself again. It is 1 only in a shell
	// inside the ceiling. The wrapper gives a shell that it starts outside a 0.
	guardVar = "WSKIT_AGENT_PLACED"
	// startVar tells a new shell whom to report to: the process IDs of the timer and of
	// the waiting sh. notPlaced in it says that the start inside the ceiling failed.
	startVar  = "WSKIT_AGENT_START"
	notPlaced = "none"
	// levelVar carries SHLVL over the shells of the start, because lines of the person
	// can depend on it.
	levelVar = "WSKIT_AGENT_LEVEL"

	// triedWord is in the command that the hook lets the wrapper run.
	triedWord = "exit 72"

	// timerLoop ends the process pid after 10 seconds, and itself when pid is gone.
	timerLoop = "n=0; while [ $n -lt 10 ]; do sleep 1; kill -0 $pid || exit; n=$((n + 1)); done; kill -9 $pid"

	// tryScript gets the wrapper and the shell to start. It exits with 71 when it runs
	// inside the ceiling, with 72 when the wrapper works, and with 1 otherwise. An
	// empty file ends with 0 whatever it is asked, so its yes counts only when it also
	// runs a command.
	tryScript = `limited() {
  "$@" & pid=$!
  (` + timerLoop + `) & timer=$!
  wait $pid; got=$?
  kill $timer
  return $got
}
[ -x "$2" ] || exit 1
limited "$1" --inside; inside=$?
[ $inside = 137 ] && exit 1
limited "$1" /bin/sh -c "[ -n \"\$` + guardVar + `\" ] && ` + triedWord + `"
[ $? = 72 ] || exit 1
[ $inside = 0 ] && exit 71
exit 72
`

	// timedStart gets the process ID of the waiting sh and the command to become.
	timedStart = `pid=$$
(` + timerLoop + `) </dev/null >/dev/null 2>&1 &
` + startVar + `="$! $1"; export ` + startVar + `
shift
exec "$@"
`

	// startScriptPassing is the startScript of thirdHookBody, which also passed on -c, a
	// command, its $0 and its arguments. It never changes.
	startScriptPassing = `begun=
` + levelVar + `=$5; export ` + levelVar + `
trap "begun=1" USR1
trap : INT QUIT
_wskit_start=$1 _wskit_wrapper=$2 _wskit_shell=$3 _wskit_flags=$4
shift 5
{ /bin/sh -c "$_wskit_start" wskit $$ "$_wskit_wrapper" "$_wskit_shell" "$_wskit_flags" "$@" 2>&3 3>&-; } 3>&2 2>/dev/null
got=$?
[ -n "$begun" ] && exit $got
` + startVar + `=` + notPlaced + `; export ` + startVar + `
exec "$_wskit_shell" "$_wskit_flags" "$@"
`

	// startScript gets timedStart, the wrapper, the shell, its option and SHLVL. Ctrl-C
	// during the start ends the wrapper and not this sh. secondHookBody has it too, so it
	// never changes.
	startScript = `begun=
` + levelVar + `=$5; export ` + levelVar + `
trap "begun=1" USR1
trap : INT QUIT
{ /bin/sh -c "$1" wskit $$ "$2" "$3" "$4" 2>&3 3>&-; } 3>&2 2>/dev/null
got=$?
[ -n "$begun" ] && exit $got
` + startVar + `=` + notPlaced + `; export ` + startVar + `
exec "$3" "$4"
`
)

// blockVersion is a version of the block that placingBody writes.
type blockVersion int

const (
	// blockLosingCommands came after 1.0.0-alpha.1. It started a shell that was given a
	// command again without the command, so the command was lost.
	blockLosingCommands blockVersion = iota
	// blockPassingCommands gave zsh its command on, but lost its options, and could run
	// the command a second time outside when the placed shell read no startup file.
	blockPassingCommands
	// blockKeepingCommands left a shell with a command alone, but started zsh -ie again
	// without -e, and bash -i script.sh again without the script.
	blockKeepingCommands
	// blockPlainOnly was the fourth block after 1.0.0-alpha.1. It left non-plain
	// shells alone, but looked up -bash and -zsh on PATH after /etc/profile or
	// /etc/zprofile could reorder PATH.
	blockPlainOnly
	// blockAccountShell is the present one. It prefers $BASH (and $SHELL for a
	// login shell started with -) before falling back to PATH.
	blockAccountShell
)

// Plain shells: the option letters in $- of an interactive shell, also a login shell,
// that got no option of its own. Other letters, such as e of -e, make the block leave
// the shell alone.
const (
	zshPlainLetters  = "569XZilms"
	bashPlainLetters = "himBHls"
	// The letters of the defaults, in the order of $-. An option that begins with
	// +, such as +H, takes one away, and then the shell is left alone too.
	zshDefaultLetters  = "*5*6*9*X*Z*"
	bashDefaultLetters = "*h*B*H*"
)

// hookBody is the block body for one shell. It acts only in a plain interactive shell:
// no command, no script, no arguments and no option other than interactive and login,
// and never when the guard is set. A login shell starts a login shell. Every other
// shell, such as zsh -ilc env, zsh -ie or bash -i script.sh, stays as it is: it runs
// once, with all its options, outside the ceiling unless it was started inside. The
// bash body stays POSIX so .profile still parses under sh, which skips it.
func hookBody(kind shellKind, wrapper string) string {
	return placingBody(kind, wrapper, blockAccountShell)
}

// secondHookBody, thirdHookBody, fourthHookBody and fifthHookBody are what earlier
// versions of the kit wrote. They never change.
func secondHookBody(kind shellKind, wrapper string) string {
	return placingBody(kind, wrapper, blockLosingCommands)
}

func thirdHookBody(kind shellKind, wrapper string) string {
	return placingBody(kind, wrapper, blockPassingCommands)
}

func fourthHookBody(kind shellKind, wrapper string) string {
	return placingBody(kind, wrapper, blockKeepingCommands)
}

func fifthHookBody(kind shellKind, wrapper string) string {
	return placingBody(kind, wrapper, blockPlainOnly)
}

func placingBody(kind shellKind, wrapper string, version blockVersion) string {
	start := startScript
	// keeps lets a shell with a command go on as it is. In blockPassingCommands, given
	// says that zsh has a command, command is what the new shell got after its options,
	// and zshOwnShell found the shell, because ZSH_ARGZERO was the $0 of the command.
	const bashLeavesCommands = ` && [ -z "${BASH_EXECUTION_STRING+x}" ]`
	given, command, zshOwnShell, zshKeeps, bashKeeps := "false", "", "", "", ""
	switch version {
	case blockLosingCommands:
	case blockPassingCommands:
		start = startScriptPassing
		given, command = "[[ -n ${ZSH_EXECUTION_STRING+x} ]]", ` -c "$ZSH_EXECUTION_STRING" "$ZSH_ARGZERO" "$@"`
		zshOwnShell = "  " + given + " && _wskit_shell=zsh\n"
		bashKeeps = bashLeavesCommands
	case blockKeepingCommands:
		zshKeeps, bashKeeps = " && -z ${ZSH_EXECUTION_STRING+x}", bashLeavesCommands
	case blockPlainOnly, blockAccountShell:
		// zsh names a command in ZSH_EXECUTION_STRING and a script in ZSH_SCRIPT. Its
		// shinstdin option is off in every startup file, so it says nothing here.
		zshKeeps = " && -z ${ZSH_EXECUTION_STRING+x} && -z ${ZSH_SCRIPT+x} && $# -eq 0 && $- != *[^" + zshPlainLetters + "]*" +
			" && $- == " + zshDefaultLetters
		// bash runs a script under the name of the script, so $0 names bash only without.
		// bash 3, the bash of macOS, shows neither -e nor a script to its startup files,
		// so the block leaves it alone.
		bashKeeps = bashLeavesCommands + ` && [ "$#" -eq 0 ] && case ${BASH_VERSION%%.*}:${0##*/}:$- in [0-3]:*) false ;;` +
			` *:bash:*[!` + bashPlainLetters + `]*|*:-bash:*[!` + bashPlainLetters + `]*) false ;; *:bash:*|*:-bash:*) : ;; *) false ;; esac` +
			` && case $- in ` + bashDefaultLetters + `) : ;; *) false ;; esac`
	}
	w := shellQuote(wrapper)
	// Only this shell gets the 0, so a shell that starts later tries again.
	outside := guardVar + "=0\n" +
		"echo " + shellQuote("wskit: "+wrapper+" does not start a shell, so this shell runs outside the agent-work ceiling. "+
		"To check it, run: wskit agent-placement verify") + " >&2\n"
	// A shell that comes too late has no terminal any more: another one has it.
	begin := "if [ \"$" + startVar + "\" != " + notPlaced + " ]; then\n" +
		"  kill -USR1 \"${" + startVar + "%% *}\" 2>/dev/null || exit 1\n" +
		"  kill -USR1 \"${" + startVar + "#* }\"\n" +
		"fi\n" +
		"SHLVL=$" + levelVar + "\n" +
		"unset " + startVar + " " + levelVar + "\n" +
		// With a 0 the wrapper started this shell outside, and it said why.
		"if [ -z \"${" + guardVar + ":-}\" ]; then\n" + indent("  ", outside) + "fi\n"
	place := func(login string, passOn bool) string {
		run := "exec /bin/sh -c " + shellQuote(start) + " wskit " + shellQuote(timedStart) + " " + w +
			" \"$_wskit_shell\" \"$_wskit_flags\" \"$SHLVL\""
		if passOn && command != "" {
			run = "if " + given + "; then\n      " + run + command + "\n    fi\n    " + run
		}
		return "_wskit_got=0\n" +
			"/bin/sh -c " + shellQuote(tryScript) + " wskit " + w + " \"$_wskit_shell\" </dev/null >/dev/null 2>&1 || _wskit_got=$?\n" +
			"case $_wskit_got in\n" +
			"  71) " + guardVar + "=1; export " + guardVar + " ;;\n" +
			"  72)\n" +
			"    _wskit_flags=-i\n" +
			"    if " + login + "; then _wskit_flags=-il; fi\n" +
			"    " + run + "\n" +
			"    ;;\n" +
			"  *)\n" + indent("    ", outside) +
			"    ;;\n" +
			"esac\n" +
			"unset _wskit_shell _wskit_got\n"
	}
	head := "# Starts interactive shells inside the agent-work ceiling.\n" +
		"# Revert the agent-placement unit to remove this block.\n"
	if kind == shellZsh {
		findZsh := "  _wskit_shell=${ZSH_ARGZERO#-}\n" +
			zshOwnShell +
			"  [[ $_wskit_shell == /* ]] || _wskit_shell=${commands[$_wskit_shell]:-zsh}\n"
		if version == blockAccountShell {
			// sshd and login set SHELL to the account's shell and start it with a
			// leading dash before /etc/zprofile can reorder PATH. For a login shell
			// started with the dash, use SHELL when it is absolute, has the same
			// base name and is an executable regular file; otherwise keep the PATH
			// lookup.
			// Who sets SHELL in an own start file to another shell of the same name
			// gets that shell after a login.
			// Known limit: who starts another bash or zsh by hand as a login shell
			// (exec -l) than the account's own can get the account's shell.
			findZsh = "  _wskit_shell=${ZSH_ARGZERO#-}\n" +
				"  if [[ $_wskit_shell != /* ]]; then\n" +
				"    if [[ $ZSH_ARGZERO == -* && ${SHELL:-} == /* && ${SHELL##*/} == \"$_wskit_shell\" && -f $SHELL && -x $SHELL ]]; then\n" +
				"      _wskit_shell=$SHELL\n" +
				"    else\n" +
				"      _wskit_shell=${commands[$_wskit_shell]:-zsh}\n" +
				"    fi\n" +
				"  fi\n"
		}
		return head +
			"if [[ -o interactive && -n ${" + startVar + ":-} ]]; then\n" +
			indent("  ", begin) +
			"elif [[ -o interactive && -z ${" + guardVar + ":-}" + zshKeeps + " && -x " + w + " ]]; then\n" +
			findZsh +
			indent("  ", place("[[ -o login ]]", true)) +
			"fi\n"
	}
	// GNU bash invoked as sh (such as macOS /bin/sh) sets BASH_VERSION and
	// does not enter POSIX mode until after reading .profile, so skip when
	// invoked as sh or already in POSIX mode.
	findBash := "            _wskit_shell=${0#-}\n" +
		"            case $_wskit_shell in\n" +
		"              /*) ;;\n" +
		"              *) _wskit_shell=$(command -v -- \"$_wskit_shell\" 2>/dev/null) ;;\n" +
		"            esac\n" +
		"            case $_wskit_shell in /*) ;; *) _wskit_shell=$BASH ;; esac\n"
	if version == blockAccountShell {
		// sshd and login start the account's shell with a leading dash and set
		// SHELL to it; bash sets BASH before /etc/profile can reorder PATH (from
		// the account's passwd shell for -bash, or from the initial PATH without
		// the dash). For -bash, check both BASH and SHELL under the three rules
		// (absolute, same base name, executable regular file): take the path when
		// both agree or only one holds, and fall back to the PATH lookup when both
		// hold and differ so a contradiction never leaves anybody worse off. For
		// bash without the dash, check BASH only.
		// Who sets SHELL in an own start file to another shell of the same name
		// gets that shell after a login.
		// Known limit: who starts another bash or zsh by hand as a login shell
		// (exec -l) than the account's own can get the account's shell.
		findBash = "            _wskit_shell=${0#-}\n" +
			"            case $_wskit_shell in\n" +
			"              /*) ;;\n" +
			"              *)\n" +
			"                _wskit_bash=\n" +
			"                case ${BASH:-} in\n" +
			"                  /*) [ \"${BASH##*/}\" = \"$_wskit_shell\" ] && [ -f \"$BASH\" ] && [ -x \"$BASH\" ] && _wskit_bash=$BASH ;;\n" +
			"                esac\n" +
			"                _wskit_env=\n" +
			"                case $0 in\n" +
			"                  -*)\n" +
			"                    case ${SHELL:-} in\n" +
			"                      /*) [ \"${SHELL##*/}\" = \"$_wskit_shell\" ] && [ -f \"$SHELL\" ] && [ -x \"$SHELL\" ] && _wskit_env=$SHELL ;;\n" +
			"                    esac\n" +
			"                    ;;\n" +
			"                esac\n" +
			"                if [ -n \"$_wskit_bash\" ] && [ -n \"$_wskit_env\" ]; then\n" +
			"                  if [ \"$_wskit_bash\" = \"$_wskit_env\" ]; then\n" +
			"                    _wskit_shell=$_wskit_bash\n" +
			"                  else\n" +
			"                    _wskit_shell=$(command -v -- \"$_wskit_shell\" 2>/dev/null)\n" +
			"                  fi\n" +
			"                elif [ -n \"$_wskit_bash\" ]; then\n" +
			"                  _wskit_shell=$_wskit_bash\n" +
			"                elif [ -n \"$_wskit_env\" ]; then\n" +
			"                  _wskit_shell=$_wskit_env\n" +
			"                else\n" +
			"                  _wskit_shell=$(command -v -- \"$_wskit_shell\" 2>/dev/null)\n" +
			"                fi\n" +
			"                unset _wskit_bash _wskit_env\n" +
			"                ;;\n" +
			"            esac\n" +
			"            case $_wskit_shell in /*) ;; *) _wskit_shell=$BASH ;; esac\n"
	}
	return head +
		"if [ -n \"${BASH_VERSION:-}\" ] && [ -z \"${POSIXLY_CORRECT+x}\" ]; then\n" +
		"  case ${0#-} in\n" +
		"    sh|*/sh) ;;\n" +
		"    *)\n" +
		"      case $- in\n" +
		"        *i*)\n" +
		"          if shopt -qo posix 2>/dev/null; then\n" +
		"            :\n" +
		"          elif [ -n \"${" + startVar + ":-}\" ]; then\n" +
		indent("            ", begin) +
		"          elif [ -z \"${" + guardVar + ":-}\" ]" + bashKeeps + " && [ -x " + w + " ]; then\n" +
		findBash +
		indent("            ", place("shopt -q login_shell", false)) +
		"          fi\n" +
		"          ;;\n" +
		"      esac\n" +
		"      ;;\n" +
		"  esac\n" +
		"fi\n"
}

// indent puts by in front of every line of text.
func indent(by, text string) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		b.WriteString(by + line)
	}
	return b.String()
}

package power

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Answer is what the check found out about one fact.
type Answer string

// Answers. AnswerNotKnown is never shown as good news.
const (
	AnswerYes      Answer = "yes"
	AnswerNo       Answer = "no"
	AnswerNotKnown Answer = "not known"
)

// FactName names one fact of the check.
type FactName string

// Facts, in the order in which they matter after a power cut.
const (
	FactStartsAgain    FactName = "starts-after-power-failure"
	FactDiskEncryption FactName = "disk-encryption-on"
	FactPersonUnlocks  FactName = "named-person-can-unlock"
	FactRemoteLogin    FactName = "remote-login-on"
	FactColdStart      FactName = "cold-start-confirmed"
)

// Fact is one answer with a short reason. A detail holds counts at most, and
// never an account name, an address or the text of a system command.
type Fact struct {
	Name     FactName `json:"name"`
	Question string   `json:"question"`
	Answer   Answer   `json:"answer"`
	Detail   string   `json:"detail"`
}

// ComebackReport is the result of the check.
type ComebackReport struct {
	Facts []Fact `json:"facts"`
	// PersonMust says what no program can do after a power cut.
	PersonMust string `json:"person_must"`
}

// PersonMustText is part of every report, whatever the answers are.
const PersonMustText = "After each power cut a person must unlock the disk and sign in to the agent desktop. " +
	"The kit cannot do this, and nothing that needs the desktop runs before it is done."

// All reports whether every answer is a.
func (r ComebackReport) All(a Answer) bool {
	return !slices.ContainsFunc(r.Facts, func(f Fact) bool { return f.Answer != a })
}

// Any reports whether at least one answer is a.
func (r ComebackReport) Any(a Answer) bool {
	return slices.ContainsFunc(r.Facts, func(f Fact) bool { return f.Answer == a })
}

// ComebackInput is what the person's configuration says.
type ComebackInput struct {
	// People are the accounts of named people, from the configuration.
	People []string
	// ColdStartConfirmed is the date a person wrote, as YYYY-MM-DD.
	ColdStartConfirmed string
	// Now is the time of the check.
	Now time.Time
}

const (
	fdesetupBin  = "/usr/bin/fdesetup"
	launchctlBin = "/bin/launchctl"
	sshdService  = "com.openssh.sshd"

	// launchctlNotFound is the exit code of launchctl for a service that is
	// not loaded.
	launchctlNotFound = 113

	comebackTimeout = 10 * time.Second
)

var (
	unlockLine   = regexp.MustCompile(`^([^,\s]+),[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$`)
	sshdOverride = regexp.MustCompile(`(?m)^\s*"` + regexp.QuoteMeta(sshdService) + `" => (\S+)\s*$`)
)

// Comeback tells for each fact whether this Mac comes back after a power
// cut. It only reads. A fact that a command refuses, answers in an unknown
// way or does not answer in time is not known.
func (u *Unit) Comeback(ctx context.Context, in ComebackInput) (ComebackReport, error) {
	if err := ctx.Err(); err != nil {
		return ComebackReport{}, fmt.Errorf("check the return after a power cut: %w", err)
	}
	encryption := u.diskEncryption(ctx)
	report := ComebackReport{
		Facts: []Fact{
			u.startsAgain(ctx),
			encryption,
			u.personUnlocks(ctx, encryption.Answer, in.People),
			u.remoteLogin(ctx),
			coldStart(in),
		},
		PersonMust: PersonMustText,
	}
	if err := ctx.Err(); err != nil {
		return ComebackReport{}, fmt.Errorf("check the return after a power cut: %w", err)
	}
	return report, nil
}

func (u *Unit) startsAgain(ctx context.Context) Fact {
	f := Fact{Name: FactStartsAgain, Question: "Does the Mac start by itself after a power failure?", Answer: AnswerNotKnown}
	live, err := u.provider.Settings(ctx)
	switch {
	case err != nil:
		f.Detail = "The power settings could not be read."
	case !live.Restart.Known:
		f.Detail = "This Mac does not report the setting. A person looks in System Settings, Energy."
	case live.Restart.Value == platform.PowerValueStartAfterFailure:
		f.Answer, f.Detail = AnswerYes, "The setting is on for wall power."
	default:
		f.Answer, f.Detail = AnswerNo, "The setting is off for wall power."
	}
	return f
}

func (u *Unit) diskEncryption(ctx context.Context) Fact {
	f := Fact{Name: FactDiskEncryption, Question: "Is disk encryption on?", Answer: AnswerNotKnown,
		Detail: "FileVault gave no clear answer."}
	out, code, err := u.read(ctx, fdesetupBin, "status")
	if err != nil || code != 0 {
		return f
	}
	// Anything besides these two texts, such as a second line about work in
	// progress, is not a clear answer.
	switch strings.TrimSpace(out) {
	case "FileVault is On.":
		f.Answer, f.Detail = AnswerYes, "FileVault is on."
	case "FileVault is Off.":
		f.Answer, f.Detail = AnswerNo, "FileVault is off."
	default:
		f.Detail = "FileVault says more than on or off, for example that work is in progress. A person looks in System Settings, Privacy & Security."
	}
	return f
}

func (u *Unit) personUnlocks(ctx context.Context, encryption Answer, people []string) Fact {
	f := Fact{Name: FactPersonUnlocks, Question: "Can at least one named person unlock the disk?", Answer: AnswerNotKnown}
	if encryption == AnswerNo {
		f.Answer, f.Detail = AnswerNo, "Disk encryption is off, so nobody is set up to unlock the disk."
		return f
	}
	out, code, err := u.read(ctx, fdesetupBin, "list")
	if err != nil || code != 0 {
		f.Detail = "Only an administrator can read who may unlock the disk. Run this check with sudo."
		return f
	}
	allowed := []string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := unlockLine.FindStringSubmatch(line)
		if m == nil {
			f.Detail = "The list of accounts that may unlock the disk has an unknown form."
			return f
		}
		allowed = append(allowed, m[1])
	}
	total := strconv.Itoa(len(allowed))
	named := 0
	for _, name := range slices.Compact(slices.Sorted(slices.Values(people))) {
		if slices.Contains(allowed, name) {
			named++
		}
	}
	switch {
	case len(allowed) == 0:
		f.Answer, f.Detail = AnswerNo, "No account may unlock the disk."
	case len(people) == 0:
		f.Detail = "Accounts that may unlock the disk: " + total + ". The configuration names no people, so it is not known whether one of them belongs to a person."
	case named == 0:
		f.Answer, f.Detail = AnswerNo, "Accounts that may unlock the disk: "+total+". None of them belongs to a person named in the configuration."
	default:
		f.Answer, f.Detail = AnswerYes, "Accounts that may unlock the disk: "+total+", of which named people: "+strconv.Itoa(named)+"."
	}
	return f
}

// remoteLogin compares two sources: whether the service is loaded, and
// whether an administrator turned it on or off for good. When they disagree,
// the state after the next start is not known.
func (u *Unit) remoteLogin(ctx context.Context) Fact {
	f := Fact{Name: FactRemoteLogin, Question: "Is Remote Login on?", Answer: AnswerNotKnown,
		Detail: "macOS gave no clear answer about Remote Login."}
	_, code, err := u.read(ctx, launchctlBin, "print", "system/"+sshdService)
	if err != nil || (code != 0 && code != launchctlNotFound) {
		return f
	}
	loaded := code == 0
	out, code, err := u.read(ctx, launchctlBin, "print-disabled", "system")
	if err != nil || code != 0 || !strings.Contains(out, "disabled services = {") {
		return f
	}
	override := ""
	if m := sshdOverride.FindStringSubmatch(out); m != nil {
		override = m[1]
	}
	setOn := override == "enabled" || override == "false"
	setOff := override == "disabled" || override == "true"
	switch {
	case loaded && (setOn || override == ""):
		f.Answer, f.Detail = AnswerYes, "Remote Login is on. The check does not test who may sign in or whether the network is up."
	case !loaded && (setOff || override == ""):
		f.Answer, f.Detail = AnswerNo, "Remote Login is off."
	case setOn || setOff:
		f.Detail = "Remote Login is set one way and runs the other way. A person looks in System Settings, General, Sharing."
	}
	return f
}

func coldStart(in ComebackInput) Fact {
	f := Fact{Name: FactColdStart, Question: "Has a person confirmed one cold start?", Answer: AnswerNotKnown}
	if in.ColdStartConfirmed == "" {
		f.Detail = "No person has written a date. The kit cannot find this out and does not guess it."
		return f
	}
	day, err := time.Parse(time.DateOnly, in.ColdStartConfirmed)
	switch {
	case err != nil:
		f.Detail = "The date in the configuration is not valid."
	case day.After(in.Now):
		f.Answer, f.Detail = AnswerNo, "The date in the configuration is in the future."
	default:
		f.Answer, f.Detail = AnswerYes, "A person wrote the date "+in.ColdStartConfirmed+". The kit did not test it."
	}
	return f
}

func (u *Unit) read(ctx context.Context, argv ...string) (string, int, error) {
	callCtx, cancel := context.WithTimeout(ctx, comebackTimeout)
	defer cancel()
	res, err := u.runner().Run(callCtx, platform.ExecSpec{
		Argv: argv,
		Env:  []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C"},
	})
	if err != nil {
		return "", 0, fmt.Errorf("run %s: %w", argv[0], err)
	}
	if err := callCtx.Err(); err != nil {
		return "", 0, fmt.Errorf("run %s: %w", argv[0], err)
	}
	return res.Stdout, res.ExitCode, nil
}

func (u *Unit) runner() platform.CommandRunner {
	if u.opts.Runner != nil {
		return u.opts.Runner
	}
	return platform.OSCommandRunner{}
}

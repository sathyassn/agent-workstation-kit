package darwin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Installing and starting one desktop app for one account, without
// administrator rights. Every tool is a macOS system program run by its
// absolute path, with a fixed environment and no shell.

// Errors the app tools return. They are sentinels for errors.Is and are
// never reassigned.
var (
	// ErrAppTool reports a macOS tool that failed.
	ErrAppTool = errors.New("macOS tool failed")
	// ErrAppIdentity reports an app that is not signed by the expected maker
	// or that macOS would not open.
	ErrAppIdentity = errors.New("the app is not the expected one")
	// ErrStartEntry reports an invalid request for a start entry.
	ErrStartEntry = errors.New("invalid start entry")
)

const (
	curlBin     = "/usr/bin/curl"
	dittoBin    = "/usr/bin/ditto"
	codesignBin = "/usr/bin/codesign"
	spctlBin    = "/usr/sbin/spctl"
	plutilBin   = "/usr/bin/plutil"
	openBin     = "/usr/bin/open"

	curlHTTPS = "=https"
	appSuffix = ".app"

	connectSeconds  = 30
	downloadSeconds = 3600
	maxRedirects    = 5

	appVersionKey = "CFBundleShortVersionString"
)

var (
	validStartLabel = regexp.MustCompile(`^wskit\.[a-z0-9][a-z0-9-]{0,62}$`)
	validBundleID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,127}$`)
	validTeamID     = regexp.MustCompile(`^[A-Z0-9]{10}$`)
)

// AppTools downloads, unpacks and checks an app and lists processes.
type AppTools struct {
	Runner platform.CommandRunner
}

// Download fetches an https address into dest. It reads no curl settings
// file, follows redirects to https only, and stops above maxBytes.
func (a AppTools) Download(ctx context.Context, url, dest string, maxBytes int64) error {
	if !strings.HasPrefix(url, "https://") {
		return fmt.Errorf("%w: only https downloads are allowed", ErrAppTool)
	}
	_, err := a.run(ctx, []string{
		curlBin, "-q", "--fail", "--silent", "--show-error", "--location",
		"--proto", curlHTTPS, "--proto-redir", curlHTTPS, "--tlsv1.2",
		"--max-redirs", strconv.Itoa(maxRedirects),
		"--connect-timeout", strconv.Itoa(connectSeconds),
		"--max-time", strconv.Itoa(downloadSeconds),
		"--max-filesize", strconv.FormatInt(maxBytes, 10),
		"--output", dest, "--url", url,
	})
	return err
}

// Unpack extracts a zip archive into dir and keeps what a signature covers,
// such as links and extended attributes.
func (a AppTools) Unpack(ctx context.Context, archive, dir string) error {
	_, err := a.run(ctx, []string{dittoBin, "-x", "-k", archive, dir})
	return err
}

// CheckApp verifies the whole signature of an app, that the named team
// signed it as bundleID with an Apple Developer ID, and that macOS would
// open it, which for such an app includes Apple's notarization.
func (a AppTools) CheckApp(ctx context.Context, app, bundleID, teamID string) error {
	req, err := DeveloperIDRequirement(bundleID, teamID)
	if err != nil {
		return err
	}
	for _, argv := range [][]string{
		{codesignBin, "--verify", "--deep", "--strict", "-R", req, app},
		{spctlBin, "--assess", "--type", "execute", app},
	} {
		if _, err := a.run(ctx, argv); err != nil {
			return fmt.Errorf("%w: %w", ErrAppIdentity, err)
		}
	}
	return nil
}

// DeveloperIDRequirement is the code requirement that only an app signed as
// bundleID by the Apple Developer ID team teamID meets.
func DeveloperIDRequirement(bundleID, teamID string) (string, error) {
	if !validBundleID.MatchString(bundleID) || !validTeamID.MatchString(teamID) {
		return "", fmt.Errorf("%w: invalid bundle or team identifier", ErrAppIdentity)
	}
	return `=identifier "` + bundleID + `" and anchor apple generic` +
		` and certificate 1[field.1.2.840.113635.100.6.2.6]` +
		` and certificate leaf[field.1.2.840.113635.100.6.1.13]` +
		` and certificate leaf[subject.OU] = "` + teamID + `"`, nil
}

// AppVersion reads the version an app states in its Info.plist.
func (a AppTools) AppVersion(ctx context.Context, app string) (string, error) {
	out, err := a.run(ctx, []string{plutilBin, "-extract", appVersionKey, "raw", filepath.Join(app, "Contents", "Info.plist")})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (a AppTools) run(ctx context.Context, argv []string) (string, error) {
	name := filepath.Base(argv[0])
	res, err := a.Runner.Run(ctx, platform.ExecSpec{Argv: argv, Env: launchctlEnv()})
	if err != nil {
		return "", fmt.Errorf("run %s: %w", name, err)
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("run %s: %w", name, err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%w: %s exited %d: %s", ErrAppTool, name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, nil
}

// SessionProcess is one process with what tells a terminal apart: its
// terminal device, its age and the full path of its program.
type SessionProcess struct {
	PID      int
	PPID     int
	UID      int
	Nice     int
	Priority int
	Age      time.Duration
	// TTY is empty for a process without a terminal.
	TTY string
	// Path is the program as ps shows it. A login shell starts with a dash.
	Path string
}

// SessionPSArgv lists every process with the fields ParseSessionPS reads.
// It never asks for arguments or the environment, which can hold secrets.
func SessionPSArgv() []string {
	return []string{defaultPS, psAllWithFields, "pid=,ppid=,uid=,nice=,pri=,etime=,tty=,comm="}
}

// SessionProcesses runs ps and parses its output.
func (a AppTools) SessionProcesses(ctx context.Context) ([]SessionProcess, error) {
	out, err := a.run(ctx, SessionPSArgv())
	if err != nil {
		return nil, err
	}
	return ParseSessionPS(out)
}

// ParseSessionPS parses SessionPSArgv output. A program path may contain
// spaces, so everything after the seventh field belongs to it.
func ParseSessionPS(out string) ([]SessionProcess, error) {
	var procs []SessionProcess
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		rest := line
		var fields [7]string
		for i := range fields {
			rest = strings.TrimLeft(rest, " \t")
			end := strings.IndexAny(rest, " \t")
			if end < 0 {
				return nil, fmt.Errorf("%w: unexpected ps line %q", ErrAppTool, line)
			}
			fields[i], rest = rest[:end], rest[end:]
		}
		var nums [5]int
		for i := range nums {
			n, err := strconv.Atoi(fields[i])
			if err != nil {
				return nil, fmt.Errorf("%w: unexpected ps line %q", ErrAppTool, line)
			}
			nums[i] = n
		}
		age, err := parseElapsed(fields[5])
		if err != nil {
			return nil, err
		}
		tty := fields[6]
		if strings.HasPrefix(tty, "?") || tty == "-" {
			tty = ""
		}
		procs = append(procs, SessionProcess{
			PID: nums[0], PPID: nums[1], UID: nums[2], Nice: nums[3], Priority: nums[4],
			Age: age, TTY: tty, Path: strings.TrimSpace(rest),
		})
	}
	return procs, nil
}

// parseElapsed reads ps's elapsed time, [[days-]hours:]minutes:seconds.
func parseElapsed(s string) (time.Duration, error) {
	bad := fmt.Errorf("%w: unexpected elapsed time %q", ErrAppTool, s)
	days, clock, hasDays := strings.Cut(s, "-")
	if !hasDays {
		days, clock = "0", s
	}
	parts := strings.Split(clock, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, bad
	}
	total, err := strconv.Atoi(days)
	if err != nil {
		return 0, bad
	}
	if len(parts) == 2 {
		parts = append([]string{"0"}, parts...)
	}
	for i, unit := range []int{24, 60, 60} {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return 0, bad
		}
		total = total*unit + n
	}
	return time.Duration(total) * time.Second, nil
}

// RenderAppStartEntry renders a per-user LaunchAgent that starts an app when
// the account signs in to its desktop. It uses open(1), so the app starts as
// it does from the Dock, at normal priority, and does not belong to the
// entry: removing the entry never stops the app. System Settings shows the
// entry under the app's own name.
func RenderAppStartEntry(comment, label, app, bundleID string) ([]byte, error) {
	switch {
	case !validStartLabel.MatchString(label):
		return nil, fmt.Errorf("%w: label %q", ErrStartEntry, label)
	case !filepath.IsAbs(app) || filepath.Clean(app) != app || filepath.Ext(app) != appSuffix:
		return nil, fmt.Errorf("%w: %q must be the clean absolute path of an app", ErrStartEntry, app)
	case !validBundleID.MatchString(bundleID) || strings.Contains(comment, "--"):
		return nil, fmt.Errorf("%w: invalid bundle identifier or comment", ErrStartEntry)
	}
	var b bytes.Buffer
	if err := writeLaunchAgentHead(&b, comment, label, []string{openBin, "-g", app}); err != nil {
		return nil, err
	}
	// validBundleID lets only letters, digits, dots and dashes in.
	b.WriteString("<key>AssociatedBundleIdentifiers</key><string>" + bundleID + "</string>\n")
	b.WriteString("<key>LimitLoadToSessionType</key><string>Aqua</string>\n")
	b.WriteString("<key>RunAtLoad</key><true/>\n<key>KeepAlive</key><false/>\n</dict>\n</plist>\n")
	return b.Bytes(), nil
}

package runawaywatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// Names of the checks.
const (
	checkFiles   contract.CheckName = "runaway-watch-installed"
	checkRunning contract.CheckName = "runaway-watch-runs-now"
	checkSignIn  contract.CheckName = "runaway-watch-runs-after-sign-in"
	checkRemoved contract.CheckName = "runaway-watch-removed"
)

const (
	statusSchema = "agent-runaway-watchdog-status/1"
	logSchema    = "agent-runaway-watchdog/1"
	// The watch writes its status every 30 seconds.
	statusFresh = 2 * time.Minute
	maxLogRead  = 1 << 20
	timeLayout  = "2006-01-02 15:04"

	modeEnforce = "enforce"
	modeWarning = "warning"

	dimensionMemory = "memory"
	dimensionSwap   = "swap"

	logFile    = "kills.jsonl"
	statusFile = "watch-status.json"
)

// Report says in plain words how the watch is doing and what it did.
type Report struct {
	Installed       bool                   `json:"installed"`
	RunsNow         bool                   `json:"runs_now"`
	RunsAfterSignIn bool                   `json:"runs_after_sign_in"`
	Checks          []contract.CheckResult `json:"checks"`
	// FreeDiskGiB is nil until the watch has reported.
	FreeDiskGiB  *float64 `json:"free_disk_gib"`
	DiskFloorGiB float64  `json:"free_disk_floor_gib"`
}

// Healthy reports whether every check passed.
func (r Report) Healthy() bool {
	return !slices.ContainsFunc(r.Checks, func(c contract.CheckResult) bool { return !c.OK })
}

// Result returns the report as a check result.
func (r Report) Result() contract.Result {
	res := contract.Result{Unit: contract.UnitRunawayWatch, Outcome: contract.OutcomeVerified, Checks: r.Checks}
	if !r.Healthy() {
		res.Outcome = contract.OutcomeStale
	}
	return res
}

func (r *Report) add(name contract.CheckName, ok bool, detail string) bool {
	r.Checks = append(r.Checks, contract.CheckResult{Name: name, OK: ok, Detail: detail})
	return ok
}

type watchStatus struct {
	Schema          string    `json:"schema"`
	PID             int       `json:"pid"`
	CheckedAt       time.Time `json:"checked_at"`
	Mode            string    `json:"mode"`
	ProgramsSeen    int       `json:"programs_seen"`
	ProgramsWatched int       `json:"programs_watched"`
	DiskFreeGiB     *float64  `json:"disk_free_gib"`
}

// readStatus returns nil when the watch has not reported, or not in a form
// this version knows.
func (u *Unit) readStatus() (*watchStatus, error) { return readStatusFile(u.statusPath()) }

func readStatusFile(path string) (*watchStatus, error) {
	data, err := readFile(path)
	if err != nil || data == nil {
		return nil, err
	}
	var s watchStatus
	if json.Unmarshal(data, &s) != nil || s.Schema != statusSchema {
		return nil, nil
	}
	return &s, nil
}

// Check inspects the installed watch. It changes nothing.
func (u *Unit) Check(ctx context.Context) (Report, error) {
	rep := Report{DiskFloorGiB: u.limits.freeDisk}
	start, err := u.ownStartFile()
	if err != nil {
		return rep, err
	}
	status, err := u.readStatus()
	if err != nil {
		return rep, err
	}
	in, err := u.agent.SignedIn(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the desktop session: %w", err)
	}
	job, err := u.agent.Job(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the watch's launchd state: %w", err)
	}
	rep.Installed = start != nil
	if start == nil {
		rep.add(checkFiles, false, "The watch is not installed. To install it, run: "+applyCommand)
	} else {
		// Its own start file was read above, so it parses.
		_, installed, _ := darwin.ParseUserAgent(start)
		ok, detail, err := u.checkFiles(start)
		if err != nil {
			return rep, err
		}
		rep.add(checkFiles, ok, detail)
		off := false
		if in {
			if off, err = u.agent.Disabled(ctx); err != nil {
				return rep, fmt.Errorf("read the disabled launch agents: %w", err)
			}
		}
		ok, detail = u.checkSignIn(installed, off)
		rep.RunsAfterSignIn = rep.add(checkSignIn, ok, detail)
	}
	ok, detail := u.checkRunning(job, status, in, start)
	rep.RunsNow = rep.add(checkRunning, ok, detail)
	if rep.RunsNow {
		rep.FreeDiskGiB = status.DiskFreeGiB
	}
	return rep, nil
}

func (u *Unit) checkFiles(start []byte) (bool, string, error) {
	script, err := readFile(u.scriptPath())
	if err != nil {
		return false, "", err
	}
	if digest(script) == digest(u.script) {
		// Without a Python the start file cannot be compared; the sign-in check
		// reports a missing one.
		python := u.python()
		if python == "" {
			return true, "The watch is installed.", nil
		}
		want, err := u.render(u.arguments(python))
		if err != nil {
			return false, "", err
		}
		if bytes.Equal(start, want) {
			return true, "The watch is installed with the limits shown by: wskit runaway-watch plan", nil
		}
	}
	return false, "The installed watch differs from this version of wskit or from your limits. To update it, run: " + applyCommand, nil
}

func (u *Unit) checkSignIn(installed []string, off bool) (bool, string) {
	const no = "The watch will not start after a sign-in: "
	switch {
	case off:
		return false, no + "somebody switched it off. To allow it again, run: " + u.enableCommand()
	case !usableProgram(installed[0]):
		return false, no + "its Python is gone (" + installed[0] + "). Run: " + applyCommand
	case !slices.ContainsFunc(installed, u.existingScript):
		return false, no + "its program file is gone. Run: " + applyCommand
	default:
		return true, "The watch starts after each sign-in of this account at the Mac's screen. After a restart, that sign-in has to come first."
	}
}

func (u *Unit) existingScript(path string) bool {
	if !strings.HasPrefix(path, u.programDir()+"/") {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func (u *Unit) checkRunning(job darwin.UserAgentJob, s *watchStatus, signedIn bool, start []byte) (bool, string) {
	const no = "The watch does not run now: "
	switch {
	case !signedIn:
		return false, no + "this account has no desktop session."
	case !job.Loaded && start == nil:
		return false, no + "it is not installed."
	case !job.Loaded:
		return false, no + "it was unloaded. To start it, run: " + applyCommand
	case job.PID == 0:
		return false, no + "it ended, and macOS starts it again after 30 seconds. If this stays, read " + u.errorLog()
	case s == nil || s.PID != job.PID:
		return false, "The watch was started but has not reported yet. If this stays, read " + u.errorLog()
	}
	last := clock(s.CheckedAt)
	switch {
	case u.now().Sub(s.CheckedAt) > statusFresh:
		return false, "The watch runs but has reported nothing since " + last + ". Right after the Mac slept this is normal; if it stays, read " + u.errorLog()
	case s.Mode != modeEnforce:
		return false, "The watch runs in test mode: it writes down what it would stop, and stops nothing. Run: " + applyCommand
	case s.ProgramsSeen == 0:
		return false, "The watch runs but cannot see any program, so it cannot stop one."
	}
	return true, "The watch runs now. At " + last + " it saw " + strconv.Itoa(s.ProgramsSeen) +
		" programs, and " + strconv.Itoa(s.ProgramsWatched) + " of them are of a kind it can stop."
}

// Action is what one log entry records.
type Action string

// Actions of the watch.
const (
	ActionStopped    Action = "stopped"
	ActionForced     Action = "stopped by force"
	ActionGone       Action = "had already ended"
	ActionWouldStop  Action = "would be stopped (test mode)"
	ActionDiskWarned Action = "warning"
)

// Entry is one line of the watch's log in plain words.
type Entry struct {
	Time    time.Time `json:"time"`
	Action  Action    `json:"action"`
	Program string    `json:"program,omitempty"`
	PID     int       `json:"pid,omitempty"`
	Why     string    `json:"why"`
}

// clock shows a time in the zone of this Mac. On one line, the public scan
// takes the call for a host name.
func clock(t time.Time) string {
	return t.
		Local().Format(timeLayout)
}

// Text renders the entry as one line.
func (e Entry) Text() string {
	at := clock(e.Time) + "  "
	if e.Action == ActionDiskWarned {
		return at + "Warning: " + e.Why
	}
	return at + e.Program + " (process " + strconv.Itoa(e.PID) + ") " + string(e.Action) + ". " + e.Why
}

type logRecord struct {
	Schema    string         `json:"schema"`
	Timestamp time.Time      `json:"timestamp"`
	Mode      string         `json:"mode"`
	Dimension string         `json:"dimension"`
	PID       int            `json:"pid"`
	Parents   []int          `json:"parents"`
	Program   string         `json:"comm"`
	Signals   []string       `json:"signals"`
	Reason    string         `json:"reason"`
	Metrics   map[string]any `json:"metrics"`
}

// Entries returns what the watch did, newest first. It reads the last
// mebibyte of the log. unreadable counts lines it could not understand.
func (u *Unit) Entries() (entries []Entry, unreadable int, err error) {
	records, unreadable, err := readRecords(u.LogPath())
	if err != nil {
		return nil, 0, err
	}
	for _, r := range records {
		entries = append(entries, r.entry())
	}
	return entries, unreadable, nil
}

// MemoryStop says, in words, whether the watch of the account with this home
// folder stopped the process pid, or a program that pid started, for its memory
// since that time. It returns "" when it did not.
func MemoryStop(home string, pid int, since time.Time) (string, error) {
	records, _, err := readRecords(filepath.Join(logDirIn(home), logFile))
	if err != nil {
		return "", err
	}
	for _, r := range records {
		forMemory := r.Dimension == dimensionMemory || r.Dimension == dimensionSwap
		if r.Mode != modeEnforce || !forMemory || len(r.Signals) == 0 || r.Timestamp.Before(since.Truncate(time.Second)) {
			continue
		}
		if r.PID == pid || slices.Contains(r.Parents, pid) {
			return "the runaway watch stopped " + r.Program + " (process " + strconv.Itoa(r.PID) + "): " + r.why(), nil
		}
	}
	return "", nil
}

// Running reports whether the watch of the account with this home folder has
// reported lately. It only reads the watch's own file.
func Running(home string, now time.Time) bool {
	s, err := readStatusFile(filepath.Join(logDirIn(home), statusFile))
	return err == nil && s != nil && now.Sub(s.CheckedAt) <= statusFresh
}

// readRecords returns the records of a log, newest first.
func readRecords(path string) (records []logRecord, unreadable int, err error) {
	data, cut, err := readTail(path, maxLogRead)
	if err != nil {
		return nil, 0, err
	}
	if cut {
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r logRecord
		if json.Unmarshal(line, &r) != nil || r.Schema != logSchema || r.Timestamp.IsZero() {
			unreadable++
			continue
		}
		records = append(records, r)
	}
	slices.Reverse(records)
	return records, unreadable, nil
}

func readTail(path string, limit int64) (data []byte, cut bool, err error) {
	f, err := os.Open(path) //nolint:gosec // the account's own log
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the watch's log: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("read the watch's log: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %s is not a regular file", ErrForeign, path)
	}
	from := max(0, info.Size()-limit)
	data, err = io.ReadAll(io.NewSectionReader(f, from, limit))
	if err != nil {
		return nil, false, fmt.Errorf("read the watch's log: %w", err)
	}
	return data, from > 0, nil
}

func (r logRecord) entry() Entry {
	e := Entry{Time: r.Timestamp, Program: r.Program, PID: r.PID, Why: r.why()}
	switch {
	case r.Mode == modeWarning:
		e.Action = ActionDiskWarned
	case r.Mode != modeEnforce:
		e.Action = ActionWouldStop
	case slices.Contains(r.Signals, "SIGKILL"):
		e.Action = ActionForced
	case slices.Contains(r.Signals, "SIGTERM"):
		e.Action = ActionStopped
	default:
		e.Action = ActionGone
	}
	return e
}

// metric renders one number of the record with at most one decimal.
func (r logRecord) metric(key string, scale float64) string {
	v, ok := r.Metrics[key].(float64)
	if !ok {
		return "an unknown number of"
	}
	return strings.TrimSuffix(strconv.FormatFloat(v/scale, 'f', 1, 64), ".0")
}

// why says why the watch acted.
func (r logRecord) why() string {
	text := r.sentence()
	if _, waited := r.Metrics["heavy_job_waited_sec"]; waited {
		text += " It belonged to a heavy job, and the shortage had lasted " + r.metric("heavy_job_waited_sec", 1) + " seconds."
	}
	return text
}

// sentence translates the reason code of the watch program. A code this version
// does not know is shown as it is.
func (r logRecord) sentence() string {
	code, _, _ := strings.Cut(r.Reason, " ")
	const mib = 1024
	used := r.metric("rss_mib", mib) + " GiB"
	switch code {
	case "single_pid_rss_cap_exceeded":
		return "It used " + used + " of memory; the limit is " + r.metric("cap_gib", 1) + " GiB."
	case "macos_memory_pressure_critical":
		return "The Mac was critically short of memory, and this was the largest watched program (" + used + ")."
	case "macos_free_ram_low":
		return "Only " + r.metric("mem_available_gib", 1) + " GiB of memory was free, and this was the largest watched program (" + used + ")."
	case "macos_swap_rapid_rise":
		return "The Mac moved " + r.metric("swap_rise_gib", 1) + " GiB of memory to disk within 30 seconds, and this program grew fastest (" + used + ")."
	case "macos_swap_total_high":
		return "The Mac was short of memory with " + r.metric("swap_used_gib", 1) + " GiB moved to disk, and this program grew fastest (" + used + ")."
	case "fork_storm_detected":
		return "Its group had " + r.metric("group_pids", 1) + " programs; the limit is " + r.metric("limit", 1) + "."
	case "runaway_cpu_loop":
		return "It used " + r.metric("cpu_pct", 1) + " percent of a processor core for " + r.metric("sustained_sec", 60) + " minutes."
	case "disk_write_60s_exceeded":
		return "It wrote " + r.metric("write_gib_60s", 1) + " GiB to disk in a minute."
	case "disk_write_rate_sustained":
		return "It wrote " + r.metric("write_mib_per_sec", 1) + " MiB a second to disk for " + r.metric("sustained_sec", 1) + " seconds."
	case "disk_free_space_rapid_drop":
		return "Free disk space fell fast to " + r.metric("free_gib", 1) + " GiB, and this program wrote the most (" + r.metric("write_gib_60s", 1) + " GiB in a minute)."
	case "disk_free_space_low":
		return "Only " + r.metric("free_gib", 1) + " GiB of disk space is free; the floor is " + r.metric("floor_gib", 1) + " GiB. Nothing was stopped or deleted."
	default:
		return "Reason given by the watch: " + r.Reason
	}
}

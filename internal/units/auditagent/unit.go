package auditagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ownfile"
)

const (
	// RecordFilename is the record, in the state folder of the kit.
	RecordFilename = "audit-agent.json"

	// CheckLastApply compares the record with the last apply in the journal.
	CheckLastApply contract.CheckName = "last-apply"
	// CheckNotChecked names the parts that this version does not have.
	CheckNotChecked contract.CheckName = "not-checked"
	// CheckRecord compares the record, after an apply, with what that apply wrote.
	CheckRecord contract.CheckName = "record"

	recordVersion = 1
	recordPerm    = fs.FileMode(0o600)
	detailOK      = "ok"
)

// Options say which account the part checks.
type Options struct {
	// StateDir is the state folder of the kit in the account.
	StateDir string
	// System is "linux" or "macos", and Account the name of the account.
	System, Account string
	// Ask asks parts of the account how they are. It changes nothing.
	Ask func(ctx context.Context, parts []contract.UnitID) []health.Report
}

// Unit is the part. The common half, ownfile, plans and writes the record.
type Unit struct {
	*ownfile.Unit
	o    Options
	path string

	mu sync.Mutex
	// left is what the last apply left in the record. It is empty when the journal
	// knows of no apply.
	left contract.Digest
	// stayed says that an undo left the record, because somebody had changed it.
	stayed bool
	// applied is set by an apply of this process, for the check after it.
	applied *applied
}

var _ contract.Unit = (*Unit)(nil)

// New returns the part. It reads nothing yet.
func New(o Options) *Unit {
	u := &Unit{o: o, path: filepath.Join(o.StateDir, RecordFilename)}
	u.Unit = ownfile.New(ownfile.Options{
		Unit:      contract.UnitAuditAgent,
		DependsOn: []contract.UnitID{contract.UnitShell, contract.UnitTools, contract.UnitAgentSettings, contract.UnitMCP},
		Path:      u.path, MakeFolder: true, Want: u.want,
	})
	return u
}

// SetLast gives the last apply in the journal, or nil when there is none, and the
// files that an undo left.
func (u *Unit) SetLast(last *contract.Receipt, left []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.left, u.stayed = u.leftBy(last), slices.Contains(left, u.path)
}

// leftBy returns what an apply left in the record.
func (u *Unit) leftBy(r *contract.Receipt) contract.Digest {
	if r != nil {
		for _, ch := range r.Changes {
			if ch.Target == u.path {
				return ch.After
			}
		}
	}
	return ""
}

func (u *Unit) lastRecord() (left contract.Digest, stayed bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.left, u.stayed
}

// record is the content of RecordFilename. It has no time, so that a second apply
// changes nothing. The journal knows the time.
type record struct {
	SchemaVersion int             `json:"schema_version"`
	Unit          contract.UnitID `json:"unit"`
	System        string          `json:"system"`
	Account       string          `json:"account"`
	// InPlace are the parts that were as the kit left them.
	InPlace []contract.UnitID `json:"in_place"`
	// NotAvailable are the parts that this version does not have.
	NotAvailable []contract.UnitID `json:"not_available"`
}

// want asks the parts and says what the record holds when all of them are in place.
func (u *Unit) want(ctx context.Context, in contract.Inputs, now []byte) (ownfile.Want, error) {
	left, stayed := u.lastRecord()
	parts, named, err := partsToAsk(in, now, left)
	if err != nil {
		return ownfile.Want{}, err
	}
	_, other, err := u.look()
	if err != nil {
		return ownfile.Want{}, err
	}
	var w ownfile.Want
	switch {
	case other != "": // ownfile adds what to do about it
		w.Blocked = append(w.Blocked, u.path+other)
	case now == nil || left != "":
	case stayed:
		w.Blocked = append(w.Blocked, "an earlier undo left "+u.path+", because it was changed after wskit wrote it. So wskit does not replace it. Move it away, keep what you need from it, and start again")
	default:
		w.Blocked = append(w.Blocked, u.path+" exists and wskit did not write it, so wskit does not replace it. Move it away first, and keep what you need from it")
	}
	if agent := in.Config[ConfigKeyAgentAccount]; agent != "" && agent != u.o.Account {
		w.Blocked = append(w.Blocked, fmt.Sprintf("this is the account %s, and the options name %s as the account of the agents. Run the command there", u.o.Account, agent))
	}
	rec := record{
		SchemaVersion: recordVersion, Unit: u.ID(), System: u.o.System, Account: u.o.Account,
		InPlace: []contract.UnitID{}, NotAvailable: []contract.UnitID{},
	}
	reports := u.o.Ask(ctx, parts)
	if err := ctx.Err(); err != nil { // then the answers say nothing about the parts
		return ownfile.Want{}, fmt.Errorf("ask the parts of the account: %w", err)
	}
	if err := eachOnce(parts, reports); err != nil {
		return ownfile.Want{}, err
	}
	for _, r := range reports {
		if r.State == health.NotAvailable && !named {
			rec.NotAvailable = append(rec.NotAvailable, r.Unit)
			continue
		}
		check := contract.CheckResult{Name: contract.CheckName(r.Unit), OK: r.State == health.InPlace, Detail: detailOK}
		if check.OK {
			rec.InPlace = append(rec.InPlace, r.Unit)
		} else {
			check.Detail = problem(r)
			w.Blocked = append(w.Blocked, check.Detail)
		}
		w.Checks = append(w.Checks, check)
	}
	if len(w.Blocked) == 0 {
		w.Notes = append(w.Notes, "In place: "+names(rec.InPlace)+".")
	}
	if len(rec.NotAvailable) > 0 {
		text := "not checked, because this version of wskit does not have it: " + names(rec.NotAvailable)
		w.Notes = append(w.Notes, "N"+text[1:]+".")
		w.Checks = append(w.Checks, contract.CheckResult{Name: CheckNotChecked, OK: true, Detail: text})
	}
	if len(w.Blocked) > 0 && left != "" && digest(now) == left {
		// Nothing is written, and the record of the last apply is not what is wrong.
		w.Data = now
		return w, nil
	}
	if w.Data, err = json.MarshalIndent(rec, "", "  "); err != nil {
		return ownfile.Want{}, fmt.Errorf("write the record: %w", err)
	}
	w.Data = append(w.Data, '\n')
	return w, nil
}

// eachOnce refuses answers that leave a part out, or that name one twice or one that
// nobody asked for. Otherwise a short answer would look like a good one.
func eachOnce(parts []contract.UnitID, reports []health.Report) error {
	answered := make([]contract.UnitID, len(reports))
	for i, r := range reports {
		answered[i] = r.Unit
	}
	slices.Sort(answered)
	if !slices.Equal(answered, slices.Sorted(slices.Values(parts))) {
		return fmt.Errorf("%w: asked %s, and the answers are for %q", ErrAnswers, names(parts), names(answered))
	}
	return nil
}

// partsToAsk are the parts of the options, or without them those of the last apply.
// named says that a person named them in this command. The record counts only while
// it is as the apply left it: an edit could take a part out of the check.
func partsToAsk(in contract.Inputs, now []byte, left contract.Digest) (parts []contract.UnitID, named bool, err error) {
	if text, ok := in.Config[ConfigKeyRequireChecks]; ok {
		parts, err = ParseParts(text)
		return parts, true, err
	}
	var last record
	if left != "" && digest(now) == left && json.Unmarshal(now, &last) == nil {
		parts = slices.Concat(last.InPlace, last.NotAvailable)
		slices.Sort(parts)
	}
	if len(parts) == 0 {
		parts = AllParts()
	}
	return parts, false, nil
}

// problem says for a person what is wrong with a part, and always which command
// leads on.
func problem(r health.Report) string {
	name := r.Unit.String()
	status := ". See `wskit " + name + " status`"
	found := make([]string, len(r.Findings))
	for i, f := range r.Findings {
		found[i] = clean(f)
	}
	what := strings.Join(found, "; ")
	switch r.State {
	case health.NotApplied:
		return name + " is not applied. Apply it first with `wskit " + name + " apply`"
	case health.Changed:
		return name + " was changed by somebody: " + what + status
	case health.Failing:
		return "a check of " + name + " fails: " + what + ". See `wskit " + name + " verify`"
	case health.WaitsForPerson:
		return name + " waits for a step of a person: " + what + status
	case health.WaitsForCheck:
		return name + " waits for a check: " + what + ". Check it with `wskit " + name + " verify`"
	case health.NotAvailable:
		return name + " cannot be checked: " + what + ". Take it out of " + string(ConfigKeyRequireChecks) +
			", and start again with `wskit audit-agent plan --config FILE`"
	default:
		return name + " could not be checked: " + what + status
	}
}

var tokens = regexp.MustCompile(`(?i)(bearer\s+[a-z0-9._~+/=-]+|gh[pousr]_\w+|tskey-[\w-]+|sk-[\w-]+)`)

// clean masks secrets and puts a text on one line. A finding can quote a line of a
// file or the output of a tool.
func clean(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, tokens.ReplaceAllString(redact.Line(text), "[REDACTED]"))
}

func digest(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// ownerOnly writes files that no other account can read, and notes what it handed
// over for the record.
type ownerOnly struct {
	contract.Tx
	record string
	handed *handed
}

// handed is what an apply gave the transaction for the record.
type handed struct {
	data  []byte
	owner contract.Owner
	done  bool
}

func (tx ownerOnly) WriteFile(ctx context.Context, path string, data []byte, _ fs.FileMode, owner contract.Owner) error {
	if err := tx.Tx.WriteFile(ctx, path, data, recordPerm, owner); err != nil {
		return err //nolint:wrapcheck // ownfile names the file
	}
	if path == tx.record {
		*tx.handed = handed{data: slices.Clone(data), owner: owner, done: true}
	}
	return nil
}

// applied is what the record must be after an apply of this process: its content and
// its owner. The mode is always recordPerm.
type applied struct {
	digest contract.Digest
	owner  contract.Owner
}

// Apply asks the parts once more and writes the record. Afterwards the record that this
// apply handed to the transaction is the one that it leaves, so that the check inside
// the same run knows it before the journal stores it. Verify, which the engine calls
// after the apply, then checks content, owner and mode of the file against exactly
// that, also when this apply wrote nothing. A person's verify reads the last apply from
// the journal (SetLast) and stays as strict as before.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	var h handed
	if err := u.Unit.Apply(ctx, ownerOnly{Tx: tx, record: u.path, handed: &h}, p); err != nil {
		return err //nolint:wrapcheck // it names the part already
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if h.done {
		u.left, u.stayed = digest(h.data), false
		u.applied = &applied{digest: u.left, owner: h.owner}
		return nil
	}
	// Nothing to write: the record is the one of the last apply, with the owner that
	// ownfile gives it.
	u.applied = &applied{digest: u.left, owner: contract.Owner{UID: os.Getuid(), GID: os.Getgid()}}
	return nil
}

// Verify is the check of ownfile. After an apply of this process it also checks that
// the record is an ordinary file with the content, the owner and the mode that the apply
// gave it.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	res, err := u.Unit.Verify(ctx, p)
	if err != nil {
		return res, err //nolint:wrapcheck // it names the part already
	}
	u.mu.Lock()
	want := u.applied
	u.mu.Unlock()
	if want == nil {
		return res, nil
	}
	check := contract.CheckResult{Name: CheckRecord, OK: true, Detail: detailOK}
	if wrong := u.notAsApplied(*want); wrong != "" {
		check.OK, check.Detail, res.Outcome = false, wrong, contract.OutcomeFailed
	}
	res.Checks = append(res.Checks, check)
	return res, nil
}

// notAsApplied says how the record differs from want. It is empty when it does not.
func (u *Unit) notAsApplied(want applied) string {
	info, err := os.Lstat(u.path)
	switch {
	case err != nil:
		return u.path + " cannot be read after the apply: " + err.Error()
	case !info.Mode().IsRegular():
		return u.path + " is no ordinary file after the apply"
	case info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != recordPerm:
		return fmt.Sprintf("%s has the mode %04o after the apply, not %04o", u.path, info.Mode().Perm(), recordPerm)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != want.owner.UID || int(st.Gid) != want.owner.GID {
		return fmt.Sprintf("%s does not have the owner %d:%d after the apply", u.path, want.owner.UID, want.owner.GID)
	}
	data, err := os.ReadFile(u.path)
	switch {
	case err != nil:
		return u.path + " cannot be read after the apply: " + err.Error()
	case want.digest == "" || digest(data) != want.digest:
		return u.path + " is not what the apply wrote"
	}
	return ""
}

// look returns the digest of the record. other says after the path what stands there
// in place of a file, such as a link. Both are empty when there is nothing.
func (u *Unit) look() (now contract.Digest, other string, err error) {
	const instead = ", and wskit keeps a file there"
	info, err := os.Lstat(u.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", "", nil
	case err != nil:
		return "", "", fmt.Errorf("look at the record: %w", err)
	case info.Mode()&fs.ModeSymlink != 0:
		return "", " is a link" + instead, nil
	case info.IsDir():
		return "", " is a folder" + instead, nil
	case !info.Mode().IsRegular():
		return "", " is no ordinary file" + instead, nil
	}
	data, err := os.ReadFile(u.path)
	if err != nil {
		return "", "", fmt.Errorf("read the record: %w", err)
	}
	return digest(data), "", nil
}

// difference says how the record differs from what an apply left. It is empty when
// it does not differ.
func (u *Unit) difference(left contract.Digest) (string, error) {
	now, other, err := u.look()
	switch {
	case err != nil:
		return "", err
	case other != "":
		return u.path + other, nil
	case left == "":
		return "the journal of wskit knows of no apply", nil
	case now == "":
		return u.path + " was removed after wskit wrote it", nil
	case now != left:
		return u.path + " was changed after wskit wrote it", nil
	}
	return "", nil
}

// VerifyLast is Verify, and it compares the record with the last apply too.
func (u *Unit) VerifyLast(ctx context.Context, p contract.Plan) (contract.Result, error) {
	res, err := u.Verify(ctx, p)
	if err != nil {
		return res, err //nolint:wrapcheck // it names the part already
	}
	left, stayed := u.lastRecord()
	wrong, err := u.difference(left)
	if err != nil {
		return res, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if left == "" && stayed {
		wrong = "an earlier undo left " + u.path + ", because it was changed after wskit wrote it"
	}
	last := contract.CheckResult{Name: CheckLastApply, OK: wrong == "", Detail: detailOK}
	if !last.OK {
		last.Detail, res.Outcome = wrong, contract.OutcomeFailed
	}
	for i, c := range res.Checks {
		if c.OK && c.Name != CheckNotChecked { // status shows every other detail as a note
			res.Checks[i].Detail = detailOK
		}
	}
	res.Checks = append(res.Checks, last)
	return res, nil
}

// StatusWithReceipt says whether somebody changed or removed the record after the
// last apply. It does not ask the parts: what is wrong with one is no change of the
// record, and VerifyLast names it.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st := contract.Status{Unit: u.ID(), Drift: []string{}}
	if err := ctx.Err(); err != nil {
		return st, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	left := u.leftBy(last)
	if left == "" {
		return st, nil
	}
	wrong, err := u.difference(left)
	if err != nil {
		return st, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if st.Applied = wrong == ""; !st.Applied {
		st.Drift = append(st.Drift, wrong)
	}
	return st, nil
}

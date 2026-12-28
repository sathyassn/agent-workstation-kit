package repotest

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	recordVersion = 1
	recordFile    = "record.json"
	outputFile    = "output.log"

	privateDir  fs.FileMode = 0o700
	privateFile fs.FileMode = 0o600

	// shortCommit is how much of a commit ID a run ID holds.
	shortCommit = 12
)

// Record is the kept result of one run.
type Record struct {
	SchemaVersion int    `json:"schema_version"`
	ID            string `json:"id"`
	Plan
	StartedAt     time.Time `json:"started_at"`
	LengthSeconds float64   `json:"length_seconds"`
	Outcome       Outcome   `json:"outcome"`
	// ExitCode is null when the command did not start or did not end by
	// itself. A command ended by a signal has 128 plus the signal number.
	ExitCode *int `json:"exit_code"`
	// Counts says that the outcome belongs to the commit: the folder held
	// exactly this commit before and after the run.
	Counts bool `json:"counts"`
	// Reasons says why a passed or failed test does not count.
	Reasons []string              `json:"reasons"`
	Notes   []string              `json:"notes,omitempty"`
	Machine platform.MachineFacts `json:"machine"`
	// Output is the file with everything the test wrote.
	Output string `json:"output"`
}

// Passed says that the test passed on a clean, unchanged commit.
func (r Record) Passed() bool { return r.Outcome == OutcomePassed && r.Counts }

// startRecord creates the run's folder, its output file and a record that
// says the run has started, so a run that is killed leaves a trace.
func (t Tester) startRecord(plan Plan, facts platform.MachineFacts) (Record, *os.File, error) {
	var suffix [2]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return Record{}, nil, fmt.Errorf("name the run: %w", err)
	}
	now := t.Now().UTC().Truncate(time.Second)
	id := now.Format("20060102T150405Z") + "-" + plan.Commit[:min(len(plan.Commit), shortCommit)] + "-" + hex.EncodeToString(suffix[:])
	dir := filepath.Join(t.ResultsDir, id)
	if err := os.Mkdir(dir, privateDir); err != nil {
		return Record{}, nil, fmt.Errorf("create the run folder: %w", err)
	}
	record := Record{
		SchemaVersion: recordVersion,
		ID:            id,
		Plan:          plan,
		StartedAt:     now,
		Outcome:       OutcomeStarted,
		Reasons:       []string{},
		Machine:       facts,
		Output:        filepath.Join(dir, outputFile),
	}
	output, err := os.OpenFile(record.Output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFile) //nolint:gosec // a fixed name in the account's private results folder
	if err != nil {
		return Record{}, nil, fmt.Errorf("create the output file: %w", err)
	}
	if err := t.write(record); err != nil {
		_ = output.Close()
		return Record{}, nil, err
	}
	return record, output, nil
}

func (t Tester) write(record Record) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the record: %w", err)
	}
	if err := engine.ReplaceFilePreservingMetadata(filepath.Join(t.ResultsDir, record.ID, recordFile), append(data, '\n'), privateFile); err != nil {
		return fmt.Errorf("write the record: %w", err)
	}
	return nil
}

// Results returns up to last records from dir, newest first, and the paths
// of records it could not read. With a folder it returns only the runs in
// that folder. A missing dir has no records.
func Results(dir, folder string, last int) (records []Record, unreadable []string, err error) {
	runs, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read the results folder: %w", err)
	}
	// Run IDs start with the time, and ReadDir sorts by name.
	for _, run := range slices.Backward(runs) {
		if len(records) == last {
			break
		}
		if !run.IsDir() {
			continue
		}
		path := filepath.Join(dir, run.Name(), recordFile)
		data, err := os.ReadFile(path) //nolint:gosec // a fixed name in the account's private results folder
		var record Record
		if err == nil {
			err = json.Unmarshal(data, &record)
		}
		if err != nil || record.SchemaVersion != recordVersion {
			unreadable = append(unreadable, path)
			continue
		}
		if folder == "" || record.Folder == folder {
			records = append(records, record)
		}
	}
	return records, unreadable, nil
}

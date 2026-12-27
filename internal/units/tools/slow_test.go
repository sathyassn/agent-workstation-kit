package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// slowPart is an account in which everything of the list is there, and Claude Code
// starts a program that takes 8 seconds.
func slowPart(t *testing.T, limit time.Duration) part {
	t.Helper()
	list, err := ReadList()
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for name, versions := range list.Versions {
		var of []string
		for _, version := range versions {
			of = append(of, `{"version":"`+version+`","installed":true,"install_path":"/made-up"}`)
		}
		rows = append(rows, `"`+name+`":[`+strings.Join(of, ",")+`]`)
	}
	bin := filepath.Join(t.TempDir(), "mise")
	script := "#!/bin/sh\ncase \"$1\" in\n--version) echo " + list.MinVersion + " ;;\nls) echo '{" + strings.Join(rows, ",") +
		"}' ;;\nwhich) echo /made-up/bin/claude ;;\nexec) sleep 8 & wait ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // a program of this test
		t.Fatal(err)
	}
	return part{
		osName: "linux", home: t.TempDir(), limit: limit, git: func() Git { return Git{} },
		find: func(context.Context) (string, error) { return bin, nil },
	}
}

// A program that needs longer than the limit is not called broken, and nobody is told to
// take it out.
func TestASlowProgramIsNotCalledBroken(t *testing.T) {
	t.Parallel()
	start := time.Now()
	w, err := slowPart(t, 2*time.Second).want(t.Context(), contract.Inputs{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	blocked := strings.Join(w.Blocked, "\n")
	if !strings.Contains(blocked, "did not answer in time") || strings.Contains(blocked, "uninstall") || strings.Contains(blocked, "does not start") {
		t.Errorf("blocked: %q", blocked)
	}
	if took := time.Since(start); took > 7*time.Second {
		t.Errorf("the answer took %s, longer than the program", took)
	}
	for _, c := range w.Checks {
		if strings.HasPrefix(string(c.Name), "mise:"+claudeTool) && (c.OK || !strings.Contains(c.Detail, "did not answer in time")) {
			t.Errorf("check %s: ok = %t, %s", c.Name, c.OK, c.Detail)
		}
	}
}

// A person who stops the command gets no advice about the program.
func TestAStoppedQuestionIsNoFault(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	w, err := slowPart(t, time.Minute).want(ctx, contract.Inputs{}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || len(w.Blocked) > 0 {
		t.Errorf("error = %v, blocked = %q", err, w.Blocked)
	}
}

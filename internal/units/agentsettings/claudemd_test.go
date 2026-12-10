package agentsettings_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestFindAndRemoveAgentsMDImports(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		input       string
		wantMatches int
		wantOutput  string
	}{
		{
			name:        "single LF import",
			input:       strings.Join([]string{"# Workspace", "", "@AGENTS.md", "", "Keep this line.", ""}, "\n"),
			wantMatches: 1,
			wantOutput:  "# Workspace\n\n\nKeep this line.\n",
		},
		{
			name:        "relative ./AGENTS.md import with spaces and CRLF",
			input:       strings.Join([]string{"# Workspace", "  @./AGENTS.md  ", "Keep CRLF.", ""}, "\r\n"),
			wantMatches: 1,
			wantOutput:  "# Workspace\r\nKeep CRLF.\r\n",
		},
		{
			name:        "import inside backtick fence ignored",
			input:       strings.Join([]string{"# Guide", "", "```markdown", "@AGENTS.md", "```", "", "Real prose mentions @AGENTS.md inline.", ""}, "\n"),
			wantMatches: 0,
			wantOutput:  strings.Join([]string{"# Guide", "", "```markdown", "@AGENTS.md", "```", "", "Real prose mentions @AGENTS.md inline.", ""}, "\n"),
		},
		{
			name:        "import inside tilde fence ignored while real import removed",
			input:       strings.Join([]string{"~~~text", "@AGENTS.md", "~~~", "@AGENTS.md", "Done", ""}, "\n"),
			wantMatches: 1,
			wantOutput:  strings.Join([]string{"~~~text", "@AGENTS.md", "~~~", "Done", ""}, "\n"),
		},
		{
			name:        "no trailing newline preserved on remaining lines",
			input:       "@AGENTS.md\nLast line without newline",
			wantMatches: 1,
			wantOutput:  "Last line without newline",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			matches := agentsettings.FindAgentsMDImports([]byte(tc.input))
			if len(matches) != tc.wantMatches {
				t.Fatalf("FindAgentsMDImports matched %d, want %d: %+v", len(matches), tc.wantMatches, matches)
			}
			got, removed := agentsettings.RemoveAgentsMDImports([]byte(tc.input))
			if len(removed) != tc.wantMatches {
				t.Fatalf("removed %d, want %d", len(removed), tc.wantMatches)
			}
			if string(got) != tc.wantOutput {
				t.Fatalf("RemoveAgentsMDImports output:\ngot:  %q\nwant: %q", got, tc.wantOutput)
			}
		})
	}
}

func TestManagedParentClaudeMDPreviewApplyAndRevert(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "account")
	codeRoot := filepath.Join(base, "work")
	childRepo := filepath.Join(codeRoot, "service-a")

	mustMkdirAll(t, filepath.Join(home, ".claude"))
	mustMkdirAll(t, childRepo)

	parentClaudeMD := filepath.Join(codeRoot, "CLAUDE.md")
	origParent := []byte(strings.Join([]string{
		"# Workspace CLAUDE.md",
		"",
		"@AGENTS.md",
		"",
		"Example fence:",
		"```markdown",
		"@AGENTS.md",
		"```",
		"Footer line.",
		"",
	}, "\n"))
	mustWriteFile(t, parentClaudeMD, origParent, 0o644)

	// Child repo CLAUDE.md must never be edited by parent-root cleanup.
	childClaudeMD := filepath.Join(childRepo, "CLAUDE.md")
	origChild := []byte("@AGENTS.md\nChild repo instructions.\n")
	mustWriteFile(t, childClaudeMD, origChild, 0o644)

	backups := agentsettings.NewMemoryBackupStore()
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:        agentsettings.OSLinux,
			HomeDir:   home,
			CodeRoots: []string{codeRoot},
		},
		Backups: backups,
	})

	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if !slices.Contains(desc.OwnedPaths, parentClaudeMD) {
		t.Fatalf("managed parent CLAUDE.md %q missing from OwnedPaths: %v", parentClaudeMD, desc.OwnedPaths)
	}
	if slices.Contains(desc.OwnedPaths, childClaudeMD) {
		t.Fatalf("child repo CLAUDE.md %q must not be in OwnedPaths", childClaudeMD)
	}

	in := contract.Inputs{Config: map[contract.ConfigKey]string{}}
	rep, err := u.PlanDetails(ctx, in)
	if err != nil {
		t.Fatalf("PlanDetails: %v", err)
	}
	if len(rep.ClaudeMDEdits) != 1 {
		t.Fatalf("len(ClaudeMDEdits) = %d, want 1", len(rep.ClaudeMDEdits))
	}
	edit := rep.ClaudeMDEdits[0]
	if edit.Path != parentClaudeMD || len(edit.Removed) != 1 || edit.Removed[0].LineNumber != 3 || edit.Removed[0].Line != "@AGENTS.md" {
		t.Fatalf("unexpected ClaudeMDEdit preview: %+v", edit)
	}
	if !strings.Contains(edit.DiffPreview, "-@AGENTS.md") {
		t.Fatalf("DiffPreview missing removed line:\n%s", edit.DiffPreview)
	}

	// Apply removes ONLY line 3, leaving every other line (including fenced example) untouched.
	tx := newDiskTx(desc, backups)
	if err := u.Apply(ctx, tx, rep.Plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	gotParent, err := os.ReadFile(parentClaudeMD) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatalf("read parent CLAUDE.md: %v", err)
	}
	wantParent := strings.Join([]string{
		"# Workspace CLAUDE.md",
		"",
		"",
		"Example fence:",
		"```markdown",
		"@AGENTS.md",
		"```",
		"Footer line.",
		"",
	}, "\n")
	if string(gotParent) != wantParent {
		t.Fatalf("parent CLAUDE.md after Apply:\ngot:  %q\nwant: %q", gotParent, wantParent)
	}
	// Child repo CLAUDE.md untouched.
	gotChild, err := os.ReadFile(childClaudeMD) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(gotChild, origChild) {
		t.Fatalf("child repo CLAUDE.md was modified: %q (err=%v)", gotChild, err)
	}

	res, err := u.Verify(ctx, rep.Plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify = (%+v, %v), want OutcomeVerified", res, err)
	}

	// Revert restores parent CLAUDE.md byte-for-byte.
	receipt := tx.receipt(rep.Plan.Digest)
	if err := u.Revert(ctx, newDiskTx(desc, agentsettings.NewMemoryBackupStore()), receipt); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	restoredParent, err := os.ReadFile(parentClaudeMD) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(restoredParent, origParent) {
		t.Fatalf("parent CLAUDE.md after Revert:\ngot:  %q\nwant: %q (err=%v)", restoredParent, origParent, err)
	}
}

func TestPersonOwnedParentClaudeMDNeverEditedAndGetsGuidedStep(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		content        string
		markInOptions  bool
		markInConfig   bool
		wantLineNumber int
	}{
		{
			name:           "marked via Options.PersonOwnedClaudeMD",
			content:        strings.Join([]string{"# My root file", "@AGENTS.md", "Keep everything.", ""}, "\n"),
			markInOptions:  true,
			wantLineNumber: 2,
		},
		{
			name:           "marked via Inputs.Config",
			content:        strings.Join([]string{"# My root file", "", "@./AGENTS.md", "Keep everything.", ""}, "\n"),
			markInConfig:   true,
			wantLineNumber: 3,
		},
		{
			name:           "marked via in-file owner=person comment",
			content:        strings.Join([]string{"<!-- wskit:owner=person -->", "# My notes", "@AGENTS.md", "Keep.", ""}, "\n"),
			wantLineNumber: 3,
		},
		{
			name:           "marked via in-file person-owned comment",
			content:        strings.Join([]string{"<!-- WSKIT:PERSON-OWNED -->", "@AGENTS.md", "Keep.", ""}, "\n"),
			wantLineNumber: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			base := t.TempDir()
			home := filepath.Join(base, "account")
			work := filepath.Join(base, "work")
			mustMkdirAll(t, filepath.Join(home, ".claude"))

			claudeMDPath := filepath.Join(work, "CLAUDE.md")
			orig := []byte(tc.content)
			mustWriteFile(t, claudeMDPath, orig, 0o600)

			var personOwnedOpt []string
			if tc.markInOptions {
				personOwnedOpt = []string{claudeMDPath}
			}
			inCfg := map[contract.ConfigKey]string{}
			if tc.markInConfig {
				inCfg[agentsettings.ConfigPersonOwnedClaudeMD] = claudeMDPath
			}

			backups := agentsettings.NewMemoryBackupStore()
			u := agentsettings.New(agentsettings.Options{
				Discovery: agentsettings.DiscoveryOptions{
					OS:             agentsettings.OSLinux,
					HomeDir:        home,
					WorkspaceRoots: []string{work},
				},
				PersonOwnedClaudeMD: personOwnedOpt,
				Machine:             "acme-ws-001",
				Account:             "agent-01",
				Backups:             backups,
			})

			desc, err := u.Describe(ctx)
			if err != nil {
				t.Fatalf("Describe: %v", err)
			}
			if !tc.markInConfig && slices.Contains(desc.OwnedPaths, claudeMDPath) {
				t.Fatalf("person-owned CLAUDE.md %q must never appear in OwnedPaths", claudeMDPath)
			}

			rep, err := u.PlanDetails(ctx, contract.Inputs{
				Config:   inCfg,
				Platform: contract.PlatformFacts{OS: agentsettings.OSLinux},
			})
			if err != nil {
				t.Fatalf("PlanDetails: %v", err)
			}
			for _, ch := range rep.Plan.Changes {
				if ch.Target == claudeMDPath {
					t.Fatalf("person-owned CLAUDE.md %q must not appear in Plan.Changes", claudeMDPath)
				}
			}
			if len(rep.ClaudeMDEdits) != 0 {
				t.Fatalf("person-owned CLAUDE.md must not produce automated edit previews: %+v", rep.ClaudeMDEdits)
			}
			if len(rep.Handovers) != 1 {
				t.Fatalf("len(Handovers) = %d, want 1", len(rep.Handovers))
			}
			ho := rep.Handovers[0]
			if len(ho.NumberedSteps) < 2 || len(ho.VerifySteps) == 0 || len(ho.UndoSteps) == 0 {
				t.Fatalf("guided step missing numbered/verify/undo steps: %+v", ho)
			}
			if !strings.Contains(ho.ExactValue, "AGENTS.md") {
				t.Fatalf("guided step ExactValue = %q, want @AGENTS.md line", ho.ExactValue)
			}
			rendered := agentsettings.FormatHandoverText(ho)
			if !strings.Contains(rendered, "HAND-OVER") || !strings.Contains(rendered, claudeMDPath) {
				t.Fatalf("rendered handover missing expected text:\n%s", rendered)
			}

			// Apply updates Claude home settings, emits EventHandover, and NEVER modifies person-owned CLAUDE.md.
			tx := newDiskTx(desc, backups)
			if err := u.Apply(ctx, tx, rep.Plan); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			after, err := os.ReadFile(claudeMDPath) //nolint:gosec // test temp dir
			if err != nil || !bytes.Equal(after, orig) {
				t.Fatalf("person-owned CLAUDE.md was modified!\ngot:  %q\nwant: %q (err=%v)", after, orig, err)
			}
			sawHandoverEvent := false
			for _, ev := range tx.recordedEvents() {
				if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, claudeMDPath) {
					sawHandoverEvent = true
				}
			}
			if !sawHandoverEvent {
				t.Fatalf("Apply did not emit EventHandover for person-owned CLAUDE.md; events=%+v", tx.recordedEvents())
			}

			// Doctor still reports the person-owned CLAUDE.md until the person removes the line.
			docOpts := agentsettings.DoctorOptions{
				Discovery: agentsettings.DiscoveryOptions{
					OS:             agentsettings.OSLinux,
					HomeDir:        home,
					WorkspaceRoots: []string{work},
				},
				PersonOwnedClaudeMD: personOwnedOpt,
				Machine:             "acme-ws-001",
				Account:             "agent-01",
			}
			if tc.markInConfig {
				docOpts.PersonOwnedClaudeMD = []string{claudeMDPath}
			}
			docBefore, err := agentsettings.CheckDoctor(ctx, docOpts)
			if err != nil {
				t.Fatalf("CheckDoctor before manual removal: %v", err)
			}
			if docBefore.OK() {
				t.Fatalf("doctor must report person-owned CLAUDE.md until @AGENTS.md is removed")
			}
			foundParentFinding := false
			for _, f := range docBefore.Findings {
				if f.Code == agentsettings.FindingParentClaudeMDImport && f.Path == claudeMDPath {
					foundParentFinding = true
					if !f.PersonOwned || f.GuidedStep == nil {
						t.Fatalf("finding should mark PersonOwned=true and include GuidedStep: %+v", f)
					}
					if len(f.ImportMatches) != 1 || f.ImportMatches[0].LineNumber != tc.wantLineNumber {
						t.Fatalf("ImportMatches = %+v, want line %d", f.ImportMatches, tc.wantLineNumber)
					}
				}
			}
			if !foundParentFinding {
				t.Fatalf("doctor did not report parent CLAUDE.md finding: %+v", docBefore.Findings)
			}

			// Once the person removes the import line manually, doctor passes cleanly.
			cleaned, _ := agentsettings.RemoveAgentsMDImports(orig)
			mustWriteFile(t, claudeMDPath, cleaned, 0o600)
			docAfter, err := agentsettings.CheckDoctor(ctx, docOpts)
			if err != nil {
				t.Fatalf("CheckDoctor after manual removal: %v", err)
			}
			if !docAfter.OK() || docAfter.HasFindings() {
				t.Fatalf("doctor still reported findings after removal: %+v", docAfter.Findings)
			}
		})
	}
}

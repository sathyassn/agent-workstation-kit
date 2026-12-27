package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
	"github.com/sathyassn/agent-workstation-kit/internal/units/tools"
)

const (
	toolsFile  = tools.ConfigFilename
	claudeName = "npm:@anthropic-ai/claude-code"
)

var (
	applyTools  = []string{"tools", "apply", "--apply"}
	revertTools = []string{"tools", "revert"}
)

// toolsHome is an account with a stand-in for mise. The folder of mise holds one
// file for each installed version. installs are the commands that would have
// downloaded something.
type toolsHome struct {
	*recoveryHome
	list     tools.List
	installs []platform.LaunchSpec
}

func newToolsHome(t *testing.T) *toolsHome {
	t.Helper()
	list, err := tools.ReadList()
	if err != nil {
		t.Fatal(err)
	}
	h := &toolsHome{recoveryHome: newRecoveryHome(t), list: list}
	for _, dir := range []string{".local/bin", ".local/share/mise"} {
		if err := os.MkdirAll(h.path(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tool, err := filepath.Abs(filepath.Join("testdata", "mise-tools-stand-in"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tool, h.path(".local/bin/mise")); err != nil {
		t.Fatal(err)
	}
	h.mise(t, "mise-version", "2026.12.7 linux-x64 (2026-12-20)")
	h.onRun = func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		h.installs = append(h.installs, spec)
		h.installAll(t)
		return contract.CommandResult{}, nil
	}
	return h
}

// mise writes a file into the folder of mise, which the stand-in reads.
func (h *toolsHome) mise(t *testing.T, name, text string) {
	t.Helper()
	h.write(t, filepath.Join(".local/share/mise", name), text+"\n")
}

func (h *toolsHome) installAll(t *testing.T) {
	t.Helper()
	var lines []string
	for name, versions := range h.list.Versions {
		for _, version := range versions {
			lines = append(lines, name+"@"+version)
		}
	}
	slices.Sort(lines)
	h.mise(t, "installed", strings.Join(lines, "\n"))
	h.mise(t, "claude-says", h.list.Versions[claudeName][0]+" (Claude Code)")
}

// answersRuntimesToo lets the stand-in answer the questions of the part runtimes.
func (h *toolsHome) answersRuntimesToo(t *testing.T) {
	t.Helper()
	folder, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$1\" in\ncurrent | where) exec '" + folder + "/mise-stand-in' \"$@\" ;;\nesac\nexec '" + folder + "/mise-tools-stand-in' \"$@\"\n"
	if err := os.Remove(h.path(".local/bin/mise")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.path(".local/bin/mise"), []byte(script), 0o700); err != nil { //nolint:gosec // a program of the test
		t.Fatal(err)
	}
	h.write(t, installedFile, "")
}

func TestToolsPartWholeCircle(t *testing.T) {
	h := newToolsHome(t)
	h.unchanged(t, func() {
		for _, args := range [][]string{{"tools", "plan"}, {"tools", "apply"}} {
			says(t, h.ok(t, args...), "create "+h.path(toolsFile), "set mise:install ", "gh@"+h.list.Versions["gh"][0],
				claudeName+"@"+h.list.Versions[claudeName][0], "An undo does not take back: the tools that mise installed",
				"An undo does not take back: the folder "+h.path(filepath.Dir(toolsFile))+", which this part makes")
		}
		says(t, h.ok(t, "tools", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertTools...), "Nothing to undo")
		h.fails(t, contract.ExitFailed, nil, "tools", "verify")
	})
	if len(h.installs) != 0 {
		t.Fatalf("a command without --apply started %v", h.installs)
	}
	says(t, h.ok(t, applyTools...), "Applied tools", "wskit tools revert")
	config := h.read(t, toolsFile)
	if !strings.HasSuffix(config, string(h.list.Text)) || strings.Contains(config, "latest") {
		t.Errorf("the file is not the list of the kit:\n%s", config)
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, "tools", "verify"), "tools: verified")
		says(t, h.ok(t, "tools", "status"), "tools: in place", "can take the changes back")
	})
	says(t, h.ok(t, applyTools...), "no file changes needed")
	if len(h.installs) != 1 || h.read(t, toolsFile) != config {
		t.Fatalf("a second apply: %d installs", len(h.installs))
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, revertTools...), "These stay: the tools that mise installed", "`mise prune`", "The list names ", claudeName)
	})
	h.ok(t, h.approved(t, revertTools)...)
	if h.read(t, toolsFile) != "(absent)" || h.read(t, ".local/share/mise/installed") == "(absent)" {
		t.Fatal("the undo must remove the file and leave the tools")
	}
	h.ok(t, applyTools...)
	if len(h.installs) != 1 {
		t.Fatalf("%d installs, although every tool was still there", len(h.installs))
	}
}

// mise sees the list and nothing else, also when the account has files and
// variables that name other versions.
func TestToolsPartShowsMiseOnlyTheList(t *testing.T) {
	h := newToolsHome(t)
	h.write(t, "mise.toml", "[tools]\ngh = '1.0.0'\n")
	var seen string
	works := h.onRun
	h.onRun = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		for _, setting := range spec.Argv {
			if file, ok := strings.CutPrefix(setting, "MISE_GLOBAL_CONFIG_FILE="); ok {
				data, err := os.ReadFile(file) //nolint:gosec // the file that the part made
				if err != nil {
					t.Error(err)
				}
				seen = string(data)
			}
		}
		return works(ctx, spec)
	}
	h.ok(t, applyTools...)
	if seen != string(h.list.Text) {
		t.Errorf("mise saw\n%s", seen)
	}
	argv := h.installs[0].Argv
	if argv[0] != "/usr/bin/env" || !slices.Equal(argv[len(argv)-3:], []string{h.path(".local/bin/mise"), "--yes", "install"}) {
		t.Errorf("the install ran %q", argv)
	}
	for _, setting := range []string{"HOME=", "MISE_SYSTEM_CONFIG_DIR=", "MISE_CEILING_PATHS="} {
		at := slices.IndexFunc(argv, func(a string) bool { return strings.HasPrefix(a, setting) })
		if at < 0 || strings.HasPrefix(strings.TrimPrefix(argv[at], setting), h.home) {
			t.Errorf("%s does not keep the files of the account away: %q", setting, argv)
		}
	}
	if !slices.Contains(argv, "MISE_DATA_DIR="+h.path(".local/share/mise")) || strings.HasPrefix(h.installs[0].Dir, h.home) {
		t.Errorf("dir = %s, argv = %q", h.installs[0].Dir, argv)
	}
	if _, err := os.Stat(h.installs[0].Dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the private folder is still there: %v", err)
	}
	for _, spec := range h.installs[0].Env {
		if strings.Contains(spec, "TOKEN") {
			t.Errorf("mise got %s", spec)
		}
	}
}

func TestToolsPartIsBlocked(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *toolsHome)
		says   string
	}{
		"an old mise": {says: "mise is version 2026.10.16, and the list needs 2026.10.17", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.mise(t, "mise-version", "2026.10.16 linux-x64")
		}},
		"Claude Code without its program": {says: "mise uninstall 'npm:@anthropic-ai/claude-code@", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.installAll(t)
			if err := os.Remove(h.path(".local/share/mise/claude-says")); err != nil {
				t.Fatal(err)
			}
		}},
		"a file of a person": {says: "exists and wskit did not write it", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			if err := os.MkdirAll(h.path(filepath.Dir(toolsFile)), 0o700); err != nil {
				t.Fatal(err)
			}
			h.write(t, toolsFile, "[tools]\n")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newToolsHome(t)
			tc.change(t, h)
			h.unchanged(t, func() {
				says(t, h.ok(t, "tools", "apply"), "blocked: ", tc.says)
				h.fails(t, contract.ExitRefused, []string{tc.says}, applyTools...)
			})
			if len(h.installs) != 0 {
				t.Fatalf("a refused apply started %v", h.installs)
			}
		})
	}
}

// While a tool of the list is missing, every command that only reads leaves the account as
// it is, also the folders of mise. On its own mise would install the tool as soon as
// somebody asks Claude Code for its version.
func TestToolsPartReadsWithoutInstalling(t *testing.T) {
	for name, applied := range map[string]bool{"before the first apply": false, "with a newer list": true} {
		t.Run(name, func(t *testing.T) {
			h := newToolsHome(t)
			gh := "gh@" + h.list.Versions["gh"][0]
			if applied {
				h.ok(t, applyTools...)
			} else {
				h.installAll(t)
			}
			h.mise(t, "installed", strings.Replace(strings.TrimSpace(h.read(t, ".local/share/mise/installed")), gh+"\n", "", 1))
			h.unchanged(t, func() {
				says(t, h.ok(t, "tools", "plan"), "mise:install "+gh)
				says(t, h.ok(t, "tools", "apply"), "mise:install "+gh)
				h.ok(t, "tools", "status")
				h.fails(t, contract.ExitFailed, nil, "tools", "verify")
			})
		})
	}
}

// An install that was cut off counts as missing, although mise gets another folder for
// its state.
func TestToolsPartSeesACutOffInstall(t *testing.T) {
	h := newToolsHome(t)
	h.installAll(t)
	version := h.list.Versions["gh"][0]
	if err := os.MkdirAll(h.path(".local/state/mise/incomplete-installs/gh/"+version), 0o700); err != nil {
		t.Fatal(err)
	}
	h.write(t, ".local/state/mise/incomplete-installs/gh/"+version+"/incomplete", "")
	h.unchanged(t, func() { says(t, h.ok(t, "tools", "plan"), "mise:install gh@"+version) })
}

// After a failed or incomplete installation the file goes, and the same command goes
// on.
func TestToolsPartAfterAFailedInstall(t *testing.T) {
	for name, tc := range map[string]struct {
		exit int
		does func(t *testing.T, h *toolsHome)
		says string
	}{
		"mise fails":       {exit: 1, says: "mise did not finish", does: func(*testing.T, *toolsHome) {}},
		"nothing is there": {says: "tools", does: func(*testing.T, *toolsHome) {}},
		"another Claude Code": {says: "tools", does: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.installAll(t)
			h.mise(t, "claude-says", "2.0.0 (Claude Code)")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newToolsHome(t)
			works := h.onRun
			h.onRun = func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
				tc.does(t, h)
				return contract.CommandResult{ExitCode: tc.exit}, nil
			}
			h.fails(t, contract.ExitFailed, []string{tc.says}, applyTools...)
			if got := h.read(t, toolsFile); got != "(absent)" {
				t.Fatalf("the file stayed:\n%s", got)
			}
			if err := os.Remove(h.path(".local/share/mise/installed")); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			h.onRun = works
			h.ok(t, applyTools...)
		})
	}
}

// Ctrl-C, a closed terminal and a shutdown end mise as in the part runtimes: the file
// goes, no run stays open, what mise installed until then stays, and the next apply goes
// on with the rest.
func TestToolsPartEndsMiseWhenStopped(t *testing.T) {
	h := newToolsHome(t)
	works, stop := h.onRun, make(chan struct{})
	h.watch = &runtimes.Watch{Stopped: func() (<-chan struct{}, func()) { return stop, func() {} }}
	h.onRun = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if h.read(t, toolsFile) == "(absent)" || spec.PackageTransaction {
			t.Errorf("the install started before the file was written, or nothing may end it: %t", spec.PackageTransaction)
		}
		h.mise(t, "installed", "gh@"+h.list.Versions["gh"][0])
		close(stop)
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Error("mise was not told to stop")
		}
		return contract.CommandResult{ExitCode: 143}, nil
	}
	h.fails(t, contract.ExitCancelled, []string{"stopped by request"}, applyTools...)
	if got := h.read(t, toolsFile); got != "(absent)" {
		t.Errorf("the file stayed:\n%s", got)
	}
	h.watch, h.onRun = nil, works
	h.unchanged(t, func() {
		says(t, h.ok(t, "tools", "status"), "not in place", "no changes recorded")
		if out := h.ok(t, "tools", "apply"); strings.Contains(out, " gh@") {
			t.Errorf("the next apply installs gh again:\n%s", out)
		}
	})
	h.ok(t, applyTools...)
}

// withGit gives the account Git and Git LFS. Git knows the settings names.
func (h *toolsHome) withGit(t *testing.T, names ...string) {
	t.Helper()
	git, err := filepath.Abs(filepath.Join("testdata", "git-config-stand-in"))
	if err != nil {
		t.Fatal(err)
	}
	h.gitTools = tools.Git{Git: git, LFS: "/usr/bin/git-lfs"}
	if len(names) > 0 {
		h.write(t, "git-knows", strings.Join(names, "\n")+"\n")
	}
}

func TestToolsPartAddsTheLinesForGitLFS(t *testing.T) {
	const mine, later = "[user]\n\tname = Lab Agent\n", "[pull]\n\trebase = true\n"
	block := "# BEGIN wskit-git-lfs\n" + tools.LFSBlock().Body + "# END wskit-git-lfs\n"
	for name, before := range map[string]string{"no file": "(absent)", "a file of the person": mine} {
		t.Run(name, func(t *testing.T) {
			h := newToolsHome(t)
			h.withGit(t)
			own := ""
			if before == mine {
				own = mine
				h.write(t, ".gitconfig", mine)
			}
			h.unchanged(t, func() {
				says(t, h.ok(t, "tools", "plan"), h.path(".gitconfig"), "\nGit does not know Git LFS yet. wskit adds its lines to ")
			})
			h.ok(t, applyTools...)
			if got := h.read(t, ".gitconfig"); got != own+block {
				t.Fatalf("the Git settings are\n%s", got)
			}
			says(t, h.ok(t, "tools", "verify"), "the lines of wskit for Git LFS are in")
			says(t, h.ok(t, applyTools...), "no file changes needed")
			h.ok(t, h.approved(t, revertTools)...)
			if got := h.read(t, ".gitconfig"); got != before {
				t.Fatalf("after the undo the Git settings are\n%s", got)
			}
		})
	}
	t.Run("the person edits the file later", func(t *testing.T) {
		h := newToolsHome(t)
		h.withGit(t)
		h.write(t, ".gitconfig", mine)
		h.ok(t, applyTools...)
		h.write(t, ".gitconfig", h.read(t, ".gitconfig")+later)
		h.ok(t, h.approved(t, revertTools)...)
		if got := h.read(t, ".gitconfig"); got != mine+later {
			t.Fatalf("after the undo the Git settings are\n%s", got)
		}
	})
	t.Run("the person changes the lines of the kit", func(t *testing.T) {
		h := newToolsHome(t)
		h.withGit(t)
		h.ok(t, applyTools...)
		h.write(t, ".gitconfig", strings.Replace(h.read(t, ".gitconfig"), "required = true", "required = false", 1))
		h.unchanged(t, func() {
			says(t, h.ok(t, "tools", "status"), "not in place", "because a file changed since")
			h.fails(t, contract.ExitDriftFound, []string{h.path(".gitconfig")}, revertTools...)
		})
	})
}

func TestToolsPartLeavesTheGitSettings(t *testing.T) {
	all := []string{"filter.lfs.clean", "filter.lfs.smudge", "filter.lfs.process"}
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *toolsHome)
		says   string
	}{
		"without Git LFS": {says: "Git LFS is not installed", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.withGit(t)
			h.gitTools.LFS = ""
		}},
		"without Git": {says: "no Git that wskit can ask", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.withGit(t)
			h.gitTools.Git = ""
		}},
		"all lines are there": {says: "Git knows Git LFS already", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.withGit(t, all...)
		}},
		"some lines are there": {says: "only some of the lines", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.withGit(t, all[:2]...)
		}},
		"broken settings": {says: "Git cannot read its settings", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.withGit(t)
			h.write(t, "git-is-broken", "")
		}},
		"a link": {says: "is a link", change: func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.withGit(t)
			h.write(t, "dotfiles-gitconfig", "[user]\n")
			if err := os.Remove(h.path(".gitconfig")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(h.path("dotfiles-gitconfig"), h.path(".gitconfig")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newToolsHome(t)
			h.write(t, ".gitconfig", "[user]\n")
			tc.change(t, h)
			h.ok(t, applyTools...)
			says(t, h.ok(t, "tools", "verify"), "verified", tc.says)
			if got := h.read(t, ".gitconfig"); got != "[user]\n" {
				t.Errorf("the Git settings are\n%s", got)
			}
			h.ok(t, h.approved(t, revertTools)...)
		})
	}
}

func TestToolsPartKeepsAnEditedFile(t *testing.T) {
	h := newToolsHome(t)
	h.ok(t, applyTools...)
	h.write(t, toolsFile, h.read(t, toolsFile)+"gws = \"1.0.0\"\n")
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"wskit changed nothing", h.path(toolsFile)}, applyTools...)
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(toolsFile)}, revertTools...)
	})
}

// The part was applied, and what it wants was there already at one place. So the
// journal does not know that place. What the person writes there later stays.
func TestToolsPartKeepsWhatItsJournalDoesNotKnow(t *testing.T) {
	kit := newToolsHome(t)
	kit.withGit(t)
	kit.ok(t, applyTools...)
	for name, tc := range map[string]struct {
		file   string
		edit   func(text string) string
		reason string
	}{
		"the list": {
			toolsFile, func(string) string { return "[tools]\n" }, "exists and wskit did not write it",
		},
		"the block for Git LFS": {
			".gitconfig", func(text string) string { return strings.Replace(text, "required = true", "required = false", 1) },
			"holds a block with the marks of wskit in lines 1 to 7",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newToolsHome(t)
			h.withGit(t)
			if err := os.MkdirAll(h.path(filepath.Dir(toolsFile)), 0o700); err != nil {
				t.Fatal(err)
			}
			h.write(t, tc.file, kit.read(t, tc.file))
			h.ok(t, applyTools...)
			h.write(t, tc.file, tc.edit(h.read(t, tc.file)))
			h.unchanged(t, func() {
				says(t, h.ok(t, "tools", "plan"), "blocked: "+h.path(tc.file), tc.reason)
				h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", tc.reason}, applyTools...)
			})
			// The way that the message names works.
			if err := os.Remove(h.path(tc.file)); err != nil {
				t.Fatal(err)
			}
			h.ok(t, applyTools...)
		})
	}
}

func TestToolsPartJSON(t *testing.T) {
	h := newToolsHome(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, "tools", "plan", "--json")))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "tools", "explain", "--json")))
	h.ok(t, applyTools...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "tools", "status", "--json")))
}

// The default of the list must be the version that runtimes installs, because both
// files name it.
func TestTheListAndRuntimesNameOneNode(t *testing.T) {
	t.Parallel()
	list, err := tools.ReadList()
	if err != nil {
		t.Fatal(err)
	}
	part, _ := findAccountPart(contract.UnitRuntimes)
	if first := list.Versions["node"][0]; !strings.Contains(string(part.explain.Default), `"`+first+`"`) {
		t.Errorf("the list begins with %s, runtimes installs %s", first, part.explain.Default)
	}
}

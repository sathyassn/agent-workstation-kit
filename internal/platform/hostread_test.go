package platform_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func writeBelow(t *testing.T, root, path, text string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHostReaderFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	r := platform.HostReader{Root: root}
	writeBelow(t, root, "/etc/sudoers.d/admin", "abc")
	writeBelow(t, root, "/etc/sudoers.d/below/more", "more")
	writeBelow(t, root, "/outside/file", "outside")
	for link, target := range map[string]string{
		"/etc/sudoers.d/link":   "admin",
		"/etc/sudoers.d/folder": "../../outside",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}

	files, err := r.Files(t.Context(), []string{"/etc/hosts", "/etc/sudoers.d/admin"}, []string{"/etc/sudoers.d", "/etc/none.d"})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	want := []string{"/etc/sudoers.d/admin", "/etc/sudoers.d/below/more", "/etc/sudoers.d/folder", "/etc/sudoers.d/link"}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	const abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if f := files[0]; f.Kind != contract.StateFileRegular || f.Digest != abc || f.Mode != 0o600 || f.UID != os.Getuid() || f.ModTime != nil {
		t.Errorf("regular file = %+v", f)
	}
	if f := files[2]; f.Kind != contract.StateFileSymlink || f.Link != "../../outside" || f.Digest != "" {
		t.Errorf("the link to a folder was followed: %+v", f)
	}
}

func TestHostReaderRefusesTooManyFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for i := range 5001 {
		writeBelow(t, root, fmt.Sprintf("/etc/many.d/%d", i), "")
	}
	_, err := platform.HostReader{Root: root}.Files(t.Context(), nil, []string{"/etc/many.d"})
	if !errors.Is(err, platform.ErrTooManyFiles) {
		t.Fatalf("err = %v, want ErrTooManyFiles", err)
	}
}

func TestHostReaderText(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	r := platform.HostReader{Root: root}
	writeBelow(t, root, "/etc/passwd", "one\n")
	if err := os.Symlink("passwd", filepath.Join(root, "etc/link")); err != nil {
		t.Fatal(err)
	}
	if text, err := r.Text("/etc/passwd"); err != nil || text != "one\n" {
		t.Errorf("Text = %q, %v", text, err)
	}
	if text, err := r.Text("/etc/group"); err != nil || text != "" {
		t.Errorf("Text of a missing file = %q, %v", text, err)
	}
	if _, err := r.Text("/etc/link"); err == nil {
		t.Error("Text followed a link")
	}
}

// /etc/ssh/crypto.conf of macOS 26 is a link. Text refuses every link, and TextOfSystem
// follows one that only root can lead somewhere else.
func TestHostReaderFollowsOnlyALinkOfRoot(t *testing.T) {
	t.Parallel()
	const (
		link   = "/private/etc/ssh/crypto.conf"
		folder = "/private/etc/ssh/crypto"
		file   = folder + "/apple.conf"
		home   = "/Users/lab"
	)
	for name, c := range map[string]struct {
		target  string         // of the link; empty is crypto/apple.conf
		owners  map[string]int // who has a path, when it is not root
		open    map[string]os.FileMode
		missing bool // nothing is behind the link
		unsafe  bool
		fails   bool // for another reason
	}{
		"as macOS makes it":             {},
		"from the top, over a link":     {target: "/etc/ssh/crypto/apple.conf"},
		"over another link":             {target: "second.conf"},
		"up and down again":             {target: "../ssh/./crypto//apple.conf"},
		"nothing is there":              {target: "crypto/none.conf", missing: true},
		"it leads to itself":            {target: "crypto.conf", unsafe: true},
		"a folder is there":             {target: "crypto", fails: true},
		"through a file":                {target: "crypto/apple.conf/x", fails: true},
		"the link is of somebody":       {owners: map[string]int{link: 501}, unsafe: true},
		"the file is of somebody":       {owners: map[string]int{file: 501}, unsafe: true},
		"the folder is of somebody":     {owners: map[string]int{folder: 501}, unsafe: true},
		"a folder above is of somebody": {owners: map[string]int{"/private/etc": 501}, unsafe: true},
		"the top is of somebody":        {owners: map[string]int{"/": 501}, unsafe: true},
		"the second link is of somebody": {
			target: "second.conf", owners: map[string]int{"/private/etc/ssh/second.conf": 501}, unsafe: true,
		},
		"it leads to a home":          {target: home + "/x.conf", owners: map[string]int{home: 501}, unsafe: true},
		"a group can write the file":  {open: map[string]os.FileMode{file: 0o664}, unsafe: true},
		"all can write the folder":    {open: map[string]os.FileMode{folder: 0o777}, unsafe: true},
		"all can write, with the bit": {open: map[string]os.FileMode{folder: 0o777 | os.ModeSticky}, unsafe: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeBelow(t, root, file, "Ciphers x\n")
			writeBelow(t, root, home+"/x.conf", "of lab\n")
			target := c.target
			if target == "" {
				target = "crypto/apple.conf"
			}
			for from, to := range map[string]string{link: target, "/private/etc/ssh/second.conf": "crypto/apple.conf", "/etc": "private/etc"} {
				if err := os.Symlink(to, filepath.Join(root, from)); err != nil {
					t.Fatal(err)
				}
			}
			for path, mode := range c.open {
				if err := os.Chmod(filepath.Join(root, path), mode); err != nil {
					t.Fatal(err)
				}
			}
			r := platform.HostReader{Root: root, Owner: func(path string) int { return c.owners[path] }}
			text, err := r.TextOfSystem(link)
			want := "Ciphers x\n"
			if c.missing || c.unsafe || c.fails {
				want = ""
			}
			if text != want || (err != nil) != (c.unsafe || c.fails) || errors.Is(err, platform.ErrUnsafeLink) != c.unsafe {
				t.Errorf("TextOfSystem = %q, %v", text, err)
			}
			if _, err := r.Text(link); err == nil {
				t.Error("Text followed a link")
			}
		})
	}
	// Without a link it is Text, whoever has the file.
	root := t.TempDir()
	writeBelow(t, root, link, "plain\n")
	r := platform.HostReader{Root: root, Owner: func(string) int { return 501 }}
	if text, err := r.TextOfSystem(link); err != nil || text != "plain\n" {
		t.Errorf("a plain file = %q, %v", text, err)
	}
	if text, err := r.TextOfSystem("/none"); err != nil || text != "" {
		t.Errorf("a missing file = %q, %v", text, err)
	}
}

func TestHostReaderTool(t *testing.T) {
	t.Parallel()
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if argv[1] == "bad" {
			return platform.ExecResult{ExitCode: 3, Stderr: "first line\nsecond line"}, nil
		}
		return platform.ExecResult{Stdout: "ok"}, nil
	})
	r := platform.HostReader{Runner: runner, CheckTool: func(path string) error {
		if path != "/usr/bin/tool" {
			return platform.ErrUntrustedBinary
		}
		return nil
	}}
	if out, err := r.Tool(t.Context(), "/usr/bin/tool", "good"); err != nil || out != "ok" {
		t.Errorf("Tool = %q, %v", out, err)
	}
	_, err := r.Tool(t.Context(), "/usr/bin/tool", "bad")
	if !errors.Is(err, platform.ErrProviderCommandFailed) || !strings.Contains(err.Error(), "ended with 3: first line") || strings.Contains(err.Error(), "second") {
		t.Errorf("failed tool = %v", err)
	}
	if _, err := r.Tool(t.Context(), "/tmp/tool", "good"); !errors.Is(err, platform.ErrUntrustedBinary) {
		t.Errorf("replaced tool = %v, want ErrUntrustedBinary", err)
	}
	if n := len(runner.Calls()); n != 2 {
		t.Errorf("%d tools ran, want 2", n)
	}
	for _, env := range runner.Envs() {
		if !slices.Contains(env, "LC_ALL=C") || slices.ContainsFunc(env, func(s string) bool { return strings.HasPrefix(s, "HOME=") }) {
			t.Errorf("environment = %v", env)
		}
	}
}

func TestHostReaderChecksToolsByDefault(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("a file of root is a trusted tool")
	}
	tool := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // it must look like a program
		t.Fatal(err)
	}
	runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) { return platform.ExecResult{}, nil })
	if _, err := (platform.HostReader{Runner: runner}).Tool(t.Context(), tool); !errors.Is(err, platform.ErrUntrustedBinary) {
		t.Fatalf("err = %v, want ErrUntrustedBinary", err)
	}
	if len(runner.Calls()) != 0 {
		t.Fatal("a tool that is not trusted ran")
	}
}

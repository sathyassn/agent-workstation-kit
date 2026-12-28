package gen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/catalog/gen"
)

func TestPartsPageHasOneRowPerFile(t *testing.T) {
	t.Parallel()
	cat := gen.Catalog{Units: []gen.UnitSpec{
		{ID: "ssh", Privilege: gen.OSString{Linux: "root", MacOS: "root"}},
		{ID: "shell", Privilege: gen.OSString{Linux: "agent", MacOS: "agent"}},
		{ID: "later", Privilege: gen.OSString{Linux: "agent", MacOS: "agent"}},
	}}
	root := t.TempDir()
	if page, err := gen.RenderPartsPage(root, cat); page != nil || err != nil {
		t.Fatalf("without a folder = %q, %v", page, err)
	}
	write := func(rel, text string) {
		t.Helper()
		name := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("docs/ssh.md", "# SSH\n")
	write("docs/shell.md", "# Shell\n")
	const ssh = "page = 'docs/ssh.md'\nubuntu = 'Remote login.'\nmac = '-'\n"
	write("registry/parts/ssh.toml", ssh+"not_proven = ['A run on a real server.']\n")
	write("registry/parts/shell.toml", "page = 'docs/shell.md'\nubuntu = 'A block.'\nmac = 'The same.'\n")
	page, err := gen.RenderPartsPage(root, cat)
	if err != nil {
		t.Fatal(err)
	}
	text := string(page)
	account, machine, _ := strings.Cut(text, "## For the whole machine")
	for part, want := range map[string]string{
		account: "| [`shell`](shell.md) | A block. | The same. |\n",
		machine: "| [`ssh`](ssh.md) | Remote login. | none |\n",
		text:    "- `ssh`: A run on a real server.\n",
	} {
		if !strings.Contains(part, want) {
			t.Errorf("the page does not show %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "later") {
		t.Errorf("a part without a file is on the page:\n%s", text)
	}

	for name, bad := range map[string]string{
		"unknown key": ssh + "extra = 1\n", "no text": "page = 'docs/ssh.md'\n", "no page": strings.Replace(ssh, "ssh.md", "gone.md", 1),
	} {
		write("registry/parts/ssh.toml", bad)
		if _, err := gen.RenderPartsPage(root, cat); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	write("registry/parts/ssh.toml", ssh)
	write("registry/parts/typo.toml", ssh)
	if _, err := gen.RenderPartsPage(root, cat); err == nil {
		t.Error("a file that is not named after a unit is accepted")
	}
}

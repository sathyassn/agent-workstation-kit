package mcp

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func stdioCatalog(args, version, more string) string {
	return "schema_version = 1\n[[mcp_server]]\nid = \"one\"\nkind = \"coding\"\ntransport = \"stdio\"\ncommand = \"npx\"\nargs = " + args +
		"\nversion = \"" + version + "\"\n" + more
}

// testCatalog has a server of each kind. The version of docs was raised once.
func testCatalog(t testing.TB) *Catalog {
	t.Helper()
	cat, err := ParseCatalog([]byte(`schema_version = 1
[[mcp_server]]
id = "docs"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "@example/docs@2.0.0"]
version = "2.0.0"
earlier_versions = ["1.0.0"]
[[mcp_server]]
id = "browser"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "@example/browser@0.3.1"]
version = "0.3.1"
[[mcp_server]]
id = "forge"
kind = "coding"
transport = "http"
url = "https://forge.example.com/mcp/"
requires_signin = true
[[mcp_server]]
id = "chat"
kind = "chat-connector"
transport = "http"
url = "https://chat.example.com/mcp"
`))
	if err == nil {
		return cat
	}
	t.Fatal(err)
	return nil
}

// AC-1: every server that runs here has an exact version.
func TestCatalogNeedsExactVersions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ args, version, more string }{
		"a floating tag":                  {`["-y", "@example/mcp@latest"]`, "1.0.0", ""},
		"a range":                         {`["-y", "@example/mcp@^1.0.0"]`, "^1.0.0", ""},
		"the version as another argument": {`["-y", "@example/mcp", "1.0.0"]`, "1.0.0", ""},
		"one of two packages without":     {`["-y", "-p", "@example/a@1.0.0", "-p", "@example/b", "bin"]`, "1.0.0", ""},
		"--package= without":              {`["-y", "--package=@example/mcp", "bin"]`, "1.0.0", ""},
		"an unknown flag of npx":          {`["-y", "--shell-auto-fallback", "@example/mcp@1.0.0"]`, "1.0.0", ""},
		"a local folder":                  {`["-y", "./local@1.0.0"]`, "1.0.0", ""},
		"a file":                          {`["-y", "file:../pkg@1.0.0"]`, "1.0.0", ""},
		"a git address":                   {`["-y", "git+https://example.invalid/org/pkg.git@1.0.0"]`, "1.0.0", ""},
		"an earlier version as a range":   {`["-y", "@example/mcp@1.0.0"]`, "1.0.0", `earlier_versions = ["0.x"]`},
		"a later package without":         {`["-y", "@example/mcp@1.0.0", "@example/b"]`, "1.0.0", ""},
		"a later package with a range":    {`["-y", "@example/mcp@1.0.0", "--headless", "@example/b@^2"]`, "1.0.0", ""},
		"a later word":                    {`["-y", "@example/mcp@1.0.0", "other"]`, "1.0.0", ""},
		"a later package after --":        {`["-y", "--", "@example/mcp@1.0.0", "@example/b"]`, "1.0.0", ""},
		"a later --package":               {`["-y", "@example/mcp@1.0.0", "--package=@example/b"]`, "1.0.0", ""},
		"a later -p":                      {`["-y", "@example/mcp@1.0.0", "-p", "@example/b@2.0.0"]`, "1.0.0", ""},
		"a package in a later option":     {`["-y", "@example/mcp@1.0.0", "--plugin=@example/b"]`, "1.0.0", ""},
		"a package after the program":     {`["-y", "-p", "@example/a@1.0.0", "bin", "@example/b"]`, "1.0.0", ""},
		"a package as the program":        {`["-y", "-p", "@example/a@1.0.0", "@example/b"]`, "1.0.0", ""},
		"only a later one has it":         {`["-y", "@example/mcp@2.0.0", "@example/b@1.0.0"]`, "1.0.0", ""},
	} {
		if _, err := ParseCatalog([]byte(stdioCatalog(tc.args, tc.version, tc.more))); !errors.Is(err, ErrUnpinnedVersion) {
			t.Errorf("%s: %v, want ErrUnpinnedVersion", name, err)
		}
	}
	for _, args := range []string{
		`["-y", "-p", "@example/a@1.0.0", "--package=@example/b@2.3.4", "bin"]`, `["-y", "@example/mcp@1.0.0", "--headless", "--browser=chrome"]`,
		`["-y", "@example/mcp@1.0.0", "@example/b@2.3.4", "--plugin=@example/c@0.1.0"]`, `["-y", "--", "@example/mcp@1.0.0", "--headless"]`,
	} {
		if _, err := ParseCatalog([]byte(stdioCatalog(args, "1.0.0", ""))); err != nil {
			t.Errorf("%s has exact versions: %v", args, err)
		}
	}
}

// The kit writes the address of a server into files and into its journal.
func TestCatalogRefusesAnAddressThatCanHoldASecret(t *testing.T) {
	t.Parallel()
	for _, url := range []string{"http://example.com/mcp", "https://user:word@example.com/mcp", "https://example.com/mcp?key=1", "https://example.com/#x", "https://"} {
		raw := "schema_version = 1\n[[mcp_server]]\nid = \"one\"\nkind = \"coding\"\ntransport = \"http\"\nurl = \"" + url + "\"\n"
		if _, err := ParseCatalog([]byte(raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: %v, want ErrInvalidConfig", url, err)
		}
	}
}

func TestShippedCatalog(t *testing.T) {
	t.Parallel()
	cat, err := LoadDefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if names := cat.Names(); !slices.Equal(names, []string{"context7", "github", "playwright"}) {
		t.Errorf("servers = %q", names)
	}
	for _, s := range cat.Servers {
		if s.DefaultEnabled || s.Kind != KindCoding || strings.Contains(s.URL+strings.Join(s.Args, " "), "example") {
			t.Errorf("%s is on by default, is a chat connector, or is made up: %+v", s.ID, s)
		}
	}
}

// The entries that the kit writes start these exact versions. The Playwright server
// below 0.0.40 lets a web page reach it (GHSA-6fg3-hvw7-2fwq).
func TestShippedEntries(t *testing.T) {
	t.Parallel()
	cat, err := LoadDefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for id, pinned := range map[string]string{
		"playwright": "@playwright/mcp@0.0.87",
		"context7":   "@upstash/context7-mcp@4.9.15",
	} {
		value := wanted(t, cat, id)
		for path, want := range map[string]string{
			claudePath: `"args": [`, codexPath: `args = ["-y", "` + pinned + `"]`,
		} {
			before := "{\n  \"mcpServers\": {}\n}\n"
			if path == codexPath {
				before = ""
			}
			data, err := mustParse(t, path, before).edit(place{kind: placeServer, path: path, id: id}, value, cat)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(data); !strings.Contains(got, want) || strings.Count(got, `"`+pinned+`"`) != 1 {
				t.Errorf("the entry of %s in %s is\n%s\nwant it to start %s", id, path, got, pinned)
			}
		}
	}
}

func TestChoice(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	yes, no := true, false
	last := choice{Servers: []string{"browser"}, AllowChatConnectors: &no}
	type values = map[contract.ConfigKey]string
	for name, tc := range map[string]struct {
		values values
		want   choice
		err    error
	}{
		"nothing new":                   {values{}, last, nil},
		"a file replaces all":           {values{ConfigKeyServers: "forge, docs,docs"}, choice{Servers: []string{"docs", "forge"}}, nil},
		"an empty list":                 {values{ConfigKeyServers: ""}, choice{}, nil},
		"add keeps the rest":            {values{ConfigKeyAdd: "docs"}, choice{Servers: []string{"browser", "docs"}, AllowChatConnectors: &no}, nil},
		"add twice":                     {values{ConfigKeyAdd: "browser"}, last, nil},
		"remove":                        {values{ConfigKeyRemove: "browser"}, choice{AllowChatConnectors: &no}, nil},
		"remove one that is not chosen": {values{ConfigKeyRemove: "docs"}, last, nil},
		"a chat connector":              {values{ConfigKeyServers: "chat"}, choice{}, ErrChatConnectorDisabled},
		"a chat connector with leave":   {values{ConfigKeyServers: "chat", ConfigKeyAllowChatConnectors: "true"}, choice{Servers: []string{"chat"}, AllowChatConnectors: &yes}, nil},
		"an unknown server":             {values{ConfigKeyServers: "docs,other"}, choice{}, ErrUnknownServer},
		"add an unknown server":         {values{ConfigKeyAdd: "other"}, choice{}, ErrUnknownServer},
		"add no server":                 {values{ConfigKeyAdd: ""}, choice{}, ErrUnknownServer},
		"remove an unknown server":      {values{ConfigKeyRemove: "other"}, choice{}, ErrUnknownServer},
		"not a switch":                  {values{ConfigKeyAllowChatConnectors: "maybe"}, choice{}, ErrInvalidConfig},
	} {
		got, err := chooseFrom(cat, last, tc.values)
		if !errors.Is(err, tc.err) {
			t.Errorf("%s: %v, want %v", name, err, tc.err)
			continue
		}
		if tc.err != nil {
			continue
		}
		if string(got.render()) != string(tc.want.render()) {
			t.Errorf("%s: %s, want %s", name, got.render(), tc.want.render())
		}
		again, err := readChoice("record", got.render())
		if err != nil || string(again.render()) != string(got.render()) {
			t.Errorf("%s: the record reads back as %s, %v", name, again.render(), err)
		}
	}
}

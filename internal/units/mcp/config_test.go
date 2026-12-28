package mcp

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const (
	claudePath = "/lab/.claude.json"
	agyPath    = "/lab/.gemini/config/mcp_config.json"
	codexPath  = "/lab/.codex/config.toml"
	flagPath   = "/lab/.claude/settings.json"
)

func mustParse(t testing.TB, path, text string) config {
	t.Helper()
	c, err := parseConfig(path, []byte(text))
	if err != nil {
		t.Fatalf("read %q: %v", text, err)
	}
	return c
}

func wanted(t testing.TB, cat *Catalog, id string) string {
	t.Helper()
	s, ok := cat.Lookup(id)
	if !ok {
		t.Fatalf("no server %s", id)
	}
	return s.entry().value()
}

// put gives a place a value and proves that the file then holds it.
func put(t testing.TB, cat *Catalog, c config, p place, want string) config {
	t.Helper()
	text, err := c.edit(p, want, cat)
	if err != nil {
		t.Fatalf("give %s the value %q in %q: %v", p.key(), want, c.data, err)
	}
	next := mustParse(t, c.path, string(text))
	if got := next.value(p, cat); got != want {
		t.Fatalf("%s = %q after the edit, want %q\n%s", p.key(), got, want, text)
	}
	return next
}

// Adding servers and taking them out again gives the bytes from before, in every
// layout that a program or a person writes.
func TestEditsGoBackByteForByte(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	for name, tc := range map[string]struct{ path, text string }{
		"a new JSON file":           {claudePath, "{}\n"},
		"as Claude Code writes":     {claudePath, "{\n  \"numStartups\": 12345678901234567890,\n  \"projects\": {\n    \"/x\": {}\n  }\n}"},
		"with servers of a person":  {claudePath, "{\n  \"mcpServers\": {\n    \"mine\": {\n      \"command\": \"x\",\n      \"env\": {\n        \"KEY\": \"value\"\n      }\n    }\n  },\n  \"last\": 1.50\n}\n"},
		"an empty group":            {claudePath, "{\n  \"mcpServers\": {},\n  \"a\": \"\\u00e9 <b>\"\n}\n"},
		"on one line":               {claudePath, `{"a":1,"mcpServers":{"mine":{"command":"x"}},"b":[1,2]}`},
		"on one line with spaces":   {claudePath, `{"a": 1, "mcpServers": {"mine": {"command": "x"}}}`},
		"tabs":                      {claudePath, "{\n\t\"a\": 1,\n\t\"mcpServers\": {\n\t\t\"mine\": {}\n\t}\n}\n"},
		"four spaces and CRLF":      {claudePath, "{\r\n    \"a\": 1\r\n}\r\n"},
		"agy":                       {agyPath, "{\n  \"mcpServers\": {\n    \"mine\": {\n      \"serverUrl\": \"https://a.example.com\"\n    }\n  }\n}\n"},
		"an empty TOML file":        {codexPath, ""},
		"TOML of Codex":             {codexPath, "# mine\nmodel = \"x\"\n\n[projects.\"/a b\"]\ntrust_level = \"trusted\"\n"},
		"TOML without a line end":   {codexPath, "model = \"x\""},
		"TOML with an empty end":    {codexPath, "model = \"x\"\n\n\n"},
		"TOML with other servers":   {codexPath, "[mcp_servers.mine]\ncommand = \"x\"\nargs = [\n  \"[mcp_servers.docs]\",\n]\n\n[mcp_servers.mine.env]\nKEY = \"value\"\n"},
		"TOML with an empty group":  {codexPath, "[mcp_servers]\n\n[tui]\ntheme = \"x\"\n"},
		"TOML with a long string":   {codexPath, "text = \"\"\"\n[mcp_servers.docs]\ncommand = \"no\"\n\"\"\"\n"},
		"TOML with CRLF":            {codexPath, "model = \"x\"\r\n[a]\r\nb = 1\r\n"},
		"TOML with a comment below": {codexPath, "[a]\nb = 1\n# the end\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := mustParse(t, tc.path, tc.text)
			var places []place
			if _, there := c.tree[jsonGroup]; !there && groupOf(tc.path) == jsonGroup {
				places = append(places, place{kind: placeGroup, path: tc.path})
			}
			for _, id := range []string{"browser", "docs", "forge"} {
				places = append(places, place{kind: placeServer, path: tc.path, id: id})
			}
			steps := []config{c}
			for _, p := range places {
				want := valueThere
				if p.kind == placeServer {
					want = wanted(t, cat, p.id)
				}
				steps = append(steps, put(t, cat, steps[len(steps)-1], p, want))
			}
			now := steps[len(steps)-1]
			for i := len(places) - 1; i >= 0; i-- {
				now = put(t, cat, now, places[i], valueNone)
				if string(now.data) != string(steps[i].data) {
					t.Fatalf("without %s again:\n%q\nwant\n%q", places[i].key(), now.data, steps[i].data)
				}
			}
			if string(now.data) != tc.text {
				t.Fatalf("at the end:\n%q\nwant\n%q", now.data, tc.text)
			}
		})
	}
}

// The text is what each program documents for its file.
func TestEntriesAsEachProgramReadsThem(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	for path, want := range map[string]string{
		claudePath: "{\n  \"mcpServers\": {\n    \"docs\": {\n      \"command\": \"npx\",\n      \"args\": [\n        \"-y\",\n        \"@example/docs@2.0.0\"\n      ]\n    },\n" +
			"    \"forge\": {\n      \"type\": \"http\",\n      \"url\": \"https://forge.example.com/mcp/\"\n    }\n  }\n}\n",
		agyPath: "{\n  \"mcpServers\": {\n    \"docs\": {\n      \"command\": \"npx\",\n      \"args\": [\n        \"-y\",\n        \"@example/docs@2.0.0\"\n      ]\n    },\n" +
			"    \"forge\": {\n      \"serverUrl\": \"https://forge.example.com/mcp/\"\n    }\n  }\n}\n",
		codexPath: "[mcp_servers.docs]\ncommand = \"npx\"\nargs = [\"-y\", \"@example/docs@2.0.0\"]\n\n[mcp_servers.forge]\nurl = \"https://forge.example.com/mcp/\"\n",
	} {
		c := mustParse(t, path, string(emptyFile(path)))
		if groupOf(path) == jsonGroup {
			c = put(t, cat, c, place{kind: placeGroup, path: path}, valueThere)
		}
		for _, id := range []string{"docs", "forge"} {
			c = put(t, cat, c, place{kind: placeServer, path: path, id: id}, wanted(t, cat, id))
		}
		if string(c.data) != want {
			t.Errorf("%s:\n%s\nwant\n%s", path, c.data, want)
		}
	}
}

// What a person or a program added to a server of the kit stays when the kit raises
// the version, and goes with the server.
func TestAnotherVersionKeepsTheChoicesOfAPerson(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	server, _ := cat.Lookup("docs")
	old := server.entryAt("1.0.0").value()
	for path, tc := range map[string]struct{ text, want, without string }{
		claudePath: {
			`{"mcpServers":{"docs":{"type":"stdio","command":"npx","args":["-y","@example/docs@1.0.0"],"env":{},"timeout":5},"mine":{}}}`,
			`{"mcpServers":{"docs":{"command":"npx","args":["-y","@example/docs@2.0.0"],"env":{},"timeout":5},"mine":{}}}`,
			`{"mcpServers":{"mine":{}}}`,
		},
		codexPath: {
			"[mcp_servers.docs]\nenabled = false # not now\nargs = [\n  \"-y\",\n  \"@example/docs@1.0.0\",\n]\ncommand = \"npx\"\n\n[mcp_servers.docs.tools.read]\napproval_mode = \"approve\"\n\n[z]\na = 1\n",
			"[mcp_servers.docs]\ncommand = \"npx\"\nargs = [\"-y\", \"@example/docs@2.0.0\"]\nenabled = false # not now\n\n[mcp_servers.docs.tools.read]\napproval_mode = \"approve\"\n\n[z]\na = 1\n",
			"\n[z]\na = 1\n",
		},
	} {
		c := mustParse(t, path, tc.text)
		p := place{kind: placeServer, path: path, id: "docs"}
		if got := c.value(p, cat); got != old {
			t.Fatalf("%s: the earlier entry = %q", path, got)
		}
		c = put(t, cat, c, p, server.entry().value())
		if string(c.data) != tc.want {
			t.Errorf("%s:\n%s\nwant\n%s", path, c.data, tc.want)
		}
		if c = put(t, cat, c, p, valueNone); string(c.data) != tc.without {
			t.Errorf("%s without the server:\n%q\nwant\n%q", path, c.data, tc.without)
		}
	}
}

// An entry that is not from the kit gets a value without its content.
func TestAnEntryOfAPersonIsOnlyADigest(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	for path, texts := range map[string][]string{
		claudePath: {
			`{"mcpServers":{"docs":{"command":"npx","args":["-y","@example/docs@9.0.0"]}}}`,
			`{"mcpServers":{"docs":{"command":"npx","args":["-y","@example/docs@2.0.0"],"env":{"KEY":"TOKEN"}}}}`,
			`{"mcpServers":{"docs":{"type":"http","url":"https://forge.example.com/TOKEN"}}}`,
			`{"mcpServers":{"docs":"TOKEN"}}`, `{"mcpServers":{"docs":null}}`,
			`{"mcpServers":{"docs":{"command":"npx","args":["-y",7]}}}`,
		},
		codexPath: {
			"[mcp_servers.docs]\nurl = \"https://forge.example.com/TOKEN\"\n",
			"[mcp_servers.docs]\ncommand = \"npx\"\nargs = [\"-y\", \"@example/docs@2.0.0\"]\nenv = { KEY = \"TOKEN\" }\n",
			"mcp_servers = { docs = { command = \"TOKEN\" } }\n",
		},
	} {
		for _, text := range texts {
			c := mustParse(t, path, text)
			p := place{kind: placeServer, path: path, id: "docs"}
			if got := c.value(p, cat); !isOther(got) || strings.Contains(got, "TOKEN") {
				t.Errorf("%s: the value is %q", text, got)
			}
		}
	}
}

// Each program has its own names for the settings of a server. An entry with those of
// another program is not in place, because this program does not load it.
func TestEachProgramHasItsOwnKeys(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	const (
		grokPath = "/lab/.grok/config.toml"
		address  = `"https://forge.example.com/mcp/"`
		run      = `"command":"npx","args":["-y","@example/docs@2.0.0"]`
		runTOML  = "[mcp_servers.docs]\ncommand = \"npx\"\nargs = [\"-y\", \"@example/docs@2.0.0\"]\n"
		urlTOML  = "[mcp_servers.forge]\nurl = " + address + "\n"
	)
	inJSON := func(id, settings string) string { return `{"mcpServers":{"` + id + `":{` + settings + `}}}` }
	for path, texts := range map[string]struct{ ours, others []string }{
		claudePath: {
			[]string{
				inJSON("forge", `"type":"http","url":`+address), inJSON("forge", `"type":"streamable-http","url":`+address+`,"timeout":5`),
				inJSON("docs", run), inJSON("docs", `"type":"stdio","env":{},"timeout":5,`+run),
			},
			[]string{
				inJSON("forge", `"type":"http","serverUrl":`+address), inJSON("forge", `"type":"http","url":`+address+`,"serverUrl":`+address),
				inJSON("forge", `"type":"http","url":`+address+`,"serverUrl":"https://own.example.com"`),
				inJSON("forge", `"url":`+address), // Claude Code skips it without the type
				inJSON("forge", `"type":"stdio","url":`+address), inJSON("forge", `"type":"http","args":[],"url":`+address),
				inJSON("forge", `"type":"http","env":{},"url":`+address), inJSON("forge", `"type":"http","headers":{},"url":`+address),
				inJSON("docs", `"type":"http",`+run), inJSON("docs", `"url":"",`+run), inJSON("docs", `"disabled":true,`+run),
			},
		},
		agyPath: {
			[]string{inJSON("forge", `"serverUrl":`+address), inJSON("forge", `"disabled":true,"serverUrl":`+address), inJSON("docs", run)},
			[]string{
				inJSON("forge", `"url":`+address), inJSON("forge", `"serverUrl":`+address+`,"url":`+address),
				inJSON("forge", `"serverUrl":`+address+`,"url":"https://own.example.com"`), inJSON("forge", `"type":"http","serverUrl":`+address),
				inJSON("docs", `"type":"stdio",`+run), inJSON("docs", `"timeout":5,`+run), inJSON("docs", `"disabled":"no",`+run),
			},
		},
		codexPath: {
			[]string{urlTOML, urlTOML + "enabled = false\n", runTOML, runTOML + "env = {}\n[mcp_servers.docs.tools.read]\napproval_mode = \"approve\"\n"},
			[]string{
				"[mcp_servers.forge]\nserverUrl = " + address + "\n", urlTOML + "serverUrl = " + address + "\n", urlTOML + "serverUrl = \"https://own.example.com\"\n",
				urlTOML + "type = \"http\"\n", urlTOML + "args = []\n", urlTOML + "http_headers = {}\n", runTOML + "type = \"stdio\"\n", runTOML + "disabled = true\n",
				runTOML + "enabled = \"no\"\n",
			},
		},
		grokPath: {
			[]string{urlTOML, runTOML + "startup_timeout_sec = 30\ntool_timeout_sec = 60\n"},
			[]string{
				"[mcp_servers.forge]\nserverUrl = " + address + "\n", urlTOML + "serverUrl = \"https://own.example.com\"\n", urlTOML + "headers = {}\n",
				runTOML + "enabled_tools = [\"read\"]\n", runTOML + "disabled = true\n",
			},
		},
	} {
		for ours, list := range map[bool][]string{true: texts.ours, false: texts.others} {
			for _, text := range list {
				c := mustParse(t, path, text)
				id := "docs"
				if _, there := c.server(id); !there {
					id = "forge"
				}
				p := place{kind: placeServer, path: path, id: id}
				first := c.value(p, cat)
				if ours != (first == wanted(t, cat, id)) || ours == isOther(first) {
					t.Errorf("%s: %s\nhas the value %q; as the kit writes it: %v, want %v", path, text, first, !isOther(first), ours)
				}
				for range 50 { // the settings come in another order each time
					if again := c.value(p, cat); again != first {
						t.Errorf("%s: %s\nhas the value %q and then %q", path, text, first, again)
						break
					}
				}
			}
		}
	}
}

// A file that wskit cannot read, or whose form it does not know, stays as it is, and
// no message repeats what is in it.
func TestDamagedFiles(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	for path, texts := range map[string][]string{
		claudePath: {
			"", " \n", "null", "[]", `{"a":"TOKEN"`, `{"a":"TOKEN"} x`, `{"a":TOKEN}`, `{"a":1,"a":"TOKEN"}`, `{"TOKEN"}`,
			`{"mcpServers":{"docs":{},"docs":{"k":"TOKEN"}}}`, `{"mcpServers":{"docs":{"k":1,"k":"TOKEN"}}}`, "{\"a\": \"TOKEN\n\"}",
		},
		codexPath: {"a = TOKEN", "a = \"TOKEN", "a = 1\na = \"TOKEN\"\n", "[a\nTOKEN = 1"},
	} {
		for _, text := range texts {
			_, err := parseConfig(path, []byte(text))
			if !errors.Is(err, ErrBroken) || strings.Contains(err.Error(), "TOKEN") {
				t.Errorf("%q: %v, want ErrBroken without the content", text, err)
			}
		}
	}
	for path, text := range map[string]string{
		claudePath: `{"a":1}`, // the group must be made first
		codexPath:  "mcp_servers = { mine = { command = \"x\" } }\n",
	} {
		c := mustParse(t, path, text)
		if _, err := c.edit(place{kind: placeServer, path: path, id: "docs"}, wanted(t, cat, "docs"), cat); !errors.Is(err, ErrForm) {
			t.Errorf("%s: %v, want ErrForm", text, err)
		}
	}
}

func TestSwitchOfTheConnectors(t *testing.T) {
	t.Parallel()
	cat := testCatalog(t)
	p := place{kind: placeConnectors, path: flagPath}
	c := mustParse(t, flagPath, "{\n  \"model\": \"x\"\n}\n")
	c = put(t, cat, c, p, valueOn)
	if want := "{\n  \"model\": \"x\",\n  \"disableClaudeAiConnectors\": true\n}\n"; string(c.data) != want {
		t.Fatalf("the settings are %q, want %q", c.data, want)
	}
	if c = put(t, cat, c, p, valueNone); string(c.data) != "{\n  \"model\": \"x\"\n}\n" {
		t.Fatalf("the settings afterwards are %q", c.data)
	}
	if got := mustParse(t, flagPath, `{"disableClaudeAiConnectors": false}`).value(p, cat); !isOther(got) {
		t.Fatalf("false is %q, want something of a person", got)
	}
}

func TestPlacesAndKeys(t *testing.T) {
	t.Parallel()
	for _, p := range []place{
		{kind: placeFolder, path: "/lab/a#b/.gemini/config"}, {kind: placeFile, path: "/lab/a#b/.claude.json"},
		{kind: placeGroup, path: claudePath}, {kind: placeServer, path: claudePath, id: "docs"}, {kind: placeServer, path: codexPath, id: "a_b-c"},
		{kind: placeConnectors, path: flagPath},
	} {
		if got, err := parsePlace(p.key()); err != nil || got != p {
			t.Errorf("%s reads back as %+v, %v", p.key(), got, err)
		}
	}
	for _, key := range []string{"", "/", "relative.json", "/a/../b.json", claudePath + "#other", codexPath + "#mcpServers", claudePath + "#mcpServers.UP", claudePath + "#mcp_servers.docs"} {
		if p, err := parsePlace(contractKey(key)); err == nil {
			t.Errorf("%q is read as %+v", key, p)
		}
	}
}

// Whatever a file holds, an edit changes one server and nothing else, or it is
// refused.
func FuzzEdit(f *testing.F) {
	for _, text := range []string{
		"{}", `{"mcpServers":{"docs":{"command":"npx"}},"b":1}`, "{\n  \"mcpServers\": {\n  }\n}", `{"mcpServers":{"docs":{},"x":{}}}`,
	} {
		f.Add(text, false)
	}
	for _, text := range []string{
		"", "a=1", "[mcp_servers]\ndocs={}\n", "[mcp_servers.docs]\nurl=\"x\"\n[mcp_servers.docs.tools.a]\n#c\n[z]\n", "[[a]]\nb='''\n[mcp_servers.docs]'''\n",
	} {
		f.Add(text, true)
	}
	cat := testCatalog(f)
	f.Fuzz(func(t *testing.T, text string, isTOML bool) {
		path := claudePath
		if isTOML {
			path = codexPath
		}
		c, err := parseConfig(path, []byte(text))
		if err != nil {
			return
		}
		p := place{kind: placeServer, path: path, id: "docs"}
		for _, want := range []string{wanted(t, cat, "docs"), valueNone} {
			out, err := c.edit(p, want, cat)
			if err != nil {
				continue
			}
			next, err := parseConfig(path, out)
			if err != nil {
				t.Fatalf("the edit of %q gives %q, which cannot be read: %v", text, out, err)
			}
			if next.value(p, cat) != want {
				t.Fatalf("the edit of %q gives %q, without the value %q", text, out, want)
			}
			for name, v := range c.tree {
				if name != groupOf(path) && !reflect.DeepEqual(next.tree[name], v) && !strings.Contains(text, "nan") {
					t.Fatalf("the edit of %q changed %q: %q", text, name, out)
				}
			}
		}
	})
}

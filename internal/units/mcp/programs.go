package mcp

import "path/filepath"

// program is one agent program and its files, below the home folder.
type program struct {
	name string
	// folder is there when the program is set up for the account.
	folder string
	// file holds the servers.
	file string
	// ownFolder is the folder of file when that is another one than folder.
	ownFolder string
	// connectors is the file with the switch of the claude.ai connectors.
	connectors string
	// homeEnv is the variable with which a session uses another folder.
	homeEnv string
	// signIn says how a person signs in to a server. NAME stands for the server.
	signIn string
}

func programs() []program {
	return []program{
		{
			name: "Claude Code", folder: ".claude", file: ".claude.json", connectors: filepath.Join(".claude", "settings.json"),
			homeEnv: "CLAUDE_CONFIG_DIR", signIn: "`claude mcp login NAME`, or with --no-browser over SSH",
		},
		{
			name: "Codex", folder: ".codex", file: filepath.Join(".codex", "config.toml"),
			homeEnv: "CODEX_HOME", signIn: "`codex mcp login NAME`, or with --no-browser over SSH",
		},
		{
			name: "Grok", folder: grokFolder, file: filepath.Join(grokFolder, "config.toml"),
			homeEnv: "GROK_HOME", signIn: "start `grok`, open /mcps, select NAME and press i",
		},
		{
			name: "agy", folder: filepath.Join(".gemini", "antigravity-cli"), file: filepath.Join(".gemini", "config", agyFile),
			ownFolder: filepath.Join(".gemini", "config"), signIn: "start `agy`, open /mcp, select NAME and choose Authenticate",
		},
	}
}

# Agent settings

[Documentation home](README.md) · [Development tooling](05-tooling.md) · [Agent and provider identities](06-agent-and-source-control-identities.md)

The `agent-settings` unit (`internal/units/agentsettings/`) configures user-scope agent CLI settings across every config home the kit manages, checks for drift and conflicting parent instructions, and provides guided hand-overs for manual trust steps.

## Defaults and rationale

Best-practice defaults live in `registry/presets.toml` under `[defaults.agent_settings]`, and their primary references live in `registry/sources.toml`.

| Setting | Default | Opt-out | Reason |
|---|---|---|---|
| `agent_settings.claude_instructions_route` | `"claude-md-and-agents-md"` | `"off"` | Loads workspace `AGENTS.md` natively in every project and worktree without triggering Claude Code's external-imports approval prompt. Project settings ignore this option, so the kit writes it at user scope only. |
| `agent_settings.claude_remove_parent_agents_import` | `true` | `false` | Removes standalone `@AGENTS.md` import lines from managed parent `CLAUDE.md` files in configured code and workspace roots so child worktrees do not prompt for external imports. |

Every default is shown in `plan` with its reason. Setting an explicit opt-out records the key in `non_defaults`.

## How Claude instructions routing works

In Git worktrees inside a workspace, a parent `CLAUDE.md` that imports `@AGENTS.md` triggers Claude Code's "external imports" approval prompt, and no setting suppresses that prompt. Setting `pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles` to `"claude-md-and-agents-md"` at **user scope** lets Claude Code load both `CLAUDE.md` and the workspace `AGENTS.md` without `@AGENTS.md` imports and without any prompt.

- **User scope only.** Claude Code ignores `instructionFiles` in project-level `.claude/settings.json` and `.claude/settings.local.json`. The kit never writes this option at project scope and refuses any project-scope path passed to it.
- **Every Claude config home.** The unit discovers `~/.claude/settings.json` and `settings.json` inside every agent-manager per-profile Claude home (the `home` subfolder under `~/.config/orca/claude-profiles/<profile>` on Linux, or under `~/Library/Application Support/orca/claude-profiles/<profile>` on macOS), plus any explicit user-scope home configured for the account.
- **Merge and exact revert.** Existing settings files keep every other key intact. Before mutating any file, the transaction backs it up. Reverting restores modified files byte-for-byte and removes files that apply created.

### Parent `CLAUDE.md` files: managed versus person-owned

For each configured code root or workspace root (such as `/srv/work`):

- **Managed `CLAUDE.md`:** If `<root>/CLAUDE.md` contains a standalone `@AGENTS.md` or `@./AGENTS.md` import line outside fenced code blocks, the unit previews the removal of that exact line, backs the file up, removes only that line on apply while leaving every other line unchanged, and restores the file byte-for-byte on revert. Child repository `CLAUDE.md` files inside the code root are never modified.
- **Person-owned `CLAUDE.md`:** Mark a root `CLAUDE.md` as yours either by listing its path in `agent_settings.person_owned_claude_md` or by adding `<!-- wskit:owner=person -->` (or `<!-- wskit:person-owned -->`) to the file. The kit never declares a person-owned `CLAUDE.md` in `OwnedPaths` and never edits it. Instead, `plan` and `apply` issue a guided step naming the exact line to remove, and the doctor continues reporting the file until the import line is removed.

## Guided step 1: Claude instructions route

Follow this procedure when setting or checking the Claude instructions route manually, or when the setup hand-over directs you to remove `@AGENTS.md` from a person-owned parent `CLAUDE.md`.

**Exact value:**

```json
{
  "pluginConfigs": {
    "cc-plugin-agents-md@builtin": {
      "options": {
        "instructionFiles": "claude-md-and-agents-md"
      }
    }
  }
}
```

### Linux

1. Open `~/.claude/settings.json` in the target account. Do not edit any project-level `.claude/settings.json` or `.claude/settings.local.json`.
2. Merge `"instructionFiles": "claude-md-and-agents-md"` under `pluginConfigs` -> `cc-plugin-agents-md@builtin` -> `options`, preserving all existing keys.
3. Repeat step 2 for `settings.json` inside each agent-manager Claude profile home under `~/.config/orca/claude-profiles/<profile>` (its `home` subfolder).
4. Inspect `<root>/CLAUDE.md` in each configured code root and workspace root (for example `/srv/work/CLAUDE.md`). Back up the file, then remove any standalone `@AGENTS.md` or `@./AGENTS.md` import line outside fenced code blocks, leaving every other line unchanged.
5. **Verify:** Run `wskit doctor` and confirm no Claude config home or parent `CLAUDE.md` finding remains. Then start a new Claude Code session in a child repository or Git worktree under the workspace root and confirm the workspace `AGENTS.md` is in context with no external-imports approval prompt.
6. **Undo:** Run `wskit agent-settings revert` to restore every backed-up `settings.json` and managed `CLAUDE.md` file byte-for-byte. If you edited files manually, remove the `instructionFiles` key from each user-scope `settings.json` and restore any removed `@AGENTS.md` line from your backup.

Sanitised screenshot slot (delivered by TSK-049):

- `docs/images/manual-steps/claude-instructions-route-linux.png`: Claude Code user-scope `settings.json` on Linux showing `pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles` set to `claude-md-and-agents-md` and a worktree session loading workspace `AGENTS.md` without an external-imports prompt.

### macOS

1. Open `~/.claude/settings.json` in the target account. Do not edit any project-level `.claude/settings.json` or `.claude/settings.local.json`.
2. Merge `"instructionFiles": "claude-md-and-agents-md"` under `pluginConfigs` -> `cc-plugin-agents-md@builtin` -> `options`, preserving all existing keys.
3. Repeat step 2 for `settings.json` inside each agent-manager Claude profile home under `~/Library/Application Support/orca/claude-profiles/<profile>` (its `home` subfolder).
4. Inspect `<root>/CLAUDE.md` in each configured code root and workspace root. Back up the file, then remove any standalone `@AGENTS.md` or `@./AGENTS.md` import line outside fenced code blocks, leaving every other line unchanged.
5. **Verify:** Run `wskit doctor` and confirm no Claude config home or parent `CLAUDE.md` finding remains. Then start a new Claude Code session in a child repository or Git worktree under the workspace root and confirm the workspace `AGENTS.md` is in context with no external-imports approval prompt.
6. **Undo:** Run `wskit agent-settings revert` to restore every backed-up `settings.json` and managed `CLAUDE.md` file byte-for-byte. If you edited files manually, remove the `instructionFiles` key from each user-scope `settings.json` and restore any removed `@AGENTS.md` line from your backup.

Sanitised screenshot slot (delivered by TSK-049):

- `docs/images/manual-steps/claude-instructions-route-macos.png`: Claude Code user-scope `settings.json` on macOS showing `pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles` set to `claude-md-and-agents-md` and a worktree session loading workspace `AGENTS.md` without an external-imports prompt.

## Guided step 2: Codex folder-trust prompt

Codex CLI prompts for folder trust the first time it opens a repository in a config home. Trust only repositories that belong to your owner allowlist so third-party clones stay untrusted. Upkeep runs at triggers (initial setup, after cloning an owned repository, or when Codex prompts), never on a timer.

**Exact value** in each Codex `config.toml`:

```toml
[projects."<owned-repo-path>"]
trust_level = "trusted"
```

### Linux

1. Confirm the repository is on your owner allowlist. Never trust third-party or untrusted clones.
2. Start Codex CLI in the owned repository and accept the folder-trust prompt (option 1: trust this directory).
3. Confirm or add `[projects."<owned-repo-path>"]` with `trust_level = "trusted"` in `~/.codex/config.toml` and in each per-account Codex home under `~/.config/orca/codex-accounts/<account>/config.toml`. Leave the agent manager's own Codex runtime home unchanged.
4. Repeat after cloning a new owned repository.
5. **Verify:** Start a new Codex CLI session inside the owned child repository or worktree and confirm the workspace `AGENTS.md` loads with no folder-trust prompt. Confirm third-party clones do not appear as `trusted` in `config.toml`.
6. **Undo:** Open `~/.codex/config.toml` and each per-account `config.toml`, then delete the `[projects."<owned-repo-path>"]` section or its `trust_level = "trusted"` line so Codex prompts again on the next launch.

Sanitised screenshot slot (delivered by TSK-049):

- `docs/images/manual-steps/codex-folder-trust-linux.png`: Codex CLI folder-trust prompt on Linux showing an owned workspace repository trusted with `trust_level = "trusted"`.

### macOS

1. Confirm the repository is on your owner allowlist. Never trust third-party or untrusted clones.
2. Start Codex CLI in the owned repository and accept the folder-trust prompt (option 1: trust this directory).
3. Confirm or add `[projects."<owned-repo-path>"]` with `trust_level = "trusted"` in `~/.codex/config.toml` and in each per-account Codex home under `~/Library/Application Support/orca/codex-accounts/<account>/config.toml`. Leave the agent manager's own Codex runtime home unchanged.
4. Repeat after cloning a new owned repository.
5. **Verify:** Start a new Codex CLI session inside the owned child repository or worktree and confirm the workspace `AGENTS.md` loads with no folder-trust prompt. Confirm third-party clones do not appear as `trusted` in `config.toml`.
6. **Undo:** Open `~/.codex/config.toml` and each per-account `config.toml`, then delete the `[projects."<owned-repo-path>"]` section or its `trust_level = "trusted"` line so Codex prompts again on the next launch.

Sanitised screenshot slot (delivered by TSK-049):

- `docs/images/manual-steps/codex-folder-trust-macos.png`: Codex CLI folder-trust prompt on macOS showing an owned workspace repository trusted with `trust_level = "trusted"`.

## Setup hand-over blocks

When a step requires a person (a manual trust prompt or a person-owned parent `CLAUDE.md`), `wskit` emits a structured `contract.Handover` and prints the matching hand-over block:

```text
HAND-OVER
  Machine:  the target workstation
  Account:  the agent account
  Step:     Set Claude Code user-scope instructions route in every Claude config home
  Command:  Set pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles = "claude-md-and-agents-md" in ~/.claude/settings.json and settings.json inside each profile home under ~/.config/orca/claude-profiles/<profile>
  Why:      reads workspace AGENTS.md in every project and worktree without triggering Claude Code's external-imports approval prompt; project settings ignore this option so it is set at user scope in every Claude config home
  Value:    pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles = "claude-md-and-agents-md"
  Verify:   wskit doctor
  Undo:     Run `wskit agent-settings revert` to restore every backed-up settings.json file, or remove the instructionFiles entry from each user-scope settings.json file.
```

```text
HAND-OVER
  Machine:  the target workstation
  Account:  the agent account
  Step:     Trust owned workspace repositories in Codex CLI
  Command:  Accept the Codex folder-trust prompt for owned repositories ([projects."<owned-repo-path>"] trust_level = "trusted") in ~/.codex/config.toml and each account home under ~/.config/orca/codex-accounts/<account>/config.toml (leave Orca's own Codex runtime home unchanged)
  Why:      Allows Codex CLI to load workspace instructions and run without repeated folder-trust prompts in owned repositories while keeping third-party clones untrusted.
  Value:    [projects."<owned-repo-path>"] trust_level = "trusted"
  Verify:   wskit doctor
  Undo:     Remove the `[projects."<repo-path>"]` trust_level entry from each Codex config.toml file so Codex prompts again on the next launch.
```

## Doctor checks

The read-only doctor check (`agentsettings.CheckDoctor`) inspects every Claude config home and every configured code or workspace root without modifying any file.

| Finding code | Severity | Condition | Fix reported |
|---|---|---|---|
| `missing-claude-instructions-route` | fail | A Claude config home lacks `settings.json` or does not set `pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles`. | Run `wskit agent-settings apply` or set the option at user scope in that `settings.json`. |
| `wrong-claude-instructions-route` | fail | A Claude config home sets `instructionFiles` to a value other than `claude-md-and-agents-md`. | Run `wskit agent-settings apply` or update the option at user scope. |
| `invalid-claude-settings` | fail | A user-scope `settings.json` is not valid JSON or has a non-object along `pluginConfigs`. | Repair the JSON structure, then rerun `wskit agent-settings apply`. |
| `parent-claude-md-agents-import` | fail | A parent `CLAUDE.md` in a configured code or workspace root imports `@AGENTS.md` or `@./AGENTS.md` outside fenced code blocks. | For managed files, run `wskit agent-settings apply`. For person-owned files, follow the guided step to remove the reported line and rerun `wskit doctor`. |
| `project-scope-instruction-files-ignored` | warn | A project-scope `.claude/settings.json` or `.claude/settings.local.json` sets `instructionFiles`, which Claude Code ignores at project scope. | Remove `instructionFiles` from the project-scope file and keep it at user scope. |
| `symlink-target-refused` | fail | A target `settings.json` or parent `CLAUDE.md` is a symbolic link. | Replace the symlink with a regular file where appropriate before applying. |

## Primary sources

These references are tracked in `registry/sources.toml` (last verified 2026-11-24):

- [Claude Code settings](https://docs.anthropic.com/en/docs/claude-code/settings)
- [Claude Code memory and CLAUDE.md imports](https://docs.anthropic.com/en/docs/claude-code/memory)
- [OpenAI Codex CLI](https://developers.openai.com/codex/cli)

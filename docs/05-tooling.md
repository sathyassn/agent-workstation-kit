# Development tooling

[Previous: accounts](04-accounts-and-access.md) · [Documentation home](README.md) · [Next: provider identities](06-agent-and-source-control-identities.md)

## Baseline

- Git, Git LFS, GitHub CLI (`gh`), and GitLab CLI (`glab`).
- Zsh with a lightweight plugin manager, completion, autosuggestions, and syntax highlighting.
- Ghostty, Herdr, and tmux. `agentctl` uses tmux as its portable persistence layer; Herdr remains available as a user-facing terminal workspace.
- VS Code. Zed is optional rather than baseline.
- ChatGPT desktop app is optional on supported Ubuntu releases; Codex CLI is the
  dependable Linux baseline. The Linux desktop app remains preview software and
  does not currently provide Computer Use, so Playwright/browser harnesses remain
  the Linux UI-automation path.
- A version manager, initially `mise`, with per-project versions committed where appropriate.
- Node.js, npm, pnpm, Bun, Python, and project-specific runtimes through the version manager.
- Ubuntu's snap-packaged Chromium plus Xvfb on Linux; Google Chrome on macOS.
  Each project pins Playwright and installs its matching browser build.
- Rootless Podman with Docker CLI/Compose compatibility on Linux; Colima's Docker-compatible runtime on macOS, with Docker Desktop as fallback.

`config/mise.toml` names an exact version for each of its tools, so two machines
get the same programs. The optional `gws` has no fixed version yet. The
seven-day release-age setting does not hold back a version that is named
exactly; depending on the mise version, it can still apply to the npm packages
that a tool needs. mise writes what it installed into `mise.lock`. The installer
copies reviewed `config/mise.toml` into a previously empty global configuration
and stops on conflicts, also when `config.toml` is a link. mise then sees no other
settings, and the installed versions are compared with the list. After the pilot, create/commit a `mise.lock` for the
Linux and macOS architectures in use.
The lockfile improves reproducibility and integrity where each backend provides
checksums; it does not make every npm dependency cryptographically equivalent.

On managed work nodes, disable supported background self-updaters for agent
CLIs and update them through the staged maintenance process. Personal nodes may
choose automatic updates, but should still retain a known-good rollback path.

## Optional catalogue

Optional tools are selected during the setup interview and installed only after confirmation. `gws` is never installed automatically. If selected, require a reviewed Google Cloud project, explicit OAuth scopes, credential storage in the chosen secrets manager, and dry-run/field-limited usage guidance for agents.

Install Codex, Claude Code, and Grok Build only from each vendor's current
documented distribution. Do not assume a package name or pipe an unreviewed
moving installer into a work shell. Herdr `0.8.2` is pinned through its official
mise registry entry; older mise releases must be updated rather than silently
falling back to an unpinned installer. Authentication remains a separate gate.

The [day-zero Linux guide](runbooks/day-zero-linux.md) documents one explicit
exception: an official standalone Codex installer establishes the temporary
bootstrap agent before mise exists. It uses a private temporary directory,
records the reviewed file digest and never pipes the download into a shell. The
final `agent-NN` tooling still uses the reviewed mise path.

## Authentication

Package installation and authentication are different phases. Scripts install binaries. Humans or approved workload-identity procedures authenticate them. Validation prints authentication status without printing credentials.

# Agentic Context Registry [![CI](https://github.com/jbaruch/agentic-context-registry/actions/workflows/checks.yml/badge.svg)](https://github.com/jbaruch/agentic-context-registry/actions/workflows/checks.yml)

ACR is a package manager for AI coding agent instructions. It consumes packages from GitHub and Agent Skills bundled in public npm packages. Realizing a package writes files in your agents' native formats and leaves your own files alone. The command is `acr`.

**Beta.** Everything below works today on macOS and Linux. No breaking changes are planned before 1.0. See the [compatibility contract](docs/compatibility.md) for what 1.0 will promise.

## Install

```shell
brew install jbaruch/agentic-context-registry/acr
```

On native Windows x64, try the experimental [Scoop or verified ZIP installation](docs/install.md#windows-installation) and [report how it went on #14](https://github.com/jbaruch/agentic-context-registry/issues/14): we need real Windows sessions to make it supported.
See [Installing acr](docs/install.md) for verified direct downloads and `go install`.

See [llms.txt](https://context.supply/llms.txt) for agent setup commands and docs. On macOS or Linux, run `acr skill setup` to install the bundled skill for detected agents. On Windows, use `acr skill show`.

## Try it

One command, in any project directory. On success it writes the agent files as well as `agents.yaml` and the lock:

```text non-executable
acr install OWNER/REPO
```

`OWNER/REPO` is shorthand for `github:OWNER/REPO`, the canonical spelling ACR stores in `agents.yaml` and `.agents/registry.lock`. Both are accepted on the command line.

The first `acr install SOURCE` in a project with no `agents.yaml` detects your agents: first from the project's files, then from what is installed on this machine. On a terminal it asks you to confirm that choice, along with a session-start freshness policy. Without a terminal, or with `--non-interactive`, it asks nothing. `--agent` overrides the detected choice. The selection rules are in [Setup policy](docs/cli.md#setup-policy). Add `--lock-only` to stop after `agents.yaml` and the lock. [What a real run looks like](#what-a-real-run-looks-like) shows exactly what lands on disk.

Any GitHub repository with an `agent-plugin.yaml` and a Release is a package. The project's own test package, `jbaruch/ffa-acr-dogfood`, is one you can install right now.

For skills distributed through npm, use `acr install npm:scope/package@VERSION`. See [Public npm Agent Skills](docs/dependencies.md#public-npm-agent-skills).

## Supported agents

| Agent (`--agent` name) | Version | Rules | [Skills](docs/adapters.md#skill-layout) | Scripts | Hooks |
| --- | --- | --- | --- | --- | --- |
| `claude-code` | `1.0.7` | Yes | Yes | Yes | Yes |
| `codex` | `1.1.1` | Yes | Yes | Yes | Yes |
| `cursor` | `1.3.0` | Yes | Yes | Yes | Yes |
| `grok` | `1.2.0` | Yes | Yes | No | Six events |
| GitHub Copilot CLI (`copilot`, tested with 1.0.125) | `1.0.0` | Yes | Yes | No | Six events, with Claude Code hook reuse |
| Antigravity (`antigravity`) | `1.1.0` | Root `AGENTS.md` | Yes | Shared from a script-producing adapter | Four events |

**Skills** includes reuse of another selected agent’s tree. Cursor and Grok reuse enabled imports (the default). Run `acr realize` after changing imports. When the borrowed tree is unavailable, ACR writes the native copy unless the shared tree already serves the agent. If it cannot read the setting, it uses the shared tree when enabled or the native tree otherwise and reports `skill_layout`.

The last four columns are the kinds of content a package can carry. Claude Code, Codex, and Cursor take all four. Grok and Copilot do not support package scripts. **Version** tracks changes to the file formats each adapter writes. ACR's CLI has its own release version. See [How ACR writes each agent's files](docs/adapters.md).

Grok supports `SessionStart`, `SessionEnd`, `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, and `Stop` package hooks in trusted Git checkouts on Linux or macOS. Hooks require `/bin/bash` and `python3` ≥ 3.9 on Grok's `PATH`. First-time setup preselects installed Grok and Antigravity alongside the other agents when the package artifacts and project instruction files support the selection. Antigravity reads root `AGENTS.md` up to 24,000 bytes. With all six selected, the [default skill layout](docs/adapters.md#skill-layout) supplies one entry per agent without changing import settings. In a Grok session, the imported copies stand down and Grok runs its own hook. When Copilot reuses Claude Code hooks alongside Cursor, launch Copilot from a shell with `CURSOR_VERSION` unset so those hooks run. See the [Grok adapter details](docs/adapters.md#grok).

### Deferred capabilities

- Native Windows AMD64 project support is experimental and limited to `acr install`, `acr check`, `acr realize`, and `acr uninstall` in the [Codex project subset on local NTFS](docs/realization.md#native-windows-project-subset). See [issue #14](https://github.com/jbaruch/agentic-context-registry/issues/14), the [PowerShell requirements for hooks](docs/adapters.md#native-adapters), and the [portable Windows AMD64 ZIP instructions](docs/install.md#native-windows-amd64). WSL counts as Linux and uses the Linux build.
- Hosted accounts: there are none. Everything lives in your project's `agents.yaml` and `.agents/registry.lock`. Scope is recorded in [issue #13](https://github.com/jbaruch/agentic-context-registry/issues/13).
- MCP server configuration: packages cannot carry it ([issue #4](https://github.com/jbaruch/agentic-context-registry/issues/4)), and ACR never writes an MCP entry. The Tessl migration removes only the Tessl MCP entry it can identify with certainty. Every other entry is left byte for byte ([issue #94](https://github.com/jbaruch/agentic-context-registry/issues/94)).

## CLI

A command reference, not a sequence.

```text non-executable
acr init
acr install OWNER/REPO
acr realize
acr check
acr verify
acr list
acr outdated
acr update
acr freshness run
acr resume OWNER/REPO
acr uninstall OWNER/REPO
acr validate
acr skill show
acr skill setup
acr skill status
acr skill remove
acr lint
acr review
acr review --runner codex
acr eval
acr publish
acr migrate tessl-plugin
acr migrate tessl
acr prepare-exclusion
acr reconcile-exclusion DIGEST
```

Run `acr help COMMAND` or `acr help COMMAND SUBCOMMAND` for options.

Set up and install:

- `acr init` picks the agents to write for and the session-start freshness policy. On a terminal, the first `acr install SOURCE` in a project with no `agents.yaml` asks the same questions.
- `acr install OWNER/REPO` adds a package. Add `@v1.2.3` or `@COMMIT` to pin it. Without a version it follows the latest release.
- Private repositories work too. ACR reads `GH_TOKEN`, then `GITHUB_TOKEN`, then `gh auth token`, then your Git credentials.
- `acr install`, `acr update` and `acr uninstall` write the agent files after they change `agents.yaml` and the lock. `--lock-only` stops before that.
- `acr realize` rebuilds the agent files from the existing lock, for example after a fresh clone, for a subset with `--agent`, or to recover an interrupted run.

Keep it current:

- `acr outdated` reports newer releases and changes nothing.
- `acr update` moves `latest` packages forward. Pins stay put. It prints each package's locked version as `SOURCE OLD -> NEW`, or `unchanged` when nothing moved.
- `acr check` reports whether the files on disk match what `acr realize` would write. Exit `3` means they do not.
- `acr install OWNER/REPO@v1.2.3 --hold` rolls a broken `latest` package back to a known-good version and blocks the release that broke it. `acr resume OWNER/REPO` lifts the block.
- `acr freshness run` is the command the session-start hook calls to check for updates.

Remove:

- `acr uninstall OWNER/REPO` removes the package and everything it wrote. Your own text stays.

Publish your own package:

- `acr validate` checks an `agent-plugin.yaml` and the files it names, offline.
- On macOS or Linux, `acr skill setup` installs ACR’s command guide for detected agents. Add `--project` for a single repository or use `acr skill show` to print the guide, the only skill command on Windows. See [Bundled agent skill](docs/cli.md#bundled-agent-skill).
- `acr lint` checks project skills offline. `acr review` lists detected runners, and `acr review --runner AGENT` scores project skills with your native login. Choose `claude-code`, `codex`, `cursor`, `antigravity`, `grok` or `copilot`. Add a path to check or score just one skill. See [Skill quality](docs/cli.md#skill-quality).
- `acr publish` creates a GitHub Release for a tagged commit so others can install it.

Move off Tessl:

- `acr migrate tessl-plugin` converts a Tessl plugin into an ACR package. `--acr-only` converts supported files deterministically and refuses the rest before any write, listing every file and reason for manual migration with your own agent. Migration does not run agents. See the [producer migration guide](docs/migration-producer.md#manual-migration).
- `acr migrate tessl` moves a project from Tessl to ACR in stages. Tessl keeps working until `--finalize` removes it.

Commands that change files take `--dry-run`, which prints the plan without writing. The exceptions are `acr prepare-exclusion` and `acr reconcile-exclusion DIGEST`. Use the [recovery commands](docs/realization.md#retire-a-linked-worktree-with-a-pending-exclusion-fence) to roll back an interrupted update before removing a linked Git worktree and clear its recovery record afterward. Every command that reads a project takes `--json` and `--project PATH`.

## Session-start freshness

| Policy | What it does | Pros | Cons | `.agents/registry.lock` |
| --- | --- | --- | --- | --- |
| `install` (default) | Reconciles eligible `latest` dependencies and realizes changes | Updates reach agents automatically | Session startup can fetch and apply changes. With an ignored lock, fresh clones resolve `latest` again and share no pin across machines. | Ignored unless [tracked realization](docs/realization.md#tracked-realization) is enabled (`acr init --track` or `acr realize --track`), then commit |
| `outdated` | Reports newer stable releases for `latest` dependencies | Update notices with reviewed pins | Updates require a manual command | Commit |
| `none` | Disables the freshness hook | No session-start freshness work | No automatic update notices | Commit |

ACR writes the [lock rule](docs/dependencies.md#committing-the-lockfile) in `.agents/.gitignore`, so use this snippet only to replace an existing `.agents/` rule in the root `.gitignore`.

```gitignore
.agents/*
!.agents/registry.lock
!.agents/.gitignore
!.agents/vendor/
```

## What a real run looks like

This example starts with a directory holding only `CLAUDE.md` and two lines of your own notes.

The run pins the version, the agents (`--agent`), and the freshness policy (`--freshness`), so the output does not depend on which agents this machine has. Those flags are optional; without them, the first install selects agents as described under [Try it](#try-it).

```text non-executable
$ acr install jbaruch/ffa-acr-dogfood@v0.9.39 --agent claude-code --agent codex --agent cursor --freshness none --non-interactive
Installed github:jbaruch/ffa-acr-dogfood v0.9.39 (pinned).
Dependency state updated in agents.yaml and .agents/registry.lock.
Updated 38 files for claude-code, codex, cursor.
Wrote .agents/.gitignore and .agents/.acr-applied.json.
.claude/ (4 items), .codex/ (5 items), .cursor/ (3 items), AGENTS.md, CLAUDE.md
```

After, trimmed to one line per kind of file:

```text
agents.yaml              your request: which agents, which packages
.agents/registry.lock    what was installed: release tag, commit, content hash
CLAUDE.md                your two lines and a managed @AGENTS.md import
AGENTS.md                one managed rule block for Claude Code, Codex and Cursor
.claude/skills/  .codex/skills/                                the package's skills (Cursor reuses these copies)
.claude/hooks/   .codex/hooks/   .cursor/hooks/               the package's hooks
.claude/settings.json  .codex/config.toml  .cursor/hooks.json   hook wiring, merged into any settings you already have
```

Every file ACR generates has a name starting `acr__OWNER__REPO__`, so you can always tell what it wrote. Shared files such as `CLAUDE.md` get a marked block instead, and nothing outside the block is touched.

Undo is one command:

```text non-executable
$ acr uninstall jbaruch/ffa-acr-dogfood
Removed github:jbaruch/ffa-acr-dogfood@v0.9.39 for claude-code, codex, cursor.
Removed from: .claude/ (4 items), .codex/ (5 items), .cursor/ (3 items),
AGENTS.md, CLAUDE.md
```

`CLAUDE.md` is back to your two lines, byte for byte.

## What ACR will and will not touch

- ACR writes files it generated, its own marked blocks and entries inside shared files, and its two state files. Nothing else. The per-command list is in [What each command may change, and how to undo it](docs/safety.md).
- Text you wrote around an ACR block in `CLAUDE.md` or `AGENTS.md` survives every install, update, and uninstall. Worked examples are in [Shared instruction files](docs/shared-files.md).
- Generated files are hidden from Git locally through `.git/info/exclude`. Shared files such as `CLAUDE.md` are yours to commit.
- Every change is journaled. If a run is interrupted, the next command that writes rolls the half-applied files back before doing anything else.
- `.agents/registry.lock` records each package's release tag, commit, and content hash. `acr realize` downloads that exact commit and re-checks the package name, version, and content hash before writing.

## Where the files go

- Claude Code: rules go into a block ACR manages in `CLAUDE.md`. Skills, scripts, and hooks go under `.claude/`, and hooks are registered in `.claude/settings.json`.
- Codex: rules go into a block ACR manages in `AGENTS.md`. Skills, scripts, and hooks go under `.codex/`, and hooks are registered in `.codex/config.toml`.
- Cursor: Cursor loads native `.cursor/rules/*.mdc` files, or reuses a package rule block another selected agent needs in root `AGENTS.md`. Skills, scripts, and hooks go under `.cursor/`, and hooks are registered in `.cursor/hooks.json`.
- Package skills go into the trees each agent can discover with its current settings. See [skill layout](docs/adapters.md#skill-layout).
- Copilot CLI uses a managed rule block in root `AGENTS.md` or reuses the instruction host that Claude Code, Codex, or Grok writes. Skills go in `.github/skills/<name>/` or reuse `.claude/skills/` or `.agents/skills/`. Native hooks use `.github/hooks/<name>/<basename>`, `.github/hooks/acr-hook.py`, and `.github/hooks/acr.json`. With Claude Code selected, Copilot reuses its hooks in `.claude/settings.json`. See [Copilot adapter details](docs/adapters.md#copilot).

Under `.github`, agent realization manages only the Copilot paths listed above. The `<name>` directories use ACR’s namespaced artifact names. ACR writes it only with `copilot` selected and can remove its owned output when uninstalling a package or reconciling a changed selection. ACR leaves `.gemini`, `.vscode`, and `.openhands` untouched during consumer realization.

Some tools read skills from a shared `.agents/skills/` folder rather than an agent-specific one. Set `sharedSkills: true` in `agents.yaml` and ACR also copies every package skill there, as `.agents/skills/acr__OWNER__REPO__<skill>`, and the agents that read that folder (Codex, Cursor, Grok, Copilot and Antigravity) normally reuse it. Cursor and Grok can use the shared copy even when ACR cannot read their import settings. Only skills are copied. Rules and hooks stay out, because a generic reader has no way to run hooks or scope rules. `acr migrate tessl` turns this on when the Tessl project already used that folder. ACR enables sharing for Antigravity when every selected agent can load one copy of each skill and the shared paths keep root `AGENTS.md` within Antigravity's size limit. Otherwise it turns sharing off, and Antigravity uses its native `.agent/skills/` tree.

## Read more

Using acr:

- [CLI reference](docs/cli.md): every command, flag, exit code, and output format.
- [What each command may change, and how to undo it](docs/safety.md).
- [Troubleshooting](docs/troubleshooting.md): each error code and the command that fixes it.
- [Dependency declarations and lockfile](docs/dependencies.md): the `agents.yaml` and `.agents/registry.lock` formats, pins, and holds.
- [Installing acr](docs/install.md): Homebrew, verified downloads, `go install`, and macOS Gatekeeper.

What lands on disk:

- [How ACR writes each agent's files](docs/adapters.md): the adapter reference.
- [Shared instruction files](docs/shared-files.md): `CLAUDE.md` and `AGENTS.md` before and after, byte for byte.
- [Transactional realization and ownership](docs/realization.md): the plan, the ownership record, the journal, and Git exclusion.

Making a package:

- [Author a plugin from an existing repository](docs/plugin-authoring.md): start here.
- [Package manifest](docs/package-manifest.md): the `agent-plugin.yaml` format, with its [JSON Schema](schemas/agent-plugin.schema.json), and support for the [Agent Plugins specification](docs/package-manifest.md#agent-plugins-specification).
- A [minimal](examples/minimal/agent-plugin.yaml) and a [complete](examples/complete/agent-plugin.yaml) example manifest.
- [Publishing packages](docs/publishing.md): release assets and the reusable GitHub Actions workflow.

Leaving Tessl:

- [Migration guide](docs/migration-guide.md): the staged path, plugin producers first, then each consumer project.
- [Migration reference](docs/migration.md): what is inventoried, what is removed, and what blocks finalization.

How it is tested:

- [Testing](docs/testing.md): the gates and what each one proves.
- [Manual conformance](docs/manual-conformance.md): the checks run by hand against real GitHub and real agents.

## Development

Use Go 1.27 or newer. Follow the [development workflow and local
gates](CONTRIBUTING.md#development-workflow) before opening a pull request.
Edit this repository’s project instructions in `AGENTS.source.md`. ACR generates
`AGENTS.md` and `CLAUDE.md` in each checkout.

## Contributor skills

This repository is also an ACR package. [Install its contributor
skills locally](CONTRIBUTING.md#use-the-contributor-skills) in an ACR checkout.

| Skill | Use it to |
| --- | --- |
| `run-contribution-gates` | Run the local checks in project order. |
| `change-manifest-format` | Keep the loader, schema, examples, and reference aligned. |
| `write-project-docs` | Match the project's voice and verify examples and links. |
| `draft-project-issue` | Draft scope and testable acceptance criteria without filing. |

## License

[Apache License 2.0](LICENSE).

Test a plugin before publishing with `acr install ./my-plugin`.
See [local plugin development](docs/cli.md#local-plugin-development).

# Agentic Context Registry [![CI](https://github.com/jbaruch/agentic-context-registry/actions/workflows/checks.yml/badge.svg)](https://github.com/jbaruch/agentic-context-registry/actions/workflows/checks.yml)

ACR is a package manager for AI coding agent instructions. It consumes packages from GitHub and Agent Skills bundled in public npm packages. Realizing a package writes files in your agents' native formats and leaves your own files alone. The command is `acr`.

**Pre-alpha.** Everything below works today on macOS and Linux. Expect breaking changes before 1.0. See the [compatibility contract](docs/compatibility.md) for what 1.0 will promise.

## Install

```shell
brew install jbaruch/agentic-context-registry/acr
```

On native Windows x64, try the experimental [Scoop or verified ZIP installation](docs/install.md#windows-installation) and [file issues](https://github.com/jbaruch/agentic-context-registry/issues/new).
See [Installing acr](docs/install.md) for verified direct downloads and `go install`.

## Try it

One command, in any project directory:

```text non-executable
acr install github:OWNER/REPO
```

The first `acr install` asks which agents you use, then writes their files. Add `--lock-only` to stop after `agents.yaml` and the lock. [What a real run looks like](#what-a-real-run-looks-like) shows exactly what lands on disk.

Any GitHub repository with an `agent-plugin.yaml` and a Release is a package. The project's own test package, `github:jbaruch/ffa-acr-dogfood`, is one you can install right now.

For skills distributed through npm, use `acr install npm:scope/package@VERSION`. See [Public npm Agent Skills](docs/dependencies.md#public-npm-agent-skills).

## Supported agents

| Agent (`--agent` name) | Version | Rules | Skills | Scripts | Hooks |
| --- | --- | --- | --- | --- | --- |
| `claude-code` | `1.0.5` | Yes | Yes | Yes | Yes |
| `codex` | `1.1.1` | Yes | Yes | Yes | Yes |
| `cursor` | `1.1.1` | Yes | Yes | Yes | Yes |
| `grok` | `1.1.0` | Yes | Yes | No | Five events |

The last four columns are the kinds of content a package can carry. Claude Code, Codex, and Cursor take all four. Grok does not support package scripts. **Version** tracks changes to the file formats each adapter writes. ACR's CLI has its own release version. See [How ACR writes each agent's files](docs/adapters.md).

Grok supports `SessionStart`, `SessionEnd`, `UserPromptSubmit`, `PreToolUse`, and `PostToolUse` package hooks in trusted Git checkouts on Linux or macOS. Hooks require `/bin/bash` and `python3` ≥ 3.9 on Grok's `PATH`. ACR skips `Stop` and the built-in freshness advisory, and refuses package hooks when Grok is paired with Claude Code or Cursor. See the [Grok adapter details](docs/adapters.md#grok).

### Deferred capabilities

- Native Windows AMD64 project support is experimental and limited to `acr install`, `acr check`, `acr realize`, and `acr uninstall` in the [Codex project subset on local NTFS](docs/realization.md#native-windows-project-subset). See [issue #14](https://github.com/jbaruch/agentic-context-registry/issues/14), the [PowerShell requirements for hooks](docs/adapters.md#native-adapters), and the [portable Windows AMD64 ZIP instructions](docs/install.md#native-windows-amd64). WSL counts as Linux and uses the Linux build.
- Hosted accounts: there are none. Everything lives in your project's `agents.yaml` and `.agents/registry.lock`. Scope is recorded in [issue #13](https://github.com/jbaruch/agentic-context-registry/issues/13).
- MCP server configuration: packages cannot carry it ([issue #4](https://github.com/jbaruch/agentic-context-registry/issues/4)), and ACR never writes an MCP entry. The Tessl migration removes only the Tessl MCP entry it can identify with certainty. Every other entry is left byte for byte ([issue #94](https://github.com/jbaruch/agentic-context-registry/issues/94)).

## CLI

```text non-executable
acr init                              # choose agents and freshness policy
acr install github:OWNER/REPO         # add a package and write its agent files
acr realize                           # rebuild agent files from the lock; install already writes them
acr check                             # report whether files match the lock
acr verify                            # verify a tracked realization offline
acr list                              # list declared and resolved dependencies
acr outdated                          # report newer releases; change nothing
acr update                            # move latest packages forward
acr freshness run                     # session-start update check
acr resume github:OWNER/REPO          # lift a rollback hold
acr uninstall github:OWNER/REPO       # remove a package and its files
acr validate                          # check agent-plugin.yaml offline
acr lint                              # check project skills offline
acr review                            # list detected runners
acr review --runner claude            # score project skills with Claude Code
acr publish                           # create a GitHub Release for a tagged commit
acr migrate tessl-plugin              # convert a Tessl plugin to an ACR package
acr migrate tessl                     # move a project from Tessl in stages
acr prepare-exclusion                 # retire a pending worktree exclusion fence, before worktree removal
acr reconcile-exclusion FENCE_DIGEST  # finish retiring the fence after worktree removal
```

Run `acr help COMMAND` for the options of any command.

Set up and install:

- `acr init` picks the agents to write for and the update policy. The first `acr install` in a fresh project asks the same questions.
- `acr install github:OWNER/REPO` adds a package. Add `@v1.2.3` or `@COMMIT` to pin it. Without a version it follows the latest release.
- Private repositories work too. ACR reads `GH_TOKEN`, then `GITHUB_TOKEN`, then `gh auth token`, then your Git credentials.
- `acr install`, `acr update` and `acr uninstall` write the agent files after they change `agents.yaml` and the lock. `--lock-only` stops before that.
- `acr realize` rebuilds the agent files from the existing lock, for example after a fresh clone, for a subset with `--agent`, or to recover an interrupted run.

Keep it current:

- `acr outdated` reports newer releases and changes nothing.
- `acr update` moves `latest` packages forward. Pins stay put. It prints each package's locked version as `SOURCE OLD -> NEW`, or `unchanged` when nothing moved.
- `acr check` reports whether the files on disk match what `acr realize` would write. Exit `3` means they do not.
- `acr install github:OWNER/REPO@v1.2.3 --hold` rolls a broken `latest` package back to a known-good version and blocks the release that broke it. `acr resume github:OWNER/REPO` lifts the block.
- `acr freshness run` is the command the session-start hook calls to check for updates.

Remove:

- `acr uninstall github:OWNER/REPO` removes the package and everything it wrote. Your own text stays.

Publish your own package:

- `acr validate` checks an `agent-plugin.yaml` and the files it names, offline.
- `acr lint` checks project skills offline. `acr review` lists detected runners, and `acr review --runner claude` scores project skills with your signed-in Claude Code CLI. No API key is required. Add a path to check or score just one skill. See [Skill quality](docs/cli.md#skill-quality).
- `acr publish` creates a GitHub Release for a tagged commit so others can install it.

Move off Tessl:

- `acr migrate tessl-plugin` converts a Tessl plugin into an ACR package. `--acr-only` converts supported files deterministically and refuses the rest before any write, listing every file and reason for manual migration with your own agent. Migration does not run agents. See the [producer migration guide](docs/migration-producer.md#manual-migration).
- `acr migrate tessl` moves a project from Tessl to ACR in stages. Tessl keeps working until `--finalize` removes it.

Commands that change files take `--dry-run`, which prints the plan without writing. The exceptions are `acr prepare-exclusion` and `acr reconcile-exclusion FENCE_DIGEST`. They [retire a pending Git exclusion fence](docs/realization.md#retire-a-linked-worktree-with-a-pending-exclusion-fence) across owner preparation and Git worktree removal. Every command that reads a project takes `--json` and `--project PATH`.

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

Before: a directory holding one file, `CLAUDE.md`, with two lines of your own notes.

The run, with the setup questions answered by flags and the version pinned so the output stays reproducible:

```text non-executable
$ acr install github:jbaruch/ffa-acr-dogfood@v0.9.39 --agent claude-code --agent codex --agent cursor --freshness none --non-interactive
Dependency state updated in agents.yaml and .agents/registry.lock.
Applied 56 realization change(s) for claude-code, codex, cursor.
```

After, trimmed to one line per kind of file:

```text
agents.yaml              your request: which agents, which packages
.agents/registry.lock    what was installed: release tag, commit, content hash
CLAUDE.md                your two lines, plus a block of rules ACR manages   (Claude Code reads this)
AGENTS.md                the same rules in a block ACR manages               (Codex reads this)
.cursor/rules/*.mdc      the same rules, one file each                       (Cursor reads these)
.claude/skills/  .codex/skills/  .cursor/skills/              the package's skills, one copy per agent
.claude/hooks/   .codex/hooks/   .cursor/hooks/               the package's hooks
.claude/settings.json  .codex/config.toml  .cursor/hooks.json   hook wiring, merged into any settings you already have
```

Every file ACR generates has a name starting `acr__OWNER__REPO__`, so you can always tell what it wrote. Shared files such as `CLAUDE.md` get a marked block instead, and nothing outside the block is touched.

Undo is one command:

```text non-executable
$ acr uninstall github:jbaruch/ffa-acr-dogfood
Removed github:jbaruch/ffa-acr-dogfood@v0.9.39; deleted 53 target(s) and spliced 1 shared target(s) for claude-code, codex, cursor.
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
- Cursor: rules go into `.cursor/rules/<name>.mdc`, one file per rule. Skills, scripts, and hooks go under `.cursor/`, and hooks are registered in `.cursor/hooks.json`.

ACR has no adapter for Gemini, VS Code, GitHub, or OpenHands, so it never writes to `.gemini`, `.vscode`, `.github`, or `.openhands`. ACR never realizes or removes them, including during a Tessl migration.

Some tools read skills from a shared `.agents/skills/` folder rather than an agent-specific one. Set `sharedSkills: true` in `agents.yaml` and ACR also copies every package skill there, as `.agents/skills/acr__OWNER__REPO__<skill>`. Only skills are copied. Rules and hooks stay out, because a generic reader has no way to run hooks or scope rules. `acr migrate tessl` turns this on when the Tessl project already used that folder. `acr init` never does.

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
- [Package manifest](docs/package-manifest.md): the `agent-plugin.yaml` format, with its [JSON Schema](schemas/agent-plugin.schema.json).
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

## Contributor skills

This repository is also an ACR package. [Install and realize its contributor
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

---
name: acr
description: Use Agentic Context Registry (acr) to install and update agent plugins, check project drift, migrate Tessl projects, or author and lint plugins.
metadata:
  generated-by: acr
  acr-version: {{VERSION}}
---

# Agentic Context Registry

| Intent | Command |
| --- | --- |
| Set up a project and choose its agents | `acr init` |
| Add a package | `acr install SOURCE` |
| Install from the existing lock | `acr realize` |
| Look for upgrades or apply them | `acr outdated` or `acr update [SOURCE]` |
| Check for project drift | `acr check` |
| Reapply the locked native files | `acr realize` |
| Remove a dependency and its owned files | `acr uninstall SOURCE` |
| Migrate a Tessl project or plugin | `acr migrate tessl` or `acr migrate tessl-plugin [PATH]` |
| Author or validate a plugin | Define artifacts in `agent-plugin.yaml`, then run `acr validate [PATH]` |
| Lint a skill | `acr lint [PATH]` |

Read the [CLI reference](references/cli.md) for usage, supported flags, and exit codes. Use `--json` for machine-readable results, `--dry-run` to preview changes, and `--non-interactive` to suppress prompts where those flags are supported.

Read the exit status and the diagnostic code on stderr. In JSON, inspect `error.code` and follow `error.remedy` when present. Exit 3 from `acr check` means there are unapplied changes. Exit 4 means a refusal, such as an ownership conflict.

Leave generated agent files, the managed blocks in instruction files, and the ownership ledger in `.agents/registry.lock` to ACR. Edit `AGENTS.source.md` for project instructions.

If `acr version` differs from this skill's version, run `acr skill setup` (with `--project` for a project copy) or use `acr skill show reference`.

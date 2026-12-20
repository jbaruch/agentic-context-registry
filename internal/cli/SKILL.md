---
name: acr
description: Use Agentic Context Registry (acr) to set up a project, install, realize, update or uninstall agent plugins, check project drift, migrate Tessl projects, or validate plugins and lint skills.
metadata:
  generated-by: acr
  acr-version: {{VERSION}}
---

# Agentic Context Registry

This skill is an action router — pick the step that matches the user's intent and execute only that step. Do not run other steps; do not parallelize.

Read the [CLI reference](references/cli.md) for usage, supported flags, and exit codes. Use `--json` for machine-readable results, `--dry-run` to preview changes, and `--non-interactive` to suppress prompts where those flags are supported.

Read the exit status and the diagnostic code on stderr. In JSON, inspect `error.code` and follow `error.remedy` when present. Exit 4 means a refusal, such as an ownership conflict. One exception: `acr skill setup` over a foreign copy exits 4 with `"ok":false` and no `error`; look for `result.agents[].status` set to `foreign`.

Leave generated agent files, the managed blocks in instruction files, and the ownership ledger in `.agents/registry.lock` to ACR.

If `acr version` differs from this skill's version, run `acr skill setup` (with `--project` for a project copy) on macOS or Linux, or use `acr skill show reference`.

## Step 1 — Set Up a Project

Run `acr init` to choose the project's agents.

In a Git worktree, use a nonempty regular `AGENTS.source.md` at the project root
when you want to commit project instructions and have ACR generate the agent
hosts. Leave `track_realized` unset. For an existing project, follow the
[migration steps](https://github.com/jbaruch/agentic-context-registry/blob/main/docs/preservation.md#migrate-project-instructions-to-a-tracked-source).
Source mode refuses tracked `AGENTS.md` and, when Claude Code is selected,
tracked `CLAUDE.md`, even a file containing only `@AGENTS.md`. Preserve the
project prose, untrack the hosts with `git rm --cached`, and remove the reviewed
working copies before rebuilding.

Run `acr install` to build the hosts, then commit the source, `agents.yaml`,
and `.agents/.gitignore`. Follow the [lockfile policy](https://github.com/jbaruch/agentic-context-registry/blob/main/docs/dependencies.md#committing-the-lockfile)
for your freshness setting. ACR excludes the generated hosts via
[Git's local exclude file](https://github.com/jbaruch/agentic-context-registry/blob/main/docs/realization.md#git-behavior).

## Step 2 — Add a Package

Run `acr install SOURCE`.

## Step 3 — Apply the Lock

Run `acr realize` to install from the existing lock or reapply the locked native files.

## Step 4 — Upgrade Dependencies

Run `acr outdated` to look for upgrades or `acr update [SOURCE]` to apply them.

## Step 5 — Check Project Drift

Run `acr check`. Exit 3 means there are unapplied changes.

## Step 6 — Remove a Dependency

Run `acr uninstall SOURCE` to remove it and its owned files.

## Step 7 — Migrate from Tessl

Run `acr migrate tessl` for a project or `acr migrate tessl-plugin [PATH]` for a plugin.

## Step 8 — Validate a Plugin

Define artifacts in `agent-plugin.yaml`, then run `acr validate [PATH]`.

## Step 9 — Lint a Skill

Run `acr lint [PATH]`.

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

Leave generated agent files, the managed blocks in instruction files, and the ownership ledger in `.agents/registry.lock` to ACR. Edit `AGENTS.source.md` for project instructions.

If `acr version` differs from this skill's version, run `acr skill setup` (with `--project` for a project copy) on macOS or Linux, or use `acr skill show reference`.

## Step 1 — Set Up a Project

Run `acr init` to choose the project's agents.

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

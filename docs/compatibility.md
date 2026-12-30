# Compatibility contract

This page is the contract that 1.0.0 will be held to. ACR is in beta: no breaking changes are planned before 1.0.

## What semantic versioning covers

After 1.0, a breaking change to any of these needs a major release:

- CLI commands, flags and positional arguments listed in the [CLI reference](cli.md).
- Exit codes, with their meanings in the [CLI exit-code table](cli.md#exit-codes) and the [troubleshooting](troubleshooting.md) lookup.
- Refusal and notice codes (`RefusalCodes` and `NoticeCodes` in `internal/cli/codes.go`). Adding a code is minor. Renaming or removing one is major.
- `--json` output: field names, types and meaning. Success output goes to stdout, and so does the result envelope of `acr freshness run --json` even when `ok` is false (exit 4 on a preservation conflict). Error envelopes and diagnostics go to stderr. `command` is optional, and `error.message` wording is not covered.
- File formats: `agents.yaml`, `.agents/registry.lock` and `agent-plugin.yaml`, with their [schemas](../schemas/) and the [package manifest contract](package-manifest.md).
- The lock-policy block ACR writes in `.agents/.gitignore`, with its exact lines in [dependencies](dependencies.md#committing-the-lockfile).
- The `acr-package.json` release metadata asset, `metadataVersion: 1`, which readers keep accepting for 1.x.

Native output is not a major-version commitment, because upstream agents change their formats. Existing projects keep realizing. When an adapter's layout changes, ACR updates the output it owns on the next realize. Current layouts are in [adapters](adapters.md). Within 1.x, ACR commits to two narrow native-output surfaces:

- The generated name `acr__<owner>__<repo>__<id>` for skills, hooks, scripts and Cursor rule files (`.mdc`) from an ordinary GitHub package (`github:owner/repo`, no `#plugin` selector). Selected plugins, npm, skills.sh and Tessl sources use other name forms, and their names can be shortened to a digest form.
- The `### Rule: <id>` heading for each rule in the managed Markdown rule bundle, where `<id>` is the manifest rule ID.

Not covered:

- Human-readable message wording. Use the codes.
- Internal Go packages. Only the `acr` binary is supported.
- Adapter version bumps (`Descriptor.Version`). They track upstream agent changes and change the ledger stamp, so the next plan is non-empty even when no bytes change. `acr check` then exits `3` on each run until `acr realize` applies the update. That is expected, not a breaking change ([adapters](adapters.md)).

The optional root `AGENTS.source.md` adds a generated native-output layout
for Git worktrees with `track_realized` unset. Existing projects retain their
host layout until they supply a nonempty regular source file.

## Eval preview

`acr eval [PATH] [--run] [--skill NAME] [--runner AGENT] [--repeats N] [--json]`
supports [offline preview](cli.md#package-evals). The JSON envelope contains
`ok: true`, `command: "eval"` and a `result` object. Its `package` and `version`
are strings, and `repeats`, `invocations` and `maxAgentMinutes`
are integers. `skill` and `agent` are the selected IDs or null. `agentVersion`,
`model` and `judgeModel` are null. `runners` lists detected IDs, `hooks`
lists objects with `id` and `event`, and `notices` carries code and message pairs.

`scenarios` lists suite-relative IDs in lexical order. Each object has
`id`, `skill` (null for package scenarios) and `criteria` with string `id` and
integer `weight`. Preview sets `run: false` and omits runs and scores.

Execution sets `run: true`. The report counts started calls in `invocations`
and the original budget in `plannedInvocations`. The `results` object gives the
absolute `path`, `status` (`written` or `unchanged`) and `reason`. Each scenario
adds `completePairs`, `plannedPairs`, `runs` and mean `score`
(`baseline`, `withPackage`, `lift`). Criteria add `baselineRate`, `withPackageRate`
and signed `lift`. Repeats carry an ordinal, baseline and with-package grades
(`score`, `met`) and a nullable `error`. The with-package grade includes
`activated` and a nullable `cause` (`not_activated` or `wrong_skill`). Missing
grades and undefined means are null. Agent version comes from the installed CLI.
Each model field is null when unknown or inconsistent within or across invocations.
Codex reports the model from JSONL events when present and rejects reroute notices.
Grok uses assistant messages with a session fallback.
Cursor reports model evidence from initialization or assistant events. Antigravity reports its init model when present. Its default model may be null. Copilot reports a consistent model from assistant or usage events.
Only whole-package runs update schema-1 suite results. Each agent has one total
for the package identified by `content_hash`, the same `sha256:` digest as the release’s
`contentHash`. To associate author scores with a release, read the suite’s `results.json`
from the tagged checkout and compare those fields. The release archive excludes the suite.
The separate `scenario_hash` is a `sha256:` digest of scenario IDs, tasks and rubrics.
Every scenario and total requires a numeric `baseline_score` without the package, weighted like `score` against the same `max_score`.
ACR retains other agents’ scores only when both hashes match.
Published model IDs are limited to recognized public IDs.

## Schema evolution

Project and lock files are written at the lowest schema version their contents need. The supported ranges, and the refusal of a version above them, are in [schema versions](dependencies.md#schema-versions).

For the whole 1.x series:

- Readers keep accepting every version accepted at 1.0.
- A new optional field, or a new version for a new capability, is minor. A capability may raise the minimum version ACR writes. An older client refusing that newer version is expected, not breaking.
- A new required field, or removing or changing the meaning of a field, is major.

## Deprecation

A command, flag, code, JSON field or format feature is announced as deprecated in the release notes for at least one minor release before a major release removes it.

## Platform support

- CI and its platform matrix: [`checks.yml`](../.github/workflows/checks.yml).
- Distribution channels and native Windows limits: [install](install.md).

The 1.0 compatibility contract covers macOS and Linux, including WSL as Linux. Native Windows (the documented Codex-on-NTFS subset, the Windows ZIP and Scoop) is experimental and outside this contract. It may change in any release. Please try it and [file issues](https://github.com/jbaruch/agentic-context-registry/issues/new) (tracking issue [#14](https://github.com/jbaruch/agentic-context-registry/issues/14)).

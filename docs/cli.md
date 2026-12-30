# CLI reference

The executable and shell command are named `acr`. The command layer parses user input, renders output, and dispatches typed invocations to application services. Dependency resolution and realization logic remain outside command handlers.

## Commands

| Command | Contract | Domain implementation |
| --- | --- | --- |
| `acr version [--json]` | Print the bare version, or labeled Version and Commit lines for development builds with a known commit. `--version` and `-v` are aliases | Available |
| `acr help [COMMAND] [SUBCOMMAND]` | Show help for a command or subcommand, such as `acr help freshness run` | Available |
| `acr init [--agent NAME] [--freshness POLICY] [--track] [--non-interactive] [--dry-run]` | Initialize project agent and freshness selections | Available |
| `acr install [SOURCE[@VERSION] \| PATH] [--hold \| --pin \| --if-missing] [--agent NAME] [--freshness POLICY] [--non-interactive] [--lock-only] [--dry-run]` | Resolve one package, or reconcile declared dependencies when no source is supplied | Available |
| `acr realize [--agent NAME \| --track] [--dry-run] [--non-interactive]` | Verify and reapply locked packages into selected native layouts | Available |
| `acr verify` | Verify a complete tracked realization offline | Available |
| `acr list` | List declared and resolved dependencies | Available |
| `acr outdated` | Check `latest` dependencies without modifying project state | Available |
| `acr freshness run [--policy POLICY]` | Run the throttled session-start policy for this project | Available |
| `acr update [SOURCE] [--lock-only] [--dry-run] [--non-interactive]` | Update one dependency or all eligible dependencies | Available |
| `acr resume SOURCE [--dry-run]` | Clear a rollback hold and resume `latest` | Available |
| `acr uninstall SOURCE [--lock-only] [--dry-run] [--non-interactive]` | Remove a dependency and its owned artifacts | Available |
| `acr check [--agent NAME]` | Report native-layout drift without applying changes | Available |
| `acr validate [PACKAGE_DIR]` | Validate the authored manifest and complete distribution file inventory locally | Available |
| `acr skill show [reference]` | Print the bundled skill or its complete CLI reference | Available |
| `acr skill setup [--agent NAME]... [--project] [--dry-run] [--force] [--replace-edited] [--json]` | Install or update the bundled skill | Available |
| `acr skill status [--agent NAME]... [--project] [--json]` | Inspect installed copies of the bundled skill | Available |
| `acr skill remove [--agent NAME]... [--project] [--dry-run] [--json]` | Remove ACR-owned copies of the bundled skill | Available |
| `acr lint [PATH] [--root PATH] [--max-lines N] [--json]` | Check project skills or one skill offline | Available |
| `acr review [PATH] [--runner AGENT [--model NAME]] [--json]` | List detected runners or score project skills with an explicit runner | Available |
| `acr eval [PATH] [--run] [--skill NAME] [--runner AGENT] [--repeats N] [--json]` | Preview a package suite or run a native comparison | All six native agents |
| `acr publish [PATH] [--dry-run]` | Validate and publish an immutable package | Available |
| `acr migrate tessl [--freshness install] [--mapping-file PATH] [--map FROM=SOURCE[@REQUESTED]] [--vendor-unmapped] [--finalize] [--accept-reviewed-changes TOKEN] [--non-interactive] [--dry-run]` | Migrate a Tessl consumer, preserve unmapped packages locally, or remove Tessl after convergence | Available |
| `acr migrate tessl-plugin [PATH] [--dry-run] [--repository URL] [--acr-only [--package-version SEMVER] [--conversion-input PATH]]` | Convert a Tessl plugin package to `agent-plugin.yaml` | Available |
| `acr prepare-exclusion` | Roll back an interrupted update in its linked worktree [before Git removal](realization.md#retire-a-linked-worktree-with-a-pending-exclusion-fence) | Available |
| `acr reconcile-exclusion DIGEST` | Remove the prepared recovery record from a surviving checkout using the printed digest | Available |

Domain commands outside the [bundled skill lifecycle](#bundled-agent-skill) support `--help`, `--json`, and `--project PATH`. Except for help and usage handling, their selected project must exist and permit directory read and search access before the command runs, even with an absolute package `PATH`. Mutating commands support `--dry-run` except `prepare-exclusion` and `reconcile-exclusion`, which operate on interrupted transactions. `install` accepts the mutually exclusive `--hold` and `--pin` rollback choices described under [rollback holds](#rollback-holds). `init`, `install`, `update`, `uninstall`, `realize`, and `migrate tessl` support `--non-interactive`, which selects the default answer and never stands in for an approval. `migrate tessl --finalize` accepts `--accept-reviewed-changes TOKEN`.

`init` saves the `--agent` selection. `install SOURCE|PATH` uses it only when `agents.yaml` is absent.
`realize` and `check` use it for one invocation. Repeat the flag to select multiple agents. Supported values
are `claude-code`, `codex`, `cursor`, `antigravity`, `grok`, and `copilot`. Without flags,
`realize` and `check` use the sorted `agents` selection in `agents.yaml`.

Install and update check the resolved plugins against the proposed selection before writing `agents.yaml` or `.agents/registry.lock`. When Antigravity needs shared skills, install, update, init with locked packages, and full realize set `sharedSkills: true` and report the change, including the previous value when present. A terminal run asks which agent should host rules in root `AGENTS.md`. With `--non-interactive` or `--json`, run one of the displayed setup commands. Each targets the original project, carries forward applicable flags, and keeps compatible agents. Update applies the setting even when all locked versions are current. Dry runs preview the change. `--lock-only` skips realization and its capability check.

- **Detection.** `acr init` also detects Claude Code from `.claude/settings.local.json`
  and Grok from a regular `.grok/config.toml`. Selecting Grok requires schema version 7 or later
  in `agents.yaml`. See [schema versions](dependencies.md#schema-versions).
- **Grok rules.** Grok writes one rules block in `AGENTS.md`, `CLAUDE.md`, or
  `.claude/CLAUDE.md`. The block stays in that file when it imports another. Grok reuses
  the Claude Code or Codex host when selected. A host outside those three files or
  multiple hosts causes `realization_failed` before any write.
- **Grok skills.** Grok writes `.grok/skills/<name>/`. When Claude Code, Cursor, or
  `sharedSkills: true` writes a tree Grok loads, Grok links to that tree and skips
  writing its own. Two of those shared skill sources cause
  `unsupported_adapter_capability` for packages with skills.
- **Grok overrides.** `--agent grok` must also name any `claude-code`, `codex`, or
  `cursor` that is configured or keeps outputs. An override that omits Grok must
  avoid creating a second copy of its retained rules or skills. Violations exit
  `2` with `usage`.
- **Grok hooks and scripts.** In Linux and macOS Git checkouts, Grok writes package
  hooks, Stop included (turn end only), to `.grok/hooks/acr.json` and reports
  unsupported hooks with `adapter_hook_skipped`. With Claude Code or Cursor selected,
  Grok dispatches through its own binding, including when launched inside Claude Code or Cursor. When Copilot reuses Claude Code hooks alongside Cursor, start Copilot with `CURSOR_VERSION` unset. Grok also refuses package scripts. See [Grok](adapters.md#grok), [Copilot](adapters.md#copilot), and [Antigravity](adapters.md#antigravity) for the layout and vendor links.

`install`, `update` and `uninstall` accept `--lock-only`. `uninstall` accepts no `--agent`. `acr migrate tessl-plugin` takes the plugin package root as a positional PATH, the same way `acr publish [PATH]` does, and accepts `--repository URL`. Its `--acr-only` mode requires an explicit target repository. The version override `--package-version SEMVER` and reviewed replacements `--conversion-input PATH` are available only in clean mode. The standalone `version` command supports `--json` but has no project state.

See [Producer migration](#producer-migration) for package path selection and the [producer migration reference](migration-producer.md) for the full conversion workflow.

## Executable examples

Every console transcript in this documentation runs in an isolated fixture during `go test`. These examples cover local, remote-backed, read-only, and dry-run paths without network access.

```console
$ acr help version
# fixture: bare
# exit: 0
Usage:
  acr version [--json]
```

```console
$ acr init --agent codex --freshness none --non-interactive --dry-run
# fixture: bare
# exit: 0
Would select codex with freshness none in agents.yaml.
Rerun without --dry-run to write it.
```

```console
$ acr install github:example/alpha --agent codex --freshness none --non-interactive --dry-run
# fixture: bare
# exit: 0
install would update dependency state.
Rerun without --dry-run to write agents.yaml and .agents/registry.lock.
Realization would apply 4 change(s) for codex.
```

GitHub is the default for dependency source arguments to `install`, `update`,
`resume`, and `uninstall`. `owner/repository` and `github:owner/repository`
name the same dependency. Use an explicit prefix for other providers.

To install one plugin from a multi-plugin repository, run
`acr install 'owner/repository#review@v1.2.3'`. Omit `@v1.2.3` to track
the repository's latest stable release. Keep the `#review` selector when
targeting that plugin with `update`, `resume`, or `uninstall`.
A missing selected plugin does not create `agents.yaml` or `.agents/registry.lock`.
The source without a selector still selects only the repository root package. See
[selected dependencies](dependencies.md#selecting-a-github-plugin).

Use `acr install tessl:workspace/package` to track the highest public stable
Tessl version, or append an exact `@VERSION` to pin it. `acr outdated` checks
the listing without downloading archives. Use `acr update tessl:workspace/package`
to advance a tracked Tessl pin. See [public Tessl registry packages](dependencies.md#public-tessl-registry-packages).

```console
$ acr list
# fixture: bare
# exit: 0
No dependencies declared.
```

```console
$ acr outdated
# fixture: github-installed
# exit: 0
All dependencies tracking 'latest' are current.
```

`outdated` confirms currency only when a latest lookup ran. A project with no
declarations, and one whose declarations are all pinned or vendored, both say
so instead:

```console
$ acr outdated
# fixture: bare
# exit: 0
No dependencies declared.
Nothing to check.
```

```console
$ acr update github:example/alpha --dry-run
# fixture: github-installed
# exit: 0
Dependency state is already current.
github:example/alpha v1.0.0 unchanged
Realization would apply 3 change(s) for codex.
```

`update` names the version it locked for each dependency it reports: `SOURCE OLD -> NEW` when the lock row moved, or `SOURCE VERSION unchanged` when it did not. A dependency that was declared but not locked reads `SOURCE none -> NEW`. The version is the release tag, pinned commit, npm or vendored package version, or `local PATH`. Without `SOURCE`, every locked dependency is reported; with `SOURCE`, that dependency and any other row that moved. `--json` carries the same rows in `result.versions`, each with `source`, `from`, `to`, and `changed`; `from` is omitted when there was no lock.

```console
$ acr resume github:example/alpha --dry-run
# fixture: github-held
# exit: 0
resume would update dependency state.
Rerun without --dry-run to write agents.yaml and .agents/registry.lock.
Would resume latest for github:example/alpha and retire its rollback barrier.
```

```console
$ acr check
# fixture: initialized
# exit: 0
Realization is current for codex.
```

A current checkout passes `check` even when its local receipt is missing, stale, invalid or oversized. The receipt and ignore rule are maintained by successful `acr realize`, the realization phase of `acr uninstall`, non-finalizing `acr migrate tessl` coexistence apply, and install-mode freshness. `acr migrate tessl --finalize` leaves them unchanged; a subsequent realization may refresh them. Check, dry-run and none/outdated freshness do not maintain them. The ignore file converges when the canonical receipt rule `/.acr-applied.json` occurs after every unescaped negation. A later unrelated negation may cause one appended canonical rule; ACR's own `!/registry.lock` [lock rule](dependencies.md#committing-the-lockfile) does not. Fully converged auxiliary files remain untouched on subsequent runs. Auxiliary-only maintenance does not count as a realization change.

Receipt reads are bounded at 32 MiB. Check and dry-run treat an oversized receipt as unusable evidence and compare against the committed ledger. Apply refuses an oversized receipt before journaling: back up/remove the named local receipt and retry `acr realize`, preserving `.agents/registry.lock`. Mode-000 receipt or ignore files are refused before opening; deliberately restore readable permissions and retry. When the native plan has no changes, apply renders and compares the receipt before journaling. Plans with native changes render the receipt after output renames bind its final metadata.

```console
$ acr realize --dry-run
# fixture: initialized
# exit: 0
Realization would apply 0 change(s) for codex.
```

```console
$ acr uninstall github:example/alpha --dry-run
# fixture: github-installed
# exit: 0
Would remove github:example/alpha@v1.0.0.
Would delete 0 target(s) and splice 0 shared target(s) for codex.
```

## Realization

`acr realize` materializes each immutable lock, including GitHub commits and [exact npm versions](dependencies.md#public-npm-agent-skills), and verifies package identity, version, and content hash. For GitHub commits, it checks the [verified package archive cache](dependencies.md#verified-package-archive-cache) before downloading the archive. It renders the selected native layouts and applies the plan transactionally. It updates the ownership ledger under `realization` in `.agents/registry.lock` only after all file operations succeed. `--dry-run` returns the plan without writing project files, the ledger, or the package cache.

`acr check` runs the same materialization, rendering, preservation, and planning path in read-only mode. It exits `0` when current, `3` when a conflict-free plan has unapplied changes, and `4` for a refusal listed in the [exit-4 table](#exit-4-refusal-codes). Adapter validation completes before the transactional engine is invoked.

`acr init --track` records the project's intent to commit native outputs. `acr realize --track` enables tracking as part of a successful full apply and cannot be combined with `--agent`. Once opted in, use a flag-free `acr realize` to refresh the complete record. `acr verify` compares that record with the effective settings, locked resolutions, and realized files without Git, network, or version-cache access. Its JSON result lists the checked paths. See [Tracked realization](realization.md#tracked-realization) for staging, exit behavior, and the limits of verification.

An explicit `--agent` list overrides the persisted selection for that invocation and does not rewrite `agents.yaml`. `--agent all` is that list filled with every [detected agent](#setup-policy). A project with neither flags nor persisted agents fails with guidance to select an adapter.

`--agent` is a pure subset override: the agents it omits keep their realized outputs and their ownership entries, and `acr check --agent` reports only the selected agents' drift. Removing an agent from `agents.yaml` is the persisted change, and the next `acr realize` without flags removes what that agent left behind. A single ownership entry owned by both a selected and an omitted agent cannot be scoped either way, so it exits `4` with `realization_conflict` and names `--agent`.

For generated instruction hosts in a Git worktree, create a nonempty root `AGENTS.source.md`
and run `acr realize` with `track_realized` unset. For existing projects,
follow the [manual migration steps](preservation.md#migrate-project-instructions-to-a-tracked-source).

## Realizing after a dependency change

`acr install`, `acr update` and `acr uninstall` realize the configured agents after they write `agents.yaml` and `.agents/registry.lock`. `acr realize` stays the rebuild-only command: from an existing lock, for an `--agent` subset or `--track`, and to recover an interrupted run. `acr resume` still stops after the state files.

- `--lock-only` skips native realization. Local installs still authorize the source directory. Uninstall still revokes local authorization or deletes the entire vendor tree, including edits. `acr uninstall --lock-only` leaves the removed package's outputs for that `acr realize` to delete. If the selection is empty, uninstall names each remaining owner with `--agent NAME`. When only shared skills remain, plain `acr realize` reconciles them without selecting an adapter.
- `--dry-run` previews both steps and writes nothing. A first install with no `agents.yaml` previews realization for the agents and freshness policy the real install would select, and `--freshness` previews the policy it would store. For `acr install PATH`, the preview reads the explicitly named directory without saving authorization. Every retained local dependency still requires machine authorization.
- When a run changes dependencies, realized files or the ownership ledger, ACR reports each skipped package hook on stderr and, with `--json`, in `result.notices`. This includes automatic session-start updates that change only the lock. On an unchanged apply, text output omits skipped hooks. `install`, `update` and `realize` with `--json` still list them in `result.notices` so CI can check for required hooks. `acr freshness run` omits them. Run `acr check` or a dry run to see which hooks the selected agents currently skip and why.
- With no configured agents, install and update skip realization. An unchanged update that skips realization still refuses a pending transaction covering either state file. Run `acr realize` to recover it before retrying.
- If install capability preflight refuses, neither state file is written. If native realization fails after a state commit, `agents.yaml` and the lock stay written. The exit code and error code are the realization failure's, the diagnostic says the state files were written, and plain `acr realize` finishes the work after the cause is fixed.
- With `--json`, `install` and `update` add `result.realization`, with the agents, plan and rollback status. Notices appear only in `result.notices`. The realization is absent under `--lock-only` and when no agents are configured.

## Keeping a workspace fresh from automation

Check `acr outdated --json` without writing. For `update` rows, run `acr update --json`. A `held` row has nothing to resume yet. Run `acr resume` only for `beyond-barrier` rows using their `resumeCommand`.

On a nonzero exit with `ok: false`, read `error.code` on stderr. On success (exit 0, `ok: true`), `result.changed` reports whether dependency state changed (or would change with `--dry-run`). It can be `true` with no moved rows. Realization can still run when it is `false`. In the JSON report, `--lock-only` omits only `result.realization`.

Select rows with `changed: true` from `result.versions` (absent when empty). Each gives the `source` and the available `tag`, `packageVersion` and `commit` in the `previous` and `new` lock rows. Newly locked dependencies omit `previous`.

## Removing a dependency

`acr uninstall SOURCE` drops the declaration, its rollback hold, and its lock row, then runs the ordinary realization pass over the pruned state. A generated-only target the remaining packages no longer want is deleted; a target shared with another package or with operator content keeps everything else and loses only the removed package's entries, bound to the observed hash. Unmanaged content, other packages' outputs, `freshness`, unknown `agents.yaml` fields, and the machine-local freshness timer are never touched. Uninstall itself never changes `agents`; only accepting the unselected-agents offer, which is asked before uninstall runs, writes it.

If an interrupted transaction requires rollback before uninstall can plan, `acr uninstall` first checks recovery authorization. After confirmed rollback it exits `1` without applying the uninstall. Rerun the original command with the same arguments, including `--project` if supplied. With `--json`, the error result includes `rolledBack: true` even if later cleanup or claim release reports an error. Finishing committed vendor cleanup is not a rollback. A non-vendor, state-only uninstall leaves a pending rollback alone if it covers neither dependency state file. With `--dry-run`, a pending transaction is reported as `pending_transaction` before planning, without claiming or recovering the journal.

When a verified remaining package is incompatible with the current OS, uninstall removes only the requested package's ownership and reports `uninstall_retained_incompatible`. It keeps the other packages' existing outputs and adds none.

For a `vendor:<workspace>/<package>` source, uninstall also plans removal of `.agents/vendor/<workspace>/<package>`. The vendor tree is ACR-owned, so edits present at planning time do not block its removal. The same journal records the dependency prune and the tree cleanup. Before commit, recovery rolls the prune back. After commit, recovery verifies the committed state and the recorded tree before finishing cleanup. Shared vendor parents remain until empty. When no agents are configured or recorded, uninstall writes only dependency state and the cleanup journal without rendering or changing Git exclusions.

By default, removing a generated-only target also prunes its pattern from ACR's local exclusion block. Tracked projects do not update exclusions. Neither mode stages files or changes removal ownership.

Removal keys on the declaration, never on a ledger source match. The session-start hook is contributed under this repository's own source, so a project that also declares `github:jbaruch/agentic-context-registry` keeps its hook; `--freshness none` remains the only way to remove it.

Uninstall accepts no `--agent`. It realizes across the union of the agents `agents.yaml` selects and every agent the ownership ledger records, so a narrowed selection cannot leave another agent's outputs carrying entries for a package that is gone.

Re-rendering the packages that remain needs their sources, so only the last dependency uninstalls fully offline. Materialization runs before any file is planned, so an unreachable source exits `1` with `remaining_packages_unavailable` having written nothing. `--dry-run` prints the same plan and writes nothing, including no state write. A second uninstall of the same source exits `2` with `dependency_not_declared` and names `acr list`.

| Code | Meaning |
| --- | --- |
| `dependency_not_declared` | `SOURCE` names no declared dependency; also `acr resume` and `acr update` |
| `remaining_packages_unavailable` | A package that survives the uninstall could not be re-rendered |

Removal ownership conflicts use `realization_conflict` as listed in the [exit-4 table](#exit-4-refusal-codes).

## Tessl migration

`acr migrate tessl --dry-run` reads `tessl.json`, installed plugin and tile manifests, `.tessl/RULES.md`, and native Tessl outputs, resolves explicitly mapped ACR packages, and prints a schemaVersion 3 coexistence plan. Omitting `--dry-run` writes ACR-owned native output plus `agents.yaml` and `.agents/registry.lock` in one journaled transaction. It does not edit or remove Tessl-owned bytes.

ACR checks repeatable `--map` values, then `--mapping-file`, then the package manifest's repository field, and with `freshness: install` it checks `agents.yaml` for a matching `github:<identity>` source before falling back to the public Tessl registry. The default `install` policy uses `latest` for implicit versions. An explicit `@REQUESTED` takes precedence. See [Package mappings](migration.md#package-mappings).

The report classifies tool-owned, frozen Tessl-owned, and preserved unmanaged migration surfaces; compares effective rule, skill, and hook behavior; and lists finalization blockers. `--vendor-unmapped` copies packages without repository evidence into `.agents/vendor` and records `vendor:` locks. `--finalize` is a separate transaction: it exits `4` until every equivalence and recoverability gate is clear, then removes only positively identified Tessl output, including the shared `.agents/skills/tessl__*` links and the canonical `tessl` MCP server entry. A blocked run returns the full report alongside the error, with `blockers[]` naming each gate, its path, and its remedy.

An intentionally changed replacement package is finalized through explicit acceptance, never through a force switch. A `--finalize --dry-run` preview lists every reviewable difference under `acceptance`, with a token bound to the installed Tessl package's own content, the replacement's source, requested ref, resolved commit and resolved content, and the exact differences. Re-running `--finalize --accept-reviewed-changes TOKEN` accepts those differences and nothing else. `--non-interactive` is not acceptance. The token binds that evidence, not the project: a change to the installed package, the resolution, or the differences invalidates it and the run refuses with an `acceptance-stale` blocker, while two projects holding identical evidence share one token. Rewriting a rule `description`'s text and reordering activation globs are the two edits that deliberately do not invalidate a token; `docs/migration.md` lists what does. Accepted differences stay listed in `effectiveDiffs` and are reported again in `acceptedChanges`; they are never relabelled as identical. Acceptance reaches only an artifact's own difference and lossy report, and only for an artifact ACR classified `migratable`: an `unsupported` artifact raises its own blocker, and ambiguity, uncovered agents, unproven ownership, a missing replacement, symlink escapes, untracked state, and transaction recovery all keep blocking. See [`docs/migration.md`](migration.md).

Stable migration outcomes include:

| Code | Exit | Meaning |
| --- | --- | --- |
| `tessl_not_installed` | `0` | Finalization skips removal when neither `tessl.json` nor the `.tessl` tree exists. JSON reports `ok: true` and omits `project` and `lock` because planning did not run. An apply can still recover an interrupted transaction before checking for Tessl. When only `tessl.json` remains, coexistence reports a notice and finalization exits `4` with `finalization_blocked`. |
| `unmapped_package` | `1` | Under `outdated` or `none`, a package needs an explicit mapping or `--vendor-unmapped` |
| `root_skill_requires_manual_migration` | `1` | A package-root skill needs a source-package fix or manual project installation; other packages can migrate. See [Package mappings](migration.md#package-mappings) |
| `no_artifacts` | `1` | A synthesized vendor manifest declares no rule, skill, script, or hook |
| `duplicate_artifact_id` | `1` | A synthesized vendor manifest maps one ID to multiple artifact paths |
| `vendor_collision` | `4` | Existing or superseded vendor content differs from the verified tree |
| `finalization_conflict` | `4` | Tessl-owned content changed after finalization planning |

## Producer migration

Producer migration (`acr migrate tessl-plugin`) resolves relative or omitted `PATH` against `--project` in both dual-distribution and `--acr-only` modes. A relative project resolves from the process working directory; after the project access check, an absolute package path selects the package independently of the project. With neither argument, migration uses the working directory. Clean migration still refuses positional `..` components; `--project ../producer` is a supported base selection.

### Deterministic producer conversion

Clean producer conversion maps the source identity through the existing closed validation before removing `source.tesslIdentity`. Supported source names use lowercase ASCII `owner/package`: the owner has 1–39 characters using letters, digits and internal hyphens; the package uses letters or digits with internal periods, underscores or hyphens. Both parts start and end with a letter or digit. A broader name accepted by Tessl lint can therefore refuse at that intermediate field even with a valid explicit destination.

The generated publisher reserves `.github/workflows/acr-publish.yml`. An existing file at that path refuses before writes, including a recognized Tessl publisher; in-place conversion at the reserved destination is unsupported.

Migration does not run agents or model CLIs. Clean conversion refuses before any write when a file needs changes beyond the deterministic rules. The refusal report lists every such file and its reason. Supply reviewed, source-bound replacements with `--conversion-input PATH` for supported authored text files. Resolve other blockers separately.

Breaking upgrade: producer migration no longer accepts agent selection or widening consent. Existing automation must remove those options. Native hook configurations that omit an ACR adapter must be reconciled manually before conversion. Realization adapter selection on `init`, `install`, `realize`, and `check` is unchanged; those adapters write files for agents to read.

See [manual migration](migration-producer.md#manual-migration) for the handoff and receipt upgrade requirements.

## Installation policy

An unversioned GitHub source such as `owner/plugin` requests the `latest` stable release. An explicit suffix such as `@v1.2.3` or `@COMMIT_SHA` requests a fixed dependency. To install a local directory that looks like a GitHub source, use `./owner/plugin` or `file:owner/plugin`. Running `acr install` without a source reconciles dependencies already declared in `agents.yaml`, including refreshing declarations whose requested policy is `latest`.

An invalid dependency source exits `2`. The diagnostic names `github:owner/repository` and says to review the command usage. It does not ask you to file an issue. A bare name keeps the `./NAME` local-directory hint. `acr update SOURCE`, `acr resume SOURCE`, and `acr migrate tessl` with `--map` or `--mapping-file` classify that same invalid source as exit `2`. `acr uninstall SOURCE` does too, and because uninstall also accepts `vendor:workspace/package` its diagnostic names both forms. A valid source that fails while resolving or writing state stays exit `1`. A canonical `vendor:` source on install, update, or resume stays the read-only vendored-dependency refusal.

The resolver records the requested policy separately from the immutable release, commit, and content hash selected for the lockfile. A successful non-dry-run install also persists the selected `--freshness` value; when no value has been stored or supplied, it persists `install`.

`acr install SOURCE@VERSION --if-missing` supports setup helpers that must preserve an existing dependency's request, rollback hold and locked resolution. It resolves missing state through the existing policy and adds a declaration only if absent. It requires an explicit source and cannot combine with `--hold` or `--pin`. Existing pins and holds are never replaced by the supplied fallback version.

## Rollback holds

Installing an explicit reference that does not move a `latest` dependency forward is a rollback, and it needs a choice. Without one, `acr install SOURCE@REF` exits `2` with the code `downgrade_choice_required` and names both flags:

1. `--hold` keeps `requested: latest` and records a temporary rollback: the known-good pin plus the rejected release, which becomes the resume barrier.
2. `--pin` replaces `latest` with a permanent pin and removes any hold. This is the only sanctioned hold-to-pin conversion.

On a terminal, passing neither asks the same choice as a three-option question with cancel as its third option and no default; see [setup policy](#setup-policy). Everywhere else — `--json`, `--non-interactive`, a non-terminal stdin — passing neither is cancel's non-interactive form. The flags are mutually exclusive and require an explicit `SOURCE@VERSION`.

While a hold stands, `acr install`, `acr update`, and the session-start `install` policy all preserve the held release and never reinstall the rejected one. Both flags then accept only a reference proven not to move the held resolution forward: the reference the lock already resolves, or a semver-older tag. A newer or unorderable reference is refused and names `acr resume`, because a held dependency moves forward through no other path.

`acr resume SOURCE` is the only command that resumes `latest`: it deletes the hold from both files, resolves `latest` again, and writes through the same transaction as install. `--dry-run` reports the resolution it would write without touching any file. `acr install SOURCE@REF --pin` also ends a hold, by leaving `latest` behind for a permanent pin rather than returning to it.

`acr list` marks a held row as `SOURCE@latest [held PIN, barrier REJECTED] -> COMMIT`. `acr outdated` classifies every row as `update`, `held`, or `beyond-barrier`; only `beyond-barrier` rows carry a `resumeCommand`. A `held` steady state is reported when you run the command and stays silent at session start, where a `dependency_hold_resumable` notice appears only once a stable release newer than the barrier exists.

Rollback semantics and the `agents.yaml` shape are documented in [dependency declarations](dependencies.md#rollback-holds).

## Validation

`acr validate [PACKAGE_DIR]` checks the authored manifest, artifact paths, skill support files and distribution inventory without credentials, network calls or writes. It needs no Git: with no repository around `PACKAGE_DIR`, a bare repository, or no `git` executable it lists the whole directory. When `PACKAGE_DIR` is inside a Git work tree it runs the read-only `git --no-replace-objects rev-parse --is-inside-work-tree` and `git --no-replace-objects --literal-pathspecs ls-files -z --cached --others --exclude-standard -- <declaration>`, and any other Git failure is reported as `git_access_failed`. Interrupting validation or publication cancels that Git command, signals only helpers that remain in its process group, and returns the cancellation instead of `git_access_failed`, including when the cancellation arrives after Git has exited while a helper still holds the pipes. A command that has already exited successfully still returns the output it wrote when the caller has not canceled; that wait stays inside the drain bound. The exception is a Git warning that it could not read a directory, ignore file or tracked file, such as `warning: could not open directory '<path>/': Permission denied` or `<path>: Permission denied`: the listing is incomplete, so the command reports `git_access_failed` with that line and read-access advice instead of its output. Other stderr text does not change the result. This way files Git ignores, such as `__pycache__/*.pyc`, are left out of the inventory the way `acr publish` leaves them out; see [Published files](package-manifest.md#published-files). An omitted `PACKAGE_DIR` uses the current directory unless `--project` selects a different directory. See [Validation path resolution](#validation-path-resolution). JSON reports `valid`, `name`, `version` and the sorted `files`; invalid input exits `1`. Validation does not supply a review score or perform publication.

If you pass a file such as `agent-plugin.yaml`, validation exits 1 and asks for the package directory containing the manifest. For compatibility, `--json` keeps the historical `git_access_failed` code for this input. The directory check happens before Git runs.

For missing declarations, the terminal shows examples and `--json` returns each code, manifest field, path and message in `result.issues` on stderr.

### Validation path resolution

Validation resolves a relative `PATH` (default `.`) against `--project`; a relative project is resolved from the process working directory. After the project access check, an absolute `PATH` selects the package independently of `--project`. With neither argument, validation uses the working directory. For example, `acr validate nested --project ../producer` validates `../producer/nested`.

## Bundled agent skill

`acr skill show` prints the route-first `SKILL.md`. `acr skill show reference` prints the complete CLI reference rendered from ACR's help definitions. The native Windows build supports only `acr skill show`; setup, status, and remove return `not_implemented` there.

On macOS and Linux, `acr skill setup`, `status`, and `remove` default to user scope and select agents detected on the machine. Pass `--project` to use the current directory, as `acr list` and `acr check` do, and its `agents.yaml` selection. A symlinked or invalid `agents.yaml` is refused. Only a project without `agents.yaml` uses machine detection. Repeated `--agent NAME` flags override that selection. Codex, Copilot, and Antigravity share one user copy in `~/.agents/skills/acr` by default. Setting `CODEX_HOME` selects `$CODEX_HOME/skills/acr` for Codex, and `CLAUDE_CONFIG_DIR` selects `$CLAUDE_CONFIG_DIR/skills/acr` for Claude Code. An agent whose user skill directory cannot be determined is skipped with a notice.

User-scope commands follow a symlinked agent configuration directory, such as `~/.claude` linked to a dotfiles checkout. All three commands use the link target. Setup, status and remove report personal symlinks inside the skill directory as kept and leave their targets alone. If permissions prevent listing a personal directory, all three commands keep it and report its path once as `kept (unreadable)` (`action: keep` and `unreadable: true` in JSON). Symlinks at managed paths are refused. A symlinked receipt blocks that destination with exit 4. Other selected destinations are still processed. Project-scope commands stay within the project directory.

Setup stages new files beside the skill. It publishes a new installation in one rename. For an existing skill it updates the reference first, then the entry point and finally the receipt. Remove deletes verified files in the same order and removes only empty directories it owns. Personal files stay at their original paths throughout. Setup, status and remove clean up abandoned staging copies under the skill directory lock. Dry runs preserve and report them. Adding a missing file to an existing skill requires a filesystem that supports exclusive rename.

If interrupted, retry with the same CLI version. Setup lists files it will adopt and refreshes their receipt when they match the running bundle byte for byte. Other mismatches stay in place as possible edits. Status recommends setup only when its file plan would make a change. For example, if the receipt is missing, the entry point has personal edits and the reference is empty, status lists both files as kept. Remove never updates a stale receipt to claim a file. Setup stages independent copies under `.acr-skill-stage-v1-<nonce>/new-<nonce>/` and publishes them by rename. Setup, status and remove report each retained staging directory once with `skill_stage_kept` so you can recover personal files.

Preview a project install for Codex:

```console
$ acr skill setup --project --agent codex --dry-run
# fixture: bare
# exit: 0
codex: Would install (PROJECT/.codex/skills/acr) — Would create ./, references/ — Would write .acr-skill-hashes, SKILL.md, references/cli.md
Nothing was written.
```

Setup installs missing files alongside personal files, including when called with `--force`. Without a receipt, setup and remove recognize each bundled file by an exact match with the current bundle or a known release shipped before receipts. A locally chosen `acr-version` does not establish ownership. Setup adopts matching files. Remove deletes them directly. Interactive setup lists each edited ACR entry point with a short diff summary and asks once whether to replace them all. Enter keeps the edits. Ctrl-C at the question exits 2 with `setup_cancelled` before applying setup changes. Dry runs, JSON output and piped input keep edits by default and report the scoped command with `--replace-edited` to replace the entry point. Setup still installs the other bundled files when the entry point is usable. If a personal entry or an empty `SKILL.md` prevents a usable installation, setup reports the conflict, installs at the other safe destinations and exits 4. Status reports `current` when both installed files match the running bundle and their receipt. An interrupted installation without a receipt reports `incomplete` with the scoped setup command. Remove reports `partially removed` when it removes files and keeps the entry point.

The bundled skill lifecycle in `internal/setupapp` owns `.acr-skill-hashes`. Setup records SHA-256 hashes for files it wrote or adopted. Setup and remove compare the live bytes with that record before automatically replacing or removing a file. Explicit replacement of an edited entry point verifies its inspected bytes before writing. Remove keeps the validated receipt while a bundled file is kept, so repeated removal preserves edits. Otherwise it deletes the receipt. A directory is eligible for removal only when setup recorded creating that same directory and all its entries are eligible for removal. Pre-existing and unidentifiable directories stay in place. Preview either operation with `--dry-run`. Directory paths in the inventory end in `/`, and `./` names the skill directory.

The receipt has six LF-terminated lines. The header is `ACR skill hashes schema_version=2`. The next four lines hold lowercase hexadecimal SHA-256 hashes for `SKILL.md`, `references/cli.md`, the skill directory identity and the `references/` directory identity, respectively. Directory identity uses the device, inode and birth timestamp. A dash means ownership is unknown. The final line is the SHA-256 of all preceding lines including line endings. On setup, a valid version 1 receipt migrates to version 2 even when both files are current. Its two file hashes carry forward, with dashes for pre-existing directories. A malformed or unsupported receipt grants no ownership and is kept.

Text output groups agents that share a skill directory on one line. With `--json`, `result.agents[]` reports each agent's status and file actions relative to its skill directory. Skill conflicts return these results and a remedy on stderr with `error.code` set to `skill_conflict`. Setup without a selected agent exits 4 with `no_skill_agent`. Successful JSON results use stdout. Operational failures report the failed agent and preceding outcomes.

## Skill quality

Omit `PATH` to select all skills in the current project, or set
`--project PATH` to select another project directory. A root
`agent-plugin.yaml` supplies the skill inventory via `artifacts.skills`.
Without it, ACR finds `SKILL.md` recursively, skipping hidden directories,
`node_modules`, `vendor`, `build`, `dist`, and symlinked directories.
Results are ordered by project-relative skill path. An unreadable or invalid
manifest is an error, not a reason to search the filesystem instead.

Supply a `SKILL.md` or its containing directory to select just one skill.
Relative paths resolve against the project directory. Each skill requires a
regular, non-symlink UTF-8 `SKILL.md` of at most 256 KiB. Neither command
validates a package or makes a publication decision.

```console
$ acr lint --max-lines 40
# fixture: skill-quality
# exit: 0
SKILL            STATUS
"demo/SKILL.md"  ok
```

Lint checks YAML frontmatter, including duplicate or non-string mapping keys,
the 1–64 character lowercase hyphenated name matching the skill directory,
and the nonempty description of at most 1,024 characters. It checks the shapes
of `compatibility`, `license`, `metadata`, and `allowed-tools` if declared.
Extension fields are informational. A declared `script` gets a relative-path
and regular-file check. No script is read or executed. Set `--max-lines N` to
check the whole file against a positive line budget. There is no default line
budget.

Lint checks inline Markdown links relative to the skill directory. It skips
external URLs, absolute paths, images, and reference-style links.
Fragments and queries are not checked. With no `--root`, link targets outside the
skill directory are reported as `not_checked`. Set `--root PATH` to the package
root to inspect shared files within that boundary. Lint does not follow
symlinks out of the boundary. A missing in-scope target is an error.

Lint also checks inline code spans containing only a literal path such as
`scripts/check.sh` or `./references/guide.md`. It looks in the skill directory
and then at the package root (`--root`, defaulting to the project directory).
A path missing from both now produces `missing_reference`, so previously
passing skills can fail. Use `scripts/` or `references/` with an optional leading `./`.
Each component can contain letters, digits and `_ . + @ -`. Lint skips
ellipsis components (`...`), commands, whitespace, placeholders, globs and
fenced code blocks.

The `--json` result for one skill contains `lines` and the findings, each with
`level`, `code`, `detail`, and `line`. Any lint error or unreadable skill
exits 1. Informational and unchecked findings alone exit 0.

For missing inline paths, `detail` starts with the original path followed by
` (checked skill folder … and package root …)`. Scripts can take the text
before the first space to recover the path.

Lint lists each file once when there are findings. A field's line points into
the skill frontmatter. Missing fields point to the opening delimiter. Clean
lint runs and scored reviews show a table. Failed runs print to stderr.
With `--json`, project runs return a
`skills` array with each skill's `path`, its `result` when available, and an
`error` when it fails. A failed skill does not discard the other results.
Successful JSON runs write to stdout. On failure the error envelope includes
the available results on stderr. An empty project returns an empty list.

Run `acr review` to list installed review CLIs. Use any listed agent,
for example `acr review demo/SKILL.md --runner cursor --json`. Omit the
path to score up to 100 project skills. If discovery finds more, ACR asks
you to pass a skill path before starting a session. If the agent itself
fails, for example on login, quota, model or isolation, ACR starts no further
reviews. It keeps completed scores and lists each skipped skill. A timeout, a tool
call or an unusable answer affects one skill, and the next one still runs.

Listing runners only looks up unambiguous CLI names on absolute PATH entries.
If Cursor is installed as just `agent`, use `--runner cursor` explicitly.
ACR then checks `agent --help` for Cursor's identity before sending the skill.
Discovery keeps the selected skill in the suggested command. Explicit reviews
show progress on interactive stderr in text mode.

| Runner | Native review mode |
| --- | --- |
| `claude-code` (alias `claude`) | Restricted print mode with empty tool and MCP inventories, settings disabled and session persistence off. |
| `codex` | Ephemeral execution with a read-only workspace and command networking disabled. |
| `cursor` | Ask mode with the sandbox requested. ACR trusts its temporary workspace and removes the trust marker on return. |
| `antigravity` | Plan mode with terminal sandboxing and permission denials. |
| `grok` | Single turn with tool restrictions, sandboxing and cross-session memory disabled. |
| `copilot` | Piped prompt with tool restrictions, shell sandboxing and session sync off. |

ACR sends one review prompt per skill with the [v6 rubric](../internal/skillquality/rubric-v6.md),
numbered lines, section starts and response schema. ACR checks the answer locally.
If the scored fields and citations pass, it returns the scores and names any ignored
properties on one line and in the JSON array `ignored_extra_properties`.
A missing required answer, duplicate field, invalid verdict or conflicting section
verdicts fail validation. When the native CLI reports an error or retry, ACR
discards the previous answer. The successful attempt must supply its own answer.
Reported tool, permission, subagent or hook activity takes precedence over runner
errors. Token accounting alone leaves the review eligible for scoring. At exit 0,
only stream events can identify a runner failure. At a nonzero exit, a login,
quota or model diagnosis from the stream or stderr takes precedence over a parse
error. Otherwise ACR reports the parse error with the exit status and CLI
compatibility advice. Only an explicit rerun sends another review prompt.

The native CLI controls network attempts within that session, so one ACR request
can incur usage from multiple attempts. Claude Code can retry failed API requests,
and Codex can retry HTTP requests or interrupted streams.
[Claude Code gateway behavior](https://code.claude.com/docs/en/llm-gateway-protocol) · [Codex provider settings](https://developers.openai.com/codex/config-reference/)

Cursor can reconnect and resume a stream. Copilot can retry eligible rate limits
in auto mode when configured. Grok and Antigravity can re-prompt in native
schema mode, which ACR leaves off. Cursor, Copilot, Grok and Antigravity keep
the session in local history. [Cursor reconnect events](https://forum.cursor.com/t/tool-call-completed-event-lost-after-connection-reconnect-in-stream-json-mode/157593) · [Copilot settings](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-config-dir-reference) · [Grok retry handling](https://github.com/xai-org/grok-build/blob/main/crates/codegen/xai-grok-shell/src/session/acp_session_impl/turn.rs#L3729-L3758) · [Antigravity changelog](https://antigravity.google/docs/changelog/)

Use `--model NAME` with an explicit runner. Omit it to use the native default. Quote bracketed aliases such as
`'sonnet[1m]'`. Names may contain up to 100 bytes, with no whitespace, control
characters or leading hyphen.

For a scripted gate, pin the ACR version, runner and model. Read the four
scores under `result.dimensions`. Each dimension has a `score` (0–4), a
`reason` and a one-based source `line` or `null`. ACR computes the total
out of 16. An unscored dimension makes both its score and the total `null`.

| Dimension | What the score measures |
| --- | --- |
| Description | Can a reader select this skill for the right job? ACR counts consecutive “yes” answers about its subject, job, activation and distinct scope in `checks.description`. |
| Structure | The model rates how easily a reader can locate the procedure, its branches and supporting detail. |
| Clarity | Can a reader tell when to act, what to do and when each main step is done? ACR computes the score from `checks.workflow`. No identifiable steps scores 0. A “no” on every step scores 1, and a “no” on some steps scores 2. If all steps are answerable, any implied answer scores 3 and all direct answers score 4. |
| Concision | Can the reader find and follow the instructions, and does the wording earn its place? ACR computes the score from `checks.concision`. Unreadable prose scores 0 and unfocused prose scores 1. Otherwise, unneeded sections totaling at least 10% of nonblank lines score 2. A smaller positive share or a wordy passage scores 3. With neither, the score is 4. |

Each unneeded section has a citation and advice, including small sections
below the 10% threshold. Rare-case findings in `ambiguities` are advice.
Their severity does not enter the score. Each finding includes the competing
actions, cited source lines and a suggested clarification. `highest_value_change`
gives the most useful edit or `null`.

`rubric_version` identifies the rubric (currently `"v6"`). V6 counts work delegated to a
named precheck or helper even when its implementation is outside SKILL.md.
A contradiction in the supplied skill can still lower the affected score.
Compare scores within the same rubric version. `runner` records
the selected spelling. `model` is the reported name, falling back to the
requested model when available for runners other than Codex. For Codex, ACR
reports the model named by the CLI, including a reroute, and omits the field
when the CLI supplies no name. `input_digest` identifies the original
SKILL.md bytes by SHA-256. Model judgments can vary across reviews of the
same text, so read the cited evidence when a score is near your pass mark.

Valid low scores exit 0. Apply your own threshold. Native failures and
five-minute timeouts exit 1 with `review_runner_unavailable`. An unusable
response exits 1 with `review_response_invalid`. On success or failure, JSON
includes the latest `result.usage` and `result.total_cost_usd` the agent
reported. A run that stops early can cost more than it reported. A failed
review can carry accounting alone. For project runs, read `result.skills[].result` and check for
per-skill errors.

## Package evals

`acr eval [PATH] [--run] [--skill NAME] [--runner AGENT] [--repeats N] [--json]`
previews a [package suite](plugin-authoring.md#package-evals) on macOS or Linux.
Use the package checkout, resolved under `--project` like `acr validate`.
A Git-backed preview or run reads the committed package and suite into temporary storage.
Selected files must match the committed bytes (including line endings) and executable modes.
Staged changes and extra files in selected content, including Git-ignored files, require cleanup before a run.
An unpacked package can still be previewed from its local files. Preview checks
PATH for executables and runs offline without starting agents or hooks.

The whole package includes package and skill scenarios. `--skill NAME` selects
one declared skill's scenarios after validating the entire suite. Its comparison
includes that skill and package hooks against an empty baseline. Hooks depending
on other artifacts may fail. Select `--runner` by adapter ID, one of
`claude-code`, `codex`, `cursor`, `antigravity`, `grok` and `copilot`.
ACR accepts `claude` as an alias for `claude-code`. Preview reports whether the selected executable is available. It works with
an absent runner. Human output groups execution risks below the plan.
JSON preserves individual notices.

Each solver uses its CLI’s configured default. For each scenario, ACR passes the first
solver’s reported model ID to every judge with `--model`, across both arms and all
repeats. If that first answer lacks a usable ID, every judge in the scenario uses
the CLI default.
Cursor and Antigravity report CLI constraints through `eval_runner_limits`.
Preview leaves `model` and `judgeModel` null. A run reports the solver and judge separately
in `model` and `judgeModel`. If the two consistent IDs differ, ACR reports
`eval_model_mismatch`. Missing or mixed IDs give null for that role and trigger
`eval_model_unverified`. Either notice lists the distinct IDs per role, with
`unreported` when any call gave none or several. Scores still count.

Each repeat plans a solve and a judge both without and with the package.
Three scenarios at the default three repeats give 36 invocations and up to
270 minutes of agent time, allowing ten minutes per solve and five per judge
plus separate setup and cleanup. `--repeats` accepts 3, 4 or 5. Agent use
draws on your own login. Package code may incur additional costs.
Run `acr eval PATH --run --runner AGENT` with an installed acr binary outside
temporary directories and the Go build cache. Claude Code 2.1.314 or later supports
the required [working-directory write restriction](https://code.claude.com/docs/en/permissions#block-file-tool-reads-and-writes-outside-the-working-directories).

For Codex, export `CODEX_API_KEY` and select `--runner codex`. ACR uses a fresh
home for each solve and judgment. Before spending,
ACR checks the CLI version under the host write limit and runs an offline
`codex sandbox` read of a sample `SKILL.md` without credentials. A failed check
stops the run with `eval_runner_unavailable`.

- On macOS, Codex applies [Seatbelt](https://learn.chatgpt.com/docs/sandboxing)
  to commands itself. The CLI needs its provider connection. ACR’s write limit
  alone would also let commands connect, so ACR leaves the
  [`--dangerously-bypass-approvals-and-sandbox` option](https://learn.chatgpt.com/docs/developer-commands?surface=cli#global-flags)
  off. The preflight also requires denial of a sample write and a parent
  directory listing. Solver and judge commands can read only their own workspace
  and [minimal runtime paths](https://learn.chatgpt.com/docs/permissions).
  Neither can write files, use the network or read the other workspace or your
  home files. The CLI itself runs outside that command sandbox.
- On Linux, ACR runs Codex under bubblewrap, including the offline sandbox read.
  Codex also denies command writes and networking. Solver commands can read
  the workspace and minimal runtime paths. Judge commands get workspace reads only.

The solver returns its answer as text. The judge receives the evidence on stdin
in a separate directory without the package.
Treat it as capable of running commands within those limits. ACR requests disabled
shell tools, but Codex 0.180.0 still reports `unified_exec=true`. ACR rejects
reported judge tool activity and model reroutes. The judge has a five-minute
deadline for one prompt. Codex JSONL may omit the model. A successful direct
`cat` of an installed skill descriptor counts as activation. Other reads can leave activation unverified.

Use only trusted packages. On macOS, ACR starts each generated Codex treatment
hook through `codex sandbox`. Hooks can write the solve workspace and read it,
the minimal runtime and `/Library/Developer/CommandLineTools` for Python.
Network access is disabled. Hooks needing other paths or services may fail.
ACR disables hooks for the macOS baseline and judge.

For Grok, export `XAI_API_KEY` and select `--runner grok`. Each solve trusts only its
temporary Git project, uses a fresh Grok home and allows up to ten turns of
read-only tools. ACR removes Grok’s search and dispatch meta-tools from the
solver. The one-turn judge starts without package files. ACR excludes the 24
tools seen in Grok 1.0.122’s offline inventory by name and stops grading if any
tool remains. Both roles use `streaming-messages-json` so ACR can check the
reported skills, tools, MCP servers and model. [Grok headless formats and tool selection](https://github.com/xai-org/grok-build/blob/main/crates/codegen/xai-grok-pager/docs/user-guide/14-headless-mode.md).
It counts a successful skill invocation or descriptor read as activation.
Grok omits skills with `user-invocable: false` from its inventory. A package
can include hidden helpers. A scenario targeting a hidden skill stops before
the first solve. Check the installed Grok version and project trust if a
visible skill is missing.

All six runners use ten-minute solve and five-minute judge deadlines.
Only Claude Code and Grok enforce a ten-turn solve limit. ACR sets no spending limit.
A per-prompt timeout or a recognized turn or context limit excludes that pair
and allows later repeats. Account failures and unclassified errors stop further launches. The
runner classifies failures before redaction. In text, JSON and errors, ACR
removes configured provider keys and withholds the rest of a native diagnostic
from the first credential marker, including continuation lines. Other private
text can still appear before a marker or in unmarked output.

Preview and execution in a checkout use the same literal Git blobs at local
HEAD. Commit package and suite changes before either command. Claude’s judge requests zero built-in tools and accepts only a session reporting empty tool and MCP inventories. Each Claude solve starts
in a fresh Git checkout. ACR realizes the selected artifacts through the native Claude adapter
for the with-package arm. Both solves use the same task, low effort, a ten-turn
cap and the native approval policy. Shell, MCP and edits to agent configuration
are denied. macOS uses `/usr/bin/sandbox-exec` and Linux uses
`/usr/bin/bwrap` (bubblewrap with PID and mount namespaces). Agent commands cannot
write files outside their invocation’s scratch directory.
For every agent except Codex, this limit covers writes only. A command that the
agent’s own tool rules allow can read other files and use the network.
Trusted package hooks also have this write limit and may receive credentials.
Hooks and their children running outside the agent’s supervised process group can survive completion or cancellation, even if a child never detaches itself.

For GitHub Copilot, use `acr eval PATH --run --runner copilot` with Copilot CLI
1.0.129 or later and a token in `COPILOT_GITHUB_TOKEN`, `GH_TOKEN` or `GITHUB_TOKEN`.
Each prompt gets a fresh home.
The CLI parser preserves the judge’s empty tool allowlist. ACR rejects reported
judge tool requests or executions. Copilot’s final model-visible inventory
has not been observed offline. ACR stops if Copilot fails to confirm the package skills.

For Cursor, select `--runner cursor` and export `CURSOR_API_KEY`. The solver uses the CLI's
configured model in a private home. Cursor exposes no effort flag. The Ask judge receives the same
evidence once on stdin in an empty workspace. It can read files.
Cursor runs with its native sandbox disabled under the host write limit. Its judge can
read outside the evidence workspace. An evidence-only host read policy would also
have to admit the installed launcher, its Node runtime, modules and system files.
Activation requires a completed successful read of a package skill descriptor.

For Antigravity, select `--runner antigravity` and export `GEMINI_API_KEY`. ACR enables
the Gemini provider inside each temporary CLI home. Both roles run
with low effort and an embedded server. The solver can read package files. The judge denies
file, command, URL and MCP actions through its permission settings and rejects reported tool or subagent activity. Its parser accepts those settings, but does not report the effective tool inventory. [Antigravity CLI permissions](https://antigravity.google/docs/permissions/?tab=cli). A native
`WAITING` result excludes that pair. An unclassified failure stops the suite on that call.
The partial report includes bounded CLI error text with the supplied key and recognizable
credentials removed. [Antigravity headless protocol](https://antigravity.google/docs/cli/headless/)
and [API-key authentication](https://antigravity.google/docs/install/).

A fresh judge grades each final answer and its new text files
using only the task and rubric. Keep secrets out of answers. Each scenario reports
weighted scores, signed criterion lift and which package skills activated. A
handoff reaching the expected skill counts as activation. A routing miss annotates
the grade. ACR emits `eval_activation_unverified` when a package run lacks
evidence of the target skill, or of any package skill for an untargeted scenario.

Before the first solve, stderr shows the call count, time limit and whether ACR will save scores.
One stderr line per call identifies the scenario, repeat, arm and role, including
with `--json`. On failure the last stderr line in JSON mode is the error envelope.
Preview `invocations` counts planned calls. A run reports calls started in `invocations`
and the original budget in `plannedInvocations`. Each scenario gives `completePairs` out of `plannedPairs`.
Only complete pairs contribute to the score and criterion rates. The run report's
`results` gives the absolute `path`, `status` (`written` or `unchanged`) and `reason`.
A single-skill run leaves the package file unchanged. An invalid judge verdict
stops the command and the JSON error includes the partial report. Calibrate the
judge against human grades before using scores for curation.

| Runner | Model and activation reported by ACR | What a paid run can establish for the installed CLI |
| --- | --- | --- |
| `claude-code` | Assistant model or session fallback. Completed native `Skill` calls. | Login, discovered skills and the skill call emitted for this task. |
| `codex` | Model from JSONL events when present, otherwise null. A completed direct read of the installed descriptor. | Model access, project trust and whether a real solve emits the recognized read. |
| `cursor` | Consistent model from init or assistant events. Completed successful `readToolCall` on the descriptor. | Account model, native discovery, read-event shape and an Ask verdict on the supplied evidence. |
| `antigravity` | Model from init when present, otherwise null. Completed successful descriptor read in the shared tree or the companion tree used by root rules. | Gemini key access, model-field presence, skill read steps and a verdict with judge tools denied. |
| `grok` | Assistant model or session fallback. A successful skill invocation or descriptor read. | Project trust, model access and the skill inventory that the installed CLI emits. |
| `copilot` | Consistent model from assistant or usage events. Native invocation of a loaded package skill. | Token access and which model, skill inventory and invocation events reach CLI JSONL. |

### Offline runner checks

These checks used the installed macOS binaries with networking denied. The parser received the arguments captured from each runner, in order, for baseline solve, treatment solve and judge. In the hook check, the registered treatment command wrote a file. The baseline and judge had neither the registration nor the project marker. Failure and event checks replayed native messages through ACR.

| Agent and CLI version | Solve and judge arguments | Startup under the macOS write limit | Package hook in treatment only | Account and unknown failures stop on first call | Normal events and hidden skills |
| --- | --- | --- | --- | --- | --- |
| Claude Code 2.1.352 | Proven. Parser reached an appended invalid option in both roles. | Proven for parser startup. Inference startup unproven. | Proven for the registered Stop command. | Proven for rejected quota, a terminal error and redacted credentials. | Proven for a limit warning, a trailing idle event and an omitted manual skill. |
| Codex 0.180.0 | Proven with `exec --help` after the full argument list. | Both native profiles read a fixture and denied outside reads, file writes and loopback connections. | The sandboxed Stop command wrote an answer and could not write outside the solve. | Proven for spend limits, malformed streams and redacted stderr. | Proven for plan updates and an installed hidden helper beside the target. |
| Cursor 2026.12.23-045d656 | Proven with `about --format json`. | Proven for `about` with native sandboxing disabled. | Proven for the registered stop command. | Proven for a string-valued rate-limit error and redacted stderr. | Proven for usage events and a hidden helper absent from activation evidence. |
| Antigravity 1.6.6 | Proven. The parser rejected only the appended invalid option. | Proven for parser startup without the optional terminal sandbox. Embedded server startup unproven. | Proven for the Stop command launched from `.agent`. | Proven for quota in a waiting result and a redacted unknown error. | Proven for response steps and a hidden helper beside the target skill. |
| Grok 1.0.122 | Proven with help and offline `inspect --json`. | Proven for inspection with native sandboxing off. | Proven for the registered Stop command. | Proven for team throttling, authentication, unknown events and redacted stderr. | Proven for an omitted hidden helper. A scenario targeting one is refused before launch. |
| Copilot 1.0.129 | Proven with `skill list` following both argument lists. | Proven for native skill inspection inside each discovery root. | Proven for the registered agentStop command. | Proven for HTTP 429, quota, an unknown exit and a redacted session error. | Proven for hidden-skill listing, directory and descriptor paths, and builtin skill activity. |

A live Claude Code check used `claude-opus-5-6` for both roles. All three
package solves used the skill. Both arms diagnosed the panic every time.
The skill’s required label accounted for the entire difference between 2/3
and 3/3. This example demonstrates how an eval detects a project convention.
Fake CLIs verify the model arguments for all six runners. Linux bubblewrap was cross-vetted only.

From the ACR checkout, choose one command to check its runner on the single
`empty-slice` scenario. It scores the panic diagnosis and the project’s required
review label separately. The task omits the label so the second criterion tests
whether the reviewer applied the skill’s house rule. Lift can vary.

| Runner | Smallest paid check | Planned CLI calls |
| --- | --- | --- |
| `claude-code` | `acr eval examples/complete --skill review-change --runner claude-code --repeats 3 --run --json` | 12 |
| `codex` | `acr eval examples/complete --skill review-change --runner codex --repeats 3 --run --json` | 12 |
| `cursor` | `acr eval examples/complete --skill review-change --runner cursor --repeats 3 --run --json` | 12 |
| `antigravity` | `acr eval examples/complete --skill review-change --runner antigravity --repeats 3 --run --json` | 12 |
| `grok` | `acr eval examples/complete --skill review-change --runner grok --repeats 3 --run --json` | 12 |
| `copilot` | `acr eval examples/complete --skill review-change --runner copilot --repeats 3 --run --json` | 12 |

A complete run launches **12 paid CLI invocations** (three repeats × two arms × solve and judge).
The six runs together launch 72. Check for three complete pairs, both role model fields,
and `review-change` in the treatment activation evidence when the CLI observes it.
A successful grade alone does not establish skill activation. The filtered check
returns the report without publishing a results file. Provider request counts inside
each CLI invocation can vary. A successful run cannot reproduce every account failure.

After a graded whole-package run, ACR writes author-reported scores to `results.json` in the
suite directory (default `evals/results.json`). Preview and execution check the suite path and whole-package results file before any agent starts.
The eval package owns this file and sets `schema_version` to 1. Its `content_hash` matches
the tested package’s `contentHash` in release metadata and `acr publish --dry-run --json`.
Each entry in `agents` identifies the runner, solver model, ACR version,
and UTC run date. An unknown, mixed or private model identifier is null.
Each scenario and the agent’s total report weighted points with the package (`score`) and
without it (`baseline_score`) against the same `max_score`. A filtered run returns its own report. A whole-package run replaces the selected
agent’s row. The `scenario_hash` covers the sorted scenario IDs and the bytes of
each `task.md` and `criteria.json`. ACR keeps other agents’ rows across commits
only when both hashes match. If either hash differs or is missing, the report
names the agents whose scores ACR dropped and explains why.
Authors can commit the results before tagging a release. The suite is outside the package hash and release archive. See the [JSON contract](compatibility.md#eval-preview).

Only execute packages you trust. Native approval settings may further restrict solver edits.
The judge receives eligible new answer files, including files hooks write.
Keep secrets out of those files.

## Publishing

`acr publish [PATH]` validates `agent-plugin.yaml`, requires a clean Git worktree with exactly one version-matching tag at `HEAD`, selects files from the resolved tagged commit's tree and builds release assets from blob object IDs, realizes the resulting archive through every supported adapter, and verifies the remote tag before creating a GitHub Release. Omitted `PATH` or `.` selects `--project` (the current directory by default); a relative `PATH` resolves under that project. A relative `--project` resolves from the current directory. After the project access check, an absolute `PATH` selects the package independently of the project. Dry-run and publication use the same selection. Declarations must match Git's selected path bytes exactly; local validation may succeed through filesystem aliases while publication refuses a mismatch. Committed manifest bytes stay unchanged. The shared Git runner disables replacement objects for validation and publication, including identity, tree selection and blob reads.

`--dry-run` executes validation, archive construction, adapter realization, and the remote immutability probes without creating, deleting, or uploading a release. `--json` returns the planned tag, commit, content hash, and three asset names in the normal success envelope.

After publishing, follow the printed GitHub release link to check the assets. If a tag already has a release, verify that release before choosing another version.

Publisher refusals use exit code `1`. Stable error codes include:

| Code | Meaning |
| --- | --- |
| `no_publishable_tag` | `HEAD` has no tag |
| `dirty_worktree` | The Git worktree has uncommitted or untracked changes |
| `git_access_failed` | Git is unavailable, a Git command fails, Git warns it could not read a directory, ignore file or tracked file, output is malformed, or a selected blob is missing or corrupt; grant read access to the named path, or inspect repository access/integrity. For `validate` with a file argument, pass its parent directory |
| `unpublishable_path` | A required declaration is absent from the committed tree, differs byte for byte from Git's selected spelling, or a selected entry has an unsupported mode; spelling mismatches show escaped names and require correcting `agent-plugin.yaml`, committing and retagging |
| `ambiguous_tag` | More than one tag points at `HEAD` |
| `tag_version_mismatch` | The tag does not equal the manifest version with one optional leading `v` |
| `adapter_realization_failed` | The archive does not realize idempotently through every supported adapter |
| `release_already_exists` | A visible release already owns the immutable version |
| `tag_commit_mismatch` | The pushed tag points at a different commit |
| `tag_not_pushed` | GitHub does not have the local version tag |
| `foreign_draft_release` | A same-tag draft contains an asset not owned by ACR |
| `release_upload_failed` | Draft creation, upload verification, or publication failed |

See [Publishing packages](publishing.md) for archive normalization, release assets, draft recovery, and the reusable workflow.

## Setup policy

`acr init`, and the first `acr install SOURCE` of a project that has no `agents.yaml`, select the agents to realize for and one session-start freshness policy:

1. `install` reconciles dependencies declared as `latest` and is the default.
2. `outdated` checks for updates.
3. `none` installs no freshness hook.

Only `install` with tracking disabled ignores `.agents/registry.lock`. See [Committing the lockfile](dependencies.md#committing-the-lockfile).

An agent is detected when the project tree shows evidence of it or when it is installed on the machine. Installed means one of its CLIs resolves on `PATH` or its configuration directory exists in the home directory:

| Agent | CLI on `PATH` | Home directory |
| --- | --- | --- |
| `claude-code` | `claude` | `~/.claude` |
| `codex` | `codex` | `~/.codex` |
| `cursor` | `cursor-agent` or `cursor` | `~/.cursor` |
| `antigravity` | `agy` or `antigravity` | `~/.gemini/antigravity` |
| `grok` | `grok` | `~/.grok` |
| `copilot` | `copilot` | `~/.copilot` |

The machine check only looks, and it cannot fail setup: a home directory that is unknown or unreadable is no evidence. A project that holds only Codex files on a machine that also has Claude Code therefore selects both.

On a project with no `agents.yaml`, setup preselects compatible agents detected in the project or installed on the machine. First install checks the verified manifest for the default selection, a prompt answer, named agents and `--agent all`. Setup reopens the agent prompt for incompatible selections such as two skill trees visible to Grok. Without a terminal it exits 2 and prints a compatible install command. When Antigravity needs a delivery agent or shares a rule host with Cursor, the capability preflight offers the verified alternatives. An unresolved choice exits 4 before either state file is written. Session-start advice uses manifests verified during that run. Standalone init and advice from a run that did not read the packages assume packages may ship skills or rules.

- For a hook-only package, first install can preselect Grok with both Claude Code and Cursor. For a package with skills, setup leaves Grok out if it would read two of `.claude/skills`, `.cursor/skills` and the shared `.agents/skills`. If the project already uses Grok, setup prefers to leave out the newly detected companion that would add the second copy.
- `grok` is left out when the project's instruction files put package rules in a file Grok does not load exactly once, such as a Codex project whose rules land in `AGENTS.override.md`. If the project shows Grok and only the machine shows Codex, setup leaves out Codex instead.
- `copilot` is left out when the project would expose two package rule hosts, or an unreadable rule host. The selection follows the same layout checks as realization. [Copilot adapter](adapters.md#copilot)
- `antigravity` can be preselected for a hook-only package. Antigravity loads package skills only with `sharedSkills: true`, which ACR enables when a selected plugin ships skills, and package rules only from a root `AGENTS.md` that Codex or Claude Code realizes.
- `cursor` is left out beside an `antigravity` and rule host the project tree shows, because Cursor would load the package rules in `AGENTS.md` a second time from `.cursor/rules`.

Setup reconsiders Cursor if it leaves out Antigravity. It also checks preserved root `AGENTS.md` content for Antigravity's 24,000-byte rule limit and inline includes. Realization checks the final content after it renders the package rules.

Setup prefers agents the project tree shows when the instruction hosts and Grok skill directories allow it. A project whose tree shows both Grok and Claude Code keeps both when their rule host is compatible.

The question still lists a withheld agent, unselected, with the reason. A selection that omits it reports the `detected_agent_not_selected` notice with the reason and an `acr init --agent` command that selects it together with the agents realization accepts beside it. `--agent` replaces the selection, so the notice says which agents that command leaves out and what else the layout needs, such as a root instruction host. The command is printed only when that whole selection, with the layout change, has no conflict left by the same rules. Otherwise the notice says realization would refuse it in this project layout and gives the reason instead of a command: `antigravity` detected alone still has no `codex` or `claude-code` to host its rules.

On a project that already has one, the stored `agents` selection is pre-selected and detection only contributes candidates: a detected agent that is not stored is offered unselected, and a stored agent detection misses stays selected. An unchanged selection leaves the selection as stored. Absence of `agents.yaml`, not an empty `agents` list, triggers the first-install questions, so a project that deliberately selected nothing is never re-asked.

Explicit `acr init` can also copy project prose from tracked root instruction hosts into `AGENTS.source.md` when `track_realized` is unset in a Git worktree. This runs even with an unchanged agent selection and reports `changed:true` when it creates the source. `--dry-run` previews the migration without writing. Init leaves the hosts and Git index in place and prints the commands to finish the [instruction migration](preservation.md#migrate-project-instructions-to-a-tracked-source). If the layout needs manual migration, init saves the requested selection and prints one `instruction_migration_skipped` notice with the reason and a link to the manual steps. When `AGENTS.source.md` already exists, init skips migration silently.

For Antigravity and Codex, run `acr init --agent codex --agent antigravity --freshness outdated`. This sets `schemaVersion: 6` in `agents.yaml`. When a locked package ships skills, setup enables `sharedSkills: true`. Run `acr realize` and `acr check`. Root `AGENTS.md` carries package rules, `.agents/skills/` carries shared skills and `.agent/hooks.json` registers Antigravity hooks. Setup detects root or workspace `GEMINI.md`, hook configs and distinctive customization directories. Setup ignores a `.agents`, `.agent`, `_agents` or `_agent` root that is a symlink or not a directory, and a `hooks.json`, `rules`, `workflows` or `skills` entry inside a real root that is a symlink or the wrong file type, without following either. Evidence at a real path still selects Antigravity. A path ACR cannot read still stops detection, naming the path and the `--agent` remedy. Root `AGENTS.md` or shared `.agents/skills/` alone leaves Antigravity unselected. [Antigravity discovery](https://antigravity.google/docs/customization-discovery)

Antigravity hooks must join their children before returning. Foreground effects can complete after Antigravity acknowledges cancellation, and cleanup cannot undo completed effects. Keep hooks that require zero effects after acknowledgment out of deployment until Antigravity provides a usable cancellation notification and a native replay confirms cleanup. [Antigravity hook runtime](adapters.md#hook-delivery)

Repeated `--agent NAME` flags bypass detection. On init they replace the stored selection. On first install they bypass the agent question when the verified package supports the requested selection. `--freshness outdated|install|none` does the same for the policy.

`--agent all` stands for every detected agent on `init`, `install`, `realize`, and `check`. Pass it alone: `all` beside an agent name, or repeated, is refused with exit `2` and the code `usage`. When nothing is detected it is refused with `no_agent_selected`. On `init`, a detected set that conflicts as a whole is refused with exit `2` and the code `usage` before anything is written. That covers project and installed agents alike. Standalone init assumes packages can ship skills. Init allows the shared skill layout ACR can enable for Antigravity. The message gives the reason and, when a conflict-free subset exists, names the agents to pass instead. First install checks the expanded set against the verified package just as it checks named agents. `install` reads `--agent` only on the first install of a SOURCE into a project with no `agents.yaml`; anywhere else it ignores `all`, like an agent name, without running detection. On `realize` and `check` the packages are known, so `all` selects the whole detected set and realization's own refusals decide. There, as with any `--agent` list, it is an override for one invocation and does not rewrite `agents.yaml`.

Except on plain unattended project-wide updates and realizations, after a successful `install`, `update`, `resume`, `uninstall`, `realize`, `check`, `outdated` or `verify`, and after an `acr check` that exits `3` with `realization_changes`, the `installed_agent_not_selected` notice names every installed agent that `agents.yaml` does not select, including when its `agents` list is empty. It gives the `acr init --agent` command that adds the agents realization accepts beside the stored selection, by the same rules and in the stored layout. The command repeats the stored selection because `--agent` replaces it, and includes the project path. The command is printed only when the whole selection it names has no conflict: when the stored selection already conflicts, or an added agent would move package rules to a file a stored agent does not load, the notice says realization would refuse that selection and gives the reason instead. An agent realization would refuse beside the stored selection is named with the reason it is not in that command. `list` never reports it.

In an interactive terminal, `install`, `update`, `uninstall` and `realize` ask whether to add compatible agents before they run. Install and realize carry a yes into their proposed project state and commit it after capability preflight. They stop if the selection proposal is stale. On update or uninstall, ACR writes only the `agents` field of `agents.yaml`, and only if `agents.yaml` is byte-for-byte what ACR read to build the offer and the live instruction files still allow the selection, then realizes the expanded selection in the same run. If anything changed `agents.yaml` while the question waited, ACR keeps that change and prints the live selection with the `acr init --agent` command instead; if the instruction files now make realization refuse the selection, it writes nothing and prints the reason. If it cannot load the project state (`agents.yaml` or the lock; the message names the file), it skips the offer and says so. If the command then fails, `agents.yaml` keeps the added agents and the `selected_agents_not_realized` notice says to run `acr realize` after fixing the error. If the live selection no longer includes every accepted agent by then, or `agents.yaml` cannot be read again, the `selected_agents_changed` notice reports that instead. If the file was deleted while ACR asked, the yes is not written. On no, the notice follows. On a configured project, `install --agent` ignores the override and still asks.

`resume`, `check`, `outdated`, `verify`, dry runs, `--lock-only` runs and `realize --agent` report the notice without asking. `resume` and `--lock-only` stop after writing state. `realize --agent` applies only to the named agents. A pending transaction that may restore `agents.yaml` also leaves the notice without a question, because `acr realize` recovers that transaction first. Unattended plain-text `update` and `realize` leave optional agent coverage to `acr check`. With `--non-interactive` or `--json`, ACR reports coverage without asking. The installed session-start policy sets `SESSION_START_MODE` to `native` or `portable`. During its text update and realize commands, ACR omits routine housekeeping and development-build notices. Explicit checks and JSON retain their diagnostics. Freshness never offers extra agents. Under `--json`, the command appears in the notice message. The notice never changes the exit code and counts only agents installed on the machine.

Selecting no agent is refused with exit `2` and the code `no_agent_selected` in every mode, because an `agents.yaml` that selects no adapter cannot realize anything. A configured project that cannot prompt returns its stored selection before detection runs at all, so a malformed detected agent file cannot fail an `acr init --non-interactive` that has nothing to decide.

Cancelling the agent-selection or freshness question exits `2` with `setup_cancelled`. Cancelling a capability question about delivery agents exits `4` with `unsupported_adapter_capability`. Install, init and realize leave project files untouched on cancellation. Update retains any separate agent addition accepted earlier in the run. Input that ends mid-question is declining: end of input is read before the answer line is parsed, so a preselected agent set or the preselected `install` never stands in for an answer nobody gave, and a partial line without its newline is not a submitted one.

`acr install SOURCE@VERSION` that rolls a `latest` dependency backwards asks whether to record a `--hold` or a `--pin`. The question costs nothing: the install refuses before it resolves anything and before it writes either state file. Declining — an explicit cancel, an empty answer, end of input, or three unparsable answers — exits `2` with the code `downgrade_cancelled` and writes nothing.

`--non-interactive`, `--json`, and a non-terminal stdin all mean no question and the typed refusal instead. Only a terminal is interactive: a pipe, a regular file, `/dev/null`, and a descriptor closed before the process starts — which the Go runtime reopens onto `/dev/null` — are each a non-terminal stdin. Questions are written to stderr and answers are read from stdin, so stdout carries only program output in either format.

## Session-start freshness

For `outdated` and `install`, realization adds one ACR-owned `session-start` hook to every selected native adapter. `none` contributes no hook and removes only the previously owned ACR hook on the next realization. User hooks and Codex `hooks.state` trust data are preserved.

The generated wrapper runs `acr freshness run --project PROJECT --policy <outdated|install>`.
For a manual no-op invocation:

```console
$ acr freshness run --policy none
# fixture: initialized
# exit: 0
```

JSON recovery guidance preserves an explicit project path:

```console
$ acr freshness run --project PROJECT --policy none --json
# fixture: invalid-state
# exit: 0
{"ok":true,"command":"freshness","result":{"notices":[{"code":"freshness_update_failed","message":"Could not read agents.yaml near line 2: did not find expected node content. No project files changed. After fixing the file, check with `acr outdated --project 'PROJECT'`."}],"outdated":[],"policy":"none"}}
```

The hook requires Python 3.9 or later. It starts a detached worker, then prints any saved notice for this project and policy, labelled as an earlier check’s result even if the project has changed. If there was no saved notice, the hook waits up to two seconds for a result. It prints at most one JSON line and exits `0` without prompting.

Only one worker per project and policy runs a check at a time. After 55 seconds it asks ACR to cancel so it can finish cleanup and record the attempt. At 60 seconds it stops a stalled check. If a timeout interrupts an install transaction, run `acr realize` in the project to recover it.

A late result or a notice the host could not read stays available for the next session. Grok ignores this hook’s output, so a Grok session leaves the notice for another agent. A newer notice replaces an undelivered one.

- A full disk loses that result.
- A host that accepts the output and then crashes has received it.

A healthy no-change run and its throttled repeat emit nothing. A throttled failure keeps its failure exit code. JSON includes `throttled: true` and the saved `lastOutcome`. The CLI checks local configuration on every run. Once a configuration failure is repaired, it runs the previously blocked check and replaces the saved outcome. The hook returns notices in `hookSpecificOutput.additionalContext` with the prefix `Session-start status — `. Cursor translates this field to its native reply. Set `ACR_BIN` when the executable is not discoverable as `acr`. The offline retry command uses that executable and preserves the project argument. If GitHub returns the latest release but its tag lookup fails, the notice recommends `outdated` to retry the lookup without downloading an archive.

A direct `acr freshness run` without `--policy` uses the `freshness` value stored in `agents.yaml`, defaulting to `install` when the field is absent. An explicit `--policy` overrides the stored value for that invocation.

`outdated` is read-only and reports newer stable releases only for dependencies declared as `latest`. `install` first reconciles those dependencies, then applies the normal transactional realization path. For Tessl, `install` resolves missing `latest` locks and leaves existing locks for explicit `acr update`. Explicit pins are not advanced by either policy. If hook configuration or realized package content changes, a `restart_required` notice names the affected agents and lists each dependency whose lock moved. A local edit names its directory and the refreshed lock. If locks move without changing native files, a `freshness_updated` notice lists them instead and no restart is needed. JSON results keep every realized agent in `agents` and place only the affected subset in `restartAgents`. `versions` lists the moved dependencies in the form `acr update` uses.

Remote checks are limited to one attempt per project and policy in each 24-hour window. The machine-local record is stored outside the project at `${ACR_STATE_HOME:-<user-cache>/acr}/freshness/<project-key>.json`; the key uses the canonical project path, so different path spellings of one checkout share a timer. A policy change runs immediately. Missing, corrupt, or unsupported state is treated as no prior attempt and rewritten after the run. A future `lastCheckedAt` is not throttled; the next check runs and rewrites it with the current attempt time.

The direct `acr freshness run` command preserves the normal process exit contract: operational, network, authentication, update, state-write, and lock-release failures exit `1`; preservation or ownership conflicts use the [exit-4 contract](#exit-4-refusal-codes); lock contention exits `0`. `--policy none` runs no check and exits `0` even when `agents.yaml` cannot be read, and reports that unreadable project state as a `freshness_update_failed` notice rather than staying silent. The generated wrapper converts all of these outcomes to `0`. A lone busy notice from a successful invocation stays silent, so the next session can check as soon as the project lock is free.

## Development build notice

Dispatched commands normally report one `development_build` notice when `acr version` reports `dev`, a Go pseudo-version, or a SemVer prerelease. This includes dry runs and application errors. `freshness run` always omits the notice. The installed session-start policy also omits it for text `update` and `realize`. Other text commands write the notice to stderr. On success with `--json`, the notice goes to stderr and appears in `result.notices` on stdout. On a JSON application error, the notice appears in `result.notices` of the single error envelope on stderr. Stable builds, help, and version omit this notice.

## Release notice

On a terminal, before a command's own output, `acr` prints one line on stderr when a stable release newer than the running build exists:

```text non-executable
acr 0.2.0 is available (you have 0.1.0). Upgrade: brew upgrade jbaruch/agentic-context-registry/acr
```

The upgrade command matches where this copy of `acr` lives. A binary in a Homebrew keg with a receipt for this project's tap names `brew upgrade jbaruch/agentic-context-registry/acr`. Otherwise, a binary directly inside the directory `go install` writes to — `GOBIN`, else the first `GOPATH` entry's `bin`, else `$HOME/go/bin` — names `go install github.com/jbaruch/agentic-context-registry/cmd/acr@latest`. Both the executable and the selected Go bin directory are resolved through symlinks before comparison. Any other resolved path names the releases page and the verification steps in [Installing acr](install.md). An executable path `acr` cannot resolve gets the two versions and no command. Detection uses only local filesystem evidence and runs no `brew` or `go` process.

At startup `acr` reads `${ACR_STATE_HOME:-<user-cache>/acr}/version/latest.json` without taking the refresh lock or waiting on the network. The first run with an empty cache prints no notice. After the command's output, a refresh can fetch the latest stable GitHub release under a 2-second timeout and update `latest.json` on success.

Cooperating refreshes using the same state directory serialize on the persistent advisory lock `version.lock`. A busy refresh skips the fetch. A usable `attempt.json` from the past 24 hours suppresses another fetch in that directory, even if the previous fetch failed. Separate state directories do not share the throttle. ACR leaves the lock file in place and does not guarantee serialization if it is removed or replaced during a refresh.

A timeout, an unreachable network, or an unusable response leaves `latest.json` untouched. Refresh prints nothing and does not change the command's exit code, so any updated notice appears on a later run.

The notice is never printed, and no refresh runs, when the command carries `--json` or `--non-interactive`, when stdout or stderr is not a terminal, or when `ACR_VERSION_CHECK=off` is set. The check is on by default; `off` is the only value that disables it. `ACR_VERSION_CHECK` is machine-level and separate from the `freshness` policy in `agents.yaml`: that policy governs a project's dependencies and never affects this notice. Only stable releases count, so a pre-release never triggers it. A current build, a build newer than the latest release, a development build, and an unusable cache all print nothing.

`acr` never rewrites its own binary. It names the command; the operator runs it.

## Output contract

Human-readable results are written to stdout. Human-readable notices and diagnostics on stderr may span multiple lines. The first line of a structured notice starts with its code. JSON mode includes notices in `result.notices`. On an application error, the runner includes those notices in the single error envelope on stderr alongside the original `error` object. Progress and diagnostics never contaminate the JSON document. Most commands write one success object to stdout or one error object to stderr. `acr freshness run --json` always writes its completed attempt as one result envelope on stdout. Its `ok` field matches the process exit code unless writing notices to stderr fails, in which case the process exits with operational status (1) after writing the stdout result. Stderr notices describe the fail-open domain outcome.

Package resolution and migration errors in `acr install`, `acr update`, and `acr migrate tessl` escape non-printing characters to prevent untrusted values from injecting line breaks. The message quotes release tags, versions, recorded commits, content hashes, and archive file names. Values longer than 128 bytes display with `...[truncated]`. Consumer validation shows the first issue and a count of any remaining issues. Run `acr validate` on the package to see every issue.

Success envelope:

```json
{"ok":true,"command":"list","result":{}}
```

Error envelope:

```json
{"ok":false,"command":"install","error":{"code":"operation_failed","message":"..."}}
```

The runner prints its default recovery guidance on a separate line. Its link for reporting persistent failures also appears on a separate line. Diagnostics from dependency resolution, manifest validation, realization, adapters, setup, migration, producer conversion, and publishing print each separately supplied remedy on its own line; producer-conversion blocker reasons may still carry an inline remedy before the blocker's remedy line. The `--json` message keeps the same text on one line, joined with `; `.

Producer conversion refusals include `field` on the error object when the named code points at a Tessl field. Errors may also carry a `remedy` field; for example, finalization of an untracked manifest returns `"remedy":"git add tessl.json && git commit"`.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Command, help, or version completed successfully |
| `1` | Operational failure, including producer conversion refusals (`unknown_field`, `unmapped_field`, `agent_widening`, `ambiguous_manifest`, `manifest_conflict`, `unpublishable_content`, and #4 validation codes) |
| `2` | Invalid command, flag, argument, or dependency source |
| `3` | `check` found unapplied changes, or `verify` could not confirm the recorded realization |
| `4` | A refusal listed below |

### Exit-4 refusal codes

| Cause | Error code | Commands |
| --- | --- | --- |
| [Skill](#bundled-agent-skill) receipt symlink | `skill_conflict` | `acr skill setup`, `acr skill status`, `acr skill remove` |
| Conflicting skill files or no selected agent | `skill_conflict`, `no_skill_agent` | `acr skill setup` |
| Managed/unmanaged target conflict | `realization_conflict` | `acr migrate tessl`, `acr realize`, `acr check`, `acr uninstall`, `acr freshness run` |
| Preservation conflict | `realization_conflict` | `acr migrate tessl`, `acr realize`, `acr check`, `acr uninstall`, `acr freshness run` |
| Tessl finalization gate is blocked | `finalization_blocked` | `acr migrate tessl --finalize` |
| Tessl-owned content changed during finalization | `finalization_conflict` | `acr migrate tessl --finalize` |
| Verified vendor content conflicts with the destination | `vendor_collision` | `acr migrate tessl` |
| A realization plan targets a Tessl-owned path | `tessl_owned_target` | `acr migrate tessl`, `acr realize`, `acr check` |
| A package or hook is incompatible with the target OS | `incompatible_package` | `acr realize`, `acr check`, `acr uninstall` |

## Platforms

Project operations are supported on macOS and Linux. WSL uses the Linux build. On native Windows AMD64, `acr install`, `acr check`, `acr realize`, and `acr uninstall` are experimental, outside the 1.0 contract, and limited to the [Codex project subset on local NTFS](realization.md#native-windows-project-subset). For hooks, see the [PowerShell requirements](adapters.md#native-adapters). The release workflow checks the portable Windows AMD64 ZIP with `acr.exe version --json` on a native runner. See [Installing acr](install.md) for the archive inventory, verification steps, Homebrew, `go install`, and macOS Gatekeeper.

## Local plugin development

```console
$ acr install ./my-plugin --agent codex --freshness none --non-interactive
# fixture: local-source
# exit: 0
Dependency state updated in agents.yaml and .agents/registry.lock.
Applied 3 realization change(s) for codex.
Wrote .agents/.gitignore.
```

The install realizes the locked inventory. After editing a declared
plugin file, run bare `acr install` to refresh and realize again.
`acr install file:../my-plugin` selects a sibling directory.

`acr install my-plugin`, with no `./` or `file:`, is an invalid source and
exits `2`. The diagnostic keeps the local-directory hint `./my-plugin`.
`acr install ./my-plugin` selects a local directory. Paths resolve against
`--project`, including `.` and `..`; an absolute path stays absolute. Local `@`
is a filename character. `file://` URLs are unsupported. Local paths cannot be
combined with `--hold`, `--pin`, or `--if-missing`.

Local state is explicitly marked and warned about. Each explicit path install
creates a schema-1 authorization record under
`${ACR_STATE_HOME:-<user-cache>/acr}/local/<project-key>/<source-key>.json`, with
0600 record permissions and 0700 directories. The store must be outside the
project and plugin source. `list` reports authorization status without adopting
it. `realize`, `check`, bare `install`, and session-start install refuse a copied
local row without this record. The directory is authorized, not its bytes:
re-install to refresh edits; locked realization refuses edits until refresh.

A local path selects the package directory directly. At the pinned GitHub commit,
`github:example/tools` reads `agent-plugin.yaml` and `github:example/tools#review`
reads exactly `plugins/review/agent-plugin.yaml`. See [local dependencies](dependencies.md#local-path-declarations).

Local authorization must remain outside both the project and the plugin.
Implicit installs, `migrate tessl`, and `uninstall` check local authorization
before recovering an interrupted project journal; use an explicit
`acr install file:PATH` to authorize and repair. Without a pending journal,
an empty migration remains a no-op and uninstall can remove an unauthorized or
unavailable last local package.
Switching a local row to a GitHub release without a pending journal still works
when the local source or its authorization is missing.

Offline uninstall does not create an authorization store. If a concurrent local
install creates that store during removal, ACR reports that project work completed
but authorization conflicted. Inspect the project and `ACR_STATE_HOME` before
retrying; that error does not mean the concurrent grant was revoked.

# Troubleshooting

Use the structured `error.code` or notice `code` as the lookup key. Message text may add paths, fields, and recovery evidence; this page does not duplicate those runtime strings. Exit `1` is operational, `2` is usage, `3` is unapplied change, and `4` is a preservation or ownership refusal. Resolve an exit-4 cause before retrying; `--force` never grants ownership.

| Symptom | Exit | Error code | Remedy | Owning page |
| --- | --- | --- | --- | --- |
| The selected project is missing, is not a directory, or cannot be read and searched | 1 | `project_access_failed` | Restore directory access or verify `--project`, then retry. Every domain command requires an accessible project, including commands with an absolute package path | [CLI](cli.md) |

## Conflicts and ownership

| Symptom | Exit | Error code | Remedy | Owning page |
| --- | --- | --- | --- | --- |
| A shared JSON or TOML entry cannot be merged safely | 4 | `config_conflict` | Restore the last known managed entry, then run `acr check` | [Preservation](preservation.md#json-and-toml) |
| Two contributions claim one structural configuration identity | 4 | `duplicate_config_entry` | Rename one artifact or native key, then run `acr realize --dry-run` | [Adapter output kinds](adapters.md#output-kinds) |
| A vendored package differs from the explicit upstream mapping | 4 | `effective_mismatch` | Review both packages, then run `acr migrate tessl --map FROM=SOURCE` with equivalent content | [Vendored packages](migration.md#vendored-packages) |
| Finalization cannot prove every safety gate | 4 | `finalization_blocked` | Read `blockers[]` in the returned report: each names the path, the reason, and the remedy that clears it. Apply them, then run `acr migrate tessl --finalize --dry-run` | [Finalization](migration.md#finalization-and-recovery) |
| A finalization splice no longer matches its observed hash | 4 | `finalization_conflict` | Restore or reconcile the named file, then run `acr migrate tessl --finalize --dry-run` | [Finalization](migration.md#finalization-and-recovery) |
| A finalization transaction fails after its gates pass | 1 | `finalization_failed` | Run `acr migrate tessl --finalize` again to recover the journal | [Finalization](migration.md#finalization-and-recovery) |
| A managed Markdown marker is malformed, edited, duplicated, or unowned | 4 | `marker_conflict` | Restore the recorded marker span, then run `acr check` | [Markdown blocks](preservation.md#markdown-blocks) |
| Existing or ledger ownership cannot provide a non-vacuous proof | 4 | `ownership_conflict` | Preserve the unmanaged content in a regular file, then run `acr realize --dry-run` | [Ownership transitions](preservation.md#ownership-transitions-and-removal) |
| Realization detects any unsafe managed/unmanaged transition | 4 | `realization_conflict` | Resolve the reported target, then run `acr check` | [Safe removal](realization.md#safe-removal) |
| After pulling a lock bump, unchanged generated-only files report `managed generated output was modified` | 4 | `realization_conflict` | If this checkout lacks usable last-applied evidence, review/back up edits, delete only the listed generated-only files, then run `acr realize`. Preserve shared files and `.agents/registry.lock`. Successful realization establishes evidence for later bumps; it cannot reconstruct lost evidence | [Realization: checkout-local evidence](realization.md#checkout-local-evidence) |
| A plan targets an installed Tessl-owned path | 4 | `tessl_owned_target` | Change the package destination or complete `acr migrate tessl --finalize` first | [Tessl migration](migration.md#command) |
| A staged or existing vendor destination has different bytes | 4 | `vendor_collision` | Inspect the named tree, move conflicting bytes, then run `acr migrate tessl --vendor-unmapped` | [Vendored packages](migration.md#vendored-packages) |

## Missing source mappings and migration

| Symptom | Exit | Error code | Remedy | Owning page |
| --- | --- | --- | --- | --- |
| Both plain and `v`-prefixed tags match one Tessl version | 1 | `ambiguous_tessl_version` | Choose one explicitly with `acr migrate tessl --map FROM=SOURCE@TAG` | [Package mappings](migration.md#package-mappings) |
| CLI, file, or manifest mappings disagree | 1 | `mapping_conflict` | Remove the lower-priority conflict, then run `acr migrate tessl --dry-run` | [Package mappings](migration.md#package-mappings) |
| A mapping YAML file cannot be read or decoded, or its package is not a workspace/package identity. An invalid source or a malformed `SOURCE@` target in that file is `usage` at exit 2, not this code | 1 | `mapping_file_invalid` | Fix the named file, then run `acr migrate tessl --mapping-file PATH --dry-run` | [Package mappings](migration.md#package-mappings) |
| Producer and consumer manifests cannot be converted through a common field value | 1 | `ambiguous_manifest` | Reconcile the two Tessl manifests, then run `acr migrate tessl-plugin --dry-run` | [Producer inputs](migration-producer.md#inputs-and-output) |
| Producer conversion would make a native hook fire on more agents | 1 | `agent_widening` | Reconcile the hook into consensus configuration manually before `acr migrate tessl-plugin --dry-run` | [Producer report](migration-producer.md#report-and-exit-codes) |
| Existing `agent-plugin.yaml` differs from the conversion result | 1 | `manifest_conflict` | Review and remove the old file, then run `acr migrate tessl-plugin` | [Producer idempotency](migration-producer.md#idempotency-and-dual-manifests) |
| A `latest` or explicit `@TAG` mapping meets a repository GitHub cannot show (the release lookup and the repository itself both answer 404: missing, or private without usable credentials), a pinned version or requested tag GitHub returns as a draft or prerelease, or migration cannot complete another uncategorized operation | 1 | `migrate_failed` | For a private repository, run `gh auth login` or set a token that can read it; for a draft or prerelease tag, choose a stable one with `acr migrate tessl --map FROM=SOURCE@TAG`; for another cause, run `acr migrate tessl --dry-run --json`, inspect it, and retry | [Migration command](migration.md#command) |
| Consumer migration finds no supported native agent output in Tessl inventory | 1 | `migrate_failed` | Restore or generate this Tessl consumer's native output for `claude-code`, `codex`, or `cursor`, then rerun `acr migrate tessl` with the same options. Installed rule output under `.cursor/rules` or skill links under `.claude/skills`, `.codex/skills`, or `.cursor/skills` provide coverage; an `agents.yaml` edit alone does not, and consumer migration rejects `--agent`; after migration, select realization agents in `agents.yaml` or with `acr init --agent NAME` | [Migration command](migration.md#command) |
| `tessl.json` is absent or not a regular file while Tessl state remains | 1 | `tessl_manifest_absent` | Restore `tessl.json`, then run `acr migrate tessl --dry-run` | [Migration command](migration.md#command) |
| A mapped release archive has no ACR manifest, unlike the no-release `source_not_published` case | 1 | `source_not_a_package` | In the producer, run `acr migrate tessl-plugin`, publish it, then retry migration | [Producer conversion](migration-producer.md) |
| The release lookup for a pinned Tessl version, `latest`, or an explicit `@TAG` answered 404, and GitHub then showed the repository while reporting no newest stable release, which a draft or prerelease never is | 1 | `source_not_published` | Complete [producer stage 0](migration-guide.md#stage-0-prepare-and-publish-the-producer): in the producer, run `acr migrate tessl-plugin`, publish a stable release with `acr publish`, then re-run `acr migrate tessl` | [Migration guide](migration-guide.md#stage-0-prepare-and-publish-the-producer) |
| Neither accepted release tag matches the installed Tessl version, and the repository publishes another stable release, cannot be shown by GitHub, or could not be inspected | 1 | `tessl_version_unavailable` | Supply the intended tag with `acr migrate tessl --map FROM=SOURCE@TAG`; for a private repository, run `gh auth login` first | [Package mappings](migration.md#package-mappings) |
| Conversion finds a Tessl field with no safe v1 mapping | 1 | `unmapped_field` | Remove or migrate the named field, then run `acr migrate tessl-plugin --dry-run` | [Producer mapping](migration-producer.md#mapping) |
| Conversion finds an unknown Tessl manifest field | 1 | `unknown_field` | Remove or correct the field, then run `acr migrate tessl-plugin --dry-run` | [Producer mapping](migration-producer.md#mapping) |
| A Tessl package has no repository evidence | 1 | `unmapped_package` | Run `acr migrate tessl --map FROM=github:owner/repo` or `acr migrate tessl --vendor-unmapped` | [Package mappings](migration.md#package-mappings) |
| A legacy Tessl skill declares the package root as its tree | 1 | `root_skill_requires_manual_migration` | In the source package, move `SKILL.md` and its required scripts, references, and assets into a dedicated skill subdirectory and update the skill declaration; keep `tile.json`, README files, and unrelated artifacts outside it. If you do not control the package, ask its publisher. Reinstall or update through Tessl, then rerun `acr migrate tessl`; do not edit installed files. Alternatively, uninstall that package through Tessl, migrate the remaining packages, and add the skill to your project by hand. Other packages can already have migrated: inspect Package inventory in text, or `packages[]` and `wrote` in JSON | [Package mappings](migration.md#package-mappings) |
| A vendor source tree escapes its package boundary or contains a link | 1 | `vendor_escape` | Replace unsafe entries with regular files, then run `acr migrate tessl --vendor-unmapped` | [Vendored packages](migration.md#vendored-packages) |
| Existing ACR state selects different agents, or a mapped package's declaration or lock is changed, dropped, or re-resolved | 1 | `project_state_conflict` | Run `acr migrate tessl --dry-run --json`. For declaration conflicts, follow the named source/request and recovery: keep a GitHub request with the supplied `--map`, or explicitly `acr uninstall SOURCE` only if removal is intended. For agent or lock conflicts, review `agents.yaml` or `.agents/registry.lock`. Packages the mapping does not name are retained | [Migration guide](migration-guide.md) |

## Clean producer conversion

| Symptom | Exit | Error code | Remedy | Owning page |
| --- | --- | --- | --- | --- |
| Clean conversion has no explicit target repository | 1 | `invalid_options` | Supply the target with `acr migrate tessl-plugin --acr-only --repository https://github.com/OWNER/REPO --dry-run` | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |
| An incomplete conversion plan is passed for application | 1 | `invalid_plan` | Prepare a complete plan with `acr migrate tessl-plugin --acr-only --repository URL --dry-run`, resolve its blockers, then rerun without `--dry-run` | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |
| A clean conversion receipt records an agent selection, accepted agent widening, an agent run or a policy change from the removed agent path | 1 | `receipt_conflict` | Begin again from the original source checkout with `acr migrate tessl-plugin --acr-only --repository URL --dry-run`; do not remove the receipt from an already converted tree and retry without its source manifests | [Breaking upgrade](migration-producer.md#breaking-upgrade) |
| A receipt or converted output differs from the recorded migration | 1 | `receipt_conflict` | Restore the original receipt and matching output or source checkout, then run `acr migrate tessl-plugin --acr-only --repository URL --dry-run` | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |
| Producer inputs change during planning or application | 1 | `source_changed` | Stop concurrent edits, inspect any rollback diagnostic, then rerun `acr migrate tessl-plugin --acr-only --repository URL --dry-run` from a stable checkout | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |
| Another producer migration or interrupted transaction exists | 1 | `transaction_conflict` | Inspect the transaction backups and restore a consistent source checkout before rerunning `acr migrate tessl-plugin --acr-only --repository URL --dry-run` | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |
| A producer path is reserved, escaping, linked, or a special file | 1 | `unsafe_path` | Select a confined authored package made of regular files and directories, then run `acr migrate tessl-plugin PATH --acr-only --repository URL --dry-run` | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |
| Conversion cannot verify a regular file at mode 000 | 1 | `unsupported_file_mode` | Retain the original source, give the named file a verifiable mode, then run `acr migrate tessl-plugin --acr-only --repository URL --dry-run` | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |
| Producer semantics have no supported conversion | 1 | `unsupported_semantic_conversion` | Read every reported file and reason; migrate them manually with your own agent in your own sandbox before rerunning `acr migrate tessl-plugin --acr-only --repository URL --dry-run` | [Clean conversion](migration-producer.md#clean-acr-only-conversion) |

## Invalid includes and package content

A finding inside a selected instruction root's connected component aborts both `acr realize` and `acr check`. The same finding in an unrelated component stays a warning. The include error code appears in the diagnostic evidence while the CLI refusal is `realization_conflict` at exit `4`.

If `acr realize` or `acr uninstall` refuses with `invalid_include` or `unresolved_include`, repair the imports and resolve any other reported conflicts before retrying the original command with its arguments and flags. Then verify with `acr check`.

| Symptom | Exit | Error code | Remedy | Owning page |
| --- | --- | --- | --- | --- |
| Two direct or transitive imports reach the same file twice | 4 | `duplicate_include` | Remove the duplicate import, then run `acr check` | [Include graphs](preservation.md#include-graphs) |
| A selected import graph contains a cycle | 4 | `include_cycle` | Break the reported cycle, then run `acr check` | [Include graphs](preservation.md#include-graphs) |
| An import target resolves outside the project or contains an invalid filesystem path | 4 | `invalid_include` | Remove the invalid import, then run `acr check` for exit 0; adding or changing an import can change the deepest reachable host, move the managed block, and refuse under the [issue #55 limitation](https://github.com/jbaruch/agentic-context-registry/issues/55) | [Include graphs](preservation.md#include-graphs) |
| A selected import target does not exist and is not a host ACR writes, or an intermediate directory is absent (for example, `@new/../rules/style.md` with no `new/`) | 4 | `unresolved_include` | Create the intended file, correct the traversal, create the missing directories, or remove the import, then run `acr check`; an import naming `CLAUDE.md` or `AGENTS.md` resolves once the matching agent is selected, without editing the import | [Include graphs](preservation.md#include-graphs) |
| Two activation globs in one rule are identical | 1 | `duplicate_activation_path` | Remove the duplicate glob, then run `acr publish --dry-run` | [Artifact model](package-manifest.md#artifact-model) |
| Artifact IDs repeat across one package | 1 | `duplicate_artifact_id` | Rename one ID, then run `acr publish --dry-run` | [Artifact model](package-manifest.md#artifact-model) |
| An artifact ID is not lowercase kebab case | 1 | `invalid_artifact_id` | Correct the ID, then run `acr publish --dry-run` | [Artifact model](package-manifest.md#artifact-model) |
| A declared artifact has the wrong filesystem type, or an implicit root license is nonregular or cannot be inspected | 1 | `invalid_artifact_type` | Replace the artifact with its required type or the implicit notice with an accessible regular file, then run `acr publish --dry-run` | [Validation](package-manifest.md#validation) |
| A package name is not a canonical lowercase owner/name | 1 | `invalid_package_name` | Correct `name`, then run `acr publish --dry-run` | [Identity](package-manifest.md#identity-and-versioning) |
| A selected path is unsafe or files or directory ancestors collide under canonical normalization and Unicode full case folding | 1 | `invalid_path` | Rename the unsafe or conflicting source path and update any declarations, then run `acr publish --dry-run` | [Published files](package-manifest.md#published-files) |
| A rule activation omits or contradicts its mode fields | 1 | `invalid_rule_activation` | Correct the activation object, then run `acr publish --dry-run` | [Artifact model](package-manifest.md#artifact-model) |
| A skill tree contains a link, special file, or missing `SKILL.md` | 1 | `invalid_skill_tree` | Replace unsafe entries with regular files, then run `acr publish --dry-run` | [Validation](package-manifest.md#validation) |
| `source.repository` is missing, malformed, or mismatched | 1 | `invalid_source` | Set the canonical URL, then run `acr publish --dry-run` | [Identity](package-manifest.md#identity-and-versioning) |
| `version` is not semantic version syntax | 1 | `invalid_version` | Correct the version, then run `acr publish --dry-run` | [Identity](package-manifest.md#identity-and-versioning) |
| A package declares no artifacts | 1 | `no_artifacts` | Declare at least one v1 artifact, then run `acr publish --dry-run` | [Artifact model](package-manifest.md#artifact-model) |
| A declared path or provider-selected implicit root notice does not exist | 1 | `path_not_found` | Restore the file, correct the declaration, or commit the notice deletion, then run `acr publish --dry-run` | [Validation](package-manifest.md#validation) |
| A required manifest field is absent | 1 | `required` | Add the named field, then run `acr publish --dry-run`; for a Tessl manifest without `repository`, run `acr migrate tessl-plugin --repository https://github.com/<owner>/<package>` | [Validation](package-manifest.md#validation) |
| A hook event is outside the neutral v1 vocabulary | 1 | `unsupported_hook_event` | Choose a listed event, then run `acr publish --dry-run` | [Hook vocabulary](package-manifest.md#hook-vocabulary) |
| A state or manifest schema is newer or otherwise unsupported | 1 | `unsupported_schema_version` | Upgrade `acr`, then retry the original `acr` command | [Schema evolution](package-manifest.md#schema-evolution) |
| A published path contains excluded cache, VCS, or bytecode content | 1 | `unpublishable_content` | Remove the excluded content, then run `acr migrate tessl-plugin --dry-run` | [Producer report](migration-producer.md#report-and-exit-codes) |

## Adapter drift and realization

| Symptom | Exit | Error code | Remedy | Owning page |
| --- | --- | --- | --- | --- |
| The release archive fails adapter apply or idempotence verification | 1 | `adapter_realization_failed` | Run `acr realize --dry-run` in a fresh fixture and correct the package | [Publishing](publishing.md#publish-a-package) |
| One selected adapter does not support an artifact or event, or Grok would run a Claude Code or Cursor hook or show a skill twice | 4 | `unsupported_adapter_capability` | Remove the unsupported selection or artifact, then run `acr realize --dry-run` | [Capability preflight](adapters.md#capability-preflight) |
| Grok is configured, selected, or keeps outputs and package rules would land in a file Grok does not load, or in more than one file it loads | 1 | `realization_failed` | Replace the redirecting import with an ordinary Markdown link, or add a standalone `@AGENTS.md` line to `CLAUDE.md`, then run `acr realize --dry-run` | [Grok](adapters.md#grok) |
| An `--agent` run would leave Grok loading two copies of rules or skills | 2 | `usage` | Add the agent the message names, or `--agent grok`, or run without `--agent` | [Grok](adapters.md#grok) |
| A generated hook or script lacks executable mode | 4 | `invalid_executable_mode` | Restore executable mode in the package, then run `acr realize --dry-run` | [Native adapters](adapters.md#native-adapters) |
| A native event spelling is invalid for its adapter | 4 | `invalid_native_event` | Correct the package event, then run `acr realize --dry-run` | [Native adapters](adapters.md#native-adapters) |
| A user hook makes Antigravity skip `.agent/hooks.json` | 4 | `realization_conflict` | The message contains `invalid_native_event`. Correct the named user hook, then run `acr realize --dry-run` | [Antigravity](adapters.md#antigravity) |
| An Antigravity user hook repeats a member, ignoring letter case | 4 | `realization_conflict` | The message contains `duplicate_config_entry`. Keep one spelling in the named hook, then run `acr realize --dry-run` | [Antigravity](adapters.md#antigravity) |
| Cursor rule frontmatter cannot be parsed safely | 4 | `malformed_frontmatter` | Correct the source rule frontmatter, then run `acr realize --dry-run` | [Native adapters](adapters.md#native-adapters) |
| `acr check` found a conflict-free plan with unapplied work | 3 | `realization_changes` | Review the plan and run `acr realize` | [Modes](realization.md#modes-and-transaction-boundary) |
| Tracked evidence is absent, stale, or disagrees with a recorded file | 3 | `tracked_realization_unverified` | Restore the reviewed commit's state and files or run a full `acr realize --track` | [Tracked realization](realization.md#tracked-realization) |
| Materialization, rendering, or planning fails without a narrower code | 1 | `realization_failed` | Run `acr realize --dry-run --json`, inspect the cause, and retry | [Realization](realization.md) |
| A remaining dependency cannot be fetched while uninstalling another | 1 | `remaining_packages_unavailable` | Restore repository access, then run `acr uninstall SOURCE` | [CLI removal](cli.md#removing-a-dependency) |

## Commands, publishing, freshness, and transactions

| Symptom | Exit | Error code | Remedy | Owning page |
| --- | --- | --- | --- | --- |
| A requested dependency is absent from `agents.yaml` | 2 | `dependency_not_declared` | Run `acr list`, then retry with a declared source | [Installation policy](cli.md#installation-policy) |
| A valid dependency source fails while resolving or writing state | 1 | `dependency_operation_failed` | Run `acr install --dry-run --json`, inspect the cause, and retry | [Dependencies](dependencies.md#resolution-policy) |
| Local directory has no matching authorization or its canonical path changed | 1 | `local_source_unauthorized` | Run `acr install file:../my-plugin` explicitly, switch with `acr install github:owner/plugin`, or run `acr uninstall github:owner/plugin` | [Local dependencies](dependencies.md#local-path-declarations) |
| Authorized local directory is unavailable | 1 | `local_source_unavailable` | Restore it and run `acr install file:../my-plugin`, or run `acr uninstall github:owner/plugin` | [Local dependencies](dependencies.md#local-path-declarations) |
| Declared local content differs from the lock | 1 | `local_source_changed` | Run `acr install file:../my-plugin` then `acr realize` | [Local dependencies](dependencies.md#local-path-declarations) |
| Machine-local authorization cannot be safely written or finalized | 1 | `local_authorization_unwritable` | Repair `ACR_STATE_HOME` outside the project; inspect reported completed project changes, then run `acr install file:../my-plugin` | [Local dependencies](dependencies.md#local-path-declarations) |
| An interactive rollback question is declined | 2 | `downgrade_cancelled` | Run `acr install SOURCE@VERSION --hold` or `acr install SOURCE@VERSION --pin` | [Rollback holds](cli.md#rollback-holds) |
| A rollback needs an explicit temporary/permanent choice | 2 | `downgrade_choice_required` | Run `acr install SOURCE@VERSION --hold` or `acr install SOURCE@VERSION --pin` | [Rollback holds](cli.md#rollback-holds) |
| Git cannot inspect the package repository | 1 | `git_access_failed` | Install Git or repair the repository, then run `acr publish --dry-run` | [Publishing](publishing.md#publish-a-package) |
| JSON result encoding fails | 1 | `json_encoding_failed` | Retry the same `acr` command without `--json`, then report the failure | [Output contract](cli.md#output-contract) |
| No agent was selected during setup | 2 | `no_agent_selected` | Run `acr init --agent claude-code` or select `codex` or `cursor` | [Setup policy](cli.md#setup-policy) |
| A publishable tag is absent at `HEAD` | 1 | `no_publishable_tag` | Create the version tag, then run `acr publish --dry-run` | [Publishing](publishing.md#publish-a-package) |
| More than one local tag points at `HEAD` | 1 | `ambiguous_tag` | Remove the unintended tag, then run `acr publish --dry-run` | [Publishing](publishing.md#publish-a-package) |
| A command reached an unavailable application seam | 1 | `not_implemented` | Upgrade `acr`, then retry the original `acr` command | [Commands](cli.md#commands) |
| An uncategorized command failure reaches the CLI boundary | 1 | `operation_failed` | Retry the original `acr` command, then report the failure with its cause | [Output contract](cli.md#output-contract) |
| Stdout rejects a text or JSON write | 1 | `output_failed` | Make stdout writable, then retry the original `acr` command | [Output contract](cli.md#output-contract) |
| Publication fails without a narrower refusal | 1 | `publish_failed` | Run `acr publish --dry-run --json`, inspect the cause, and retry | [Publishing](publishing.md#publish-a-package) |
| A visible release already owns the tag | 1 | `release_already_exists` | Bump the manifest version, commit and tag it, then run `acr publish` | [Immutable failure handling](publishing.md#immutable-failure-handling) |
| Draft creation, asset verification, or publication fails | 1 | `release_upload_failed` | Inspect the named draft, then run `acr publish` again | [Immutable failure handling](publishing.md#immutable-failure-handling) |
| A same-tag draft cannot prove ACR ownership | 1 | `foreign_draft_release` | Inspect or remove the draft manually, then run `acr publish` | [Immutable failure handling](publishing.md#immutable-failure-handling) |
| The remote tag resolves to another commit | 1 | `tag_commit_mismatch` | Restore the tag or make a new version, then run `acr publish --dry-run` | [Immutable failure handling](publishing.md#immutable-failure-handling) |
| The local version tag is absent on GitHub | 1 | `tag_not_pushed` | Push the tag, then run `acr publish --dry-run` | [Immutable failure handling](publishing.md#immutable-failure-handling) |
| The tag and manifest versions differ | 1 | `tag_version_mismatch` | Correct either value, then run `acr publish --dry-run` | [Publishing](publishing.md#publish-a-package) |
| Git warns it could not read a directory, ignore file or tracked file, so its listing or status is incomplete | 1 | `git_access_failed` | Give the user running `acr` read access to each path Git names (directories, including each one above a named file, also need execute permission; relative paths start at the repository root), then retry | [Published files](package-manifest.md#published-files) |
| Git cannot read a selected blob or inspect repository state | 1 | `git_access_failed` | Inspect the underlying Git diagnostic, verify repository access and integrity with `git fsck`, repair or restore the repository, then retry | [Published files](package-manifest.md#published-files) |
| A declaration is absent from the tagged Git tree or differs from Git's exact spelling | 1 | `unpublishable_path` | Follow the message: commit the missing file and move the tag, or, when Git ignores it, stop declaring it or stop ignoring it. For a spelling mismatch such as `"cafe\u0301.md"` versus `"caf\u00e9.md"`, correct `agent-plugin.yaml` to Git's spelling, commit and retag. Local validation through filesystem aliases can still succeed. Then run `acr publish --dry-run` | [Published files](package-manifest.md#published-files) |
| Package realization dirties the publication worktree | 1 | `dirty_worktree` | Commit or remove local changes, then run `acr publish --dry-run` | [Publishing](publishing.md#publish-a-package) |
| Setup is cancelled before every required answer is submitted | 2 | `setup_cancelled` | Run `acr init --agent claude-code --freshness outdated` with explicit choices | [Setup policy](cli.md#setup-policy) |
| Setup detection or state writing fails | 1 | `setup_failed` | Run `acr init --dry-run --json`, inspect the cause, and retry | [Setup policy](cli.md#setup-policy) |
| A command, flag, argument, or dependency source is invalid, including a `--map` value or a mapping-file source or `SOURCE@` target. A mapping file that cannot be read or decoded, or names a bad package identity, stays `mapping_file_invalid` | 2 | `usage` | Run `acr help COMMAND`, correct the invocation, and retry | [Commands](cli.md#commands) |
| A direct command finds a complete recovery journal | 1 | `pending_transaction` | Retry the original mutating `acr` command to recover it | [Transaction boundary](realization.md#modes-and-transaction-boundary) |
| Recovery sees bytes matching neither journal state | 1 | `recovery_conflict` | Reconcile the named file, then retry the original `acr` command | [Transaction boundary](realization.md#modes-and-transaction-boundary) |
| A live transaction or a pending journal holds a project or Git exclusion claim | 1 | `transaction_busy` | Wait for a live writer or retry the original mutating command in the owning project. Run `acr prepare-exclusion` in the owner as described in the [retirement procedure](realization.md#retire-a-linked-worktree-with-a-pending-exclusion-fence) before Git removal. Run `acr reconcile-exclusion FENCE_DIGEST` from a sibling only when the diagnostic names that command. Without terminal proof, locate or restore the matching owner and its Git metadata | [Transaction boundary](realization.md#modes-and-transaction-boundary) |
| The filesystem cannot provide the required advisory lock | 1 | `transaction_lock_unavailable` | Move the project to a locking filesystem, then retry the original `acr` command | [Transaction boundary](realization.md#modes-and-transaction-boundary) |
| The recovery journal schema is unsupported | 1 | `unsupported_journal_version` | Upgrade `acr`, then retry the original `acr` command | [Transaction boundary](realization.md#modes-and-transaction-boundary) |
| A direct freshness check cannot authenticate | 1 | `freshness_auth` | Run `gh auth login`, then run `acr freshness run` again | [Session-start freshness](cli.md#session-start-freshness) |
| Freshness realization hits an ownership refusal | 4 | `freshness_conflict` | Resolve the named target, then run `acr freshness run --policy install` | [Session-start freshness](cli.md#session-start-freshness) |
| The freshness project lock cannot be released | 1 | `freshness_lock_release_failed` | Inspect the state path, then run `acr freshness run` again | [Session-start freshness](cli.md#session-start-freshness) |
| A direct freshness check cannot reach GitHub | 1 | `freshness_offline` | Restore network access, then run `acr freshness run` again | [Session-start freshness](cli.md#session-start-freshness) |
| The machine-local freshness state cannot be written | 1 | `freshness_state_unwritable` | Make `ACR_STATE_HOME` writable, then run `acr freshness run` again | [Session-start freshness](cli.md#session-start-freshness) |
| Freshness reconciliation or project-state loading fails | 1; notice at exit 0 for policy `none` | `freshness_update_failed` | Repair project state, then run `acr freshness run --policy none` or the intended policy | [Session-start freshness](cli.md#session-start-freshness) |
| A direct `vendor:` install, targeted update, or resume is attempted | 2 | `vendor_source_read_only` | Run `acr migrate tessl --map FROM=SOURCE` or `acr uninstall vendor:workspace/package` | [Vendored packages](migration.md#vendored-packages) |

## Notices

Notices do not authorize extra writes. They describe an exit-0 result or accompany the command's normal result. `freshness_update_failed` is indexed above: direct freshness failures exit nonzero, while `--policy none` can carry the same code as a fail-open notice.

| Code | Meaning |
| --- | --- |
| `ambiguous` | Finalization retained Tessl evidence whose ownership or normalized meaning is ambiguous. |
| `ambiguous_legacy_git_exclusion` | ACR kept a legacy Git exclusion block whose worktree owner is unknown. [Re-realize affected worktrees](realization.md#git-behavior) before reviewing the legacy patterns for removal. |
| `unsupported_git_exclusion_receipt_version` | ACR kept the separator receipt and any unproven separator. [Use a reader for the recorded version or drain draft state before upgrading](realization.md#shared-git-exclusion-records). |
| `dependency_hold_resumable` | A stable release newer than the rollback barrier exists; only `acr resume SOURCE` advances it. |
| `duplicate-effect` | A Tessl hook and ACR hook have the same event and may both run during coexistence. |
| `freshness_busy` | Another freshness operation owns the machine-local lock; this attempt wrote no project state. |
| `freshness_outdated` | At least one eligible `latest` dependency has a newer stable release. |
| `gitignored_state` | An ignore rule covers named ACR state; the notice includes its `<file>:<line>` evidence. |
| `local_dependency` | A local package is user/machine-specific; the message reports its path and authorization. Keep local rows out of commits; run `acr install github:owner/plugin` to switch to a release. |
| `applied_evidence_unavailable` | The checkout-local receipt is unusable, so planning uses the committed ledger. A safe successful `acr realize` replaces the receipt; if a pulled lock bump conflicts, use the [generated-only recovery](realization.md#checkout-local-evidence). |
| `stage_tracked_realization` | Review the recorded paths and stage them yourself. For exact paths Git already ignores, use `git --literal-pathspecs add -f -- PATH` or change your own ignore rules. |
| `lossy` | Producer or consumer normalization has information with no v1 ACR field. |
| `no-version-control` | Finalization tracking checks do not apply outside a Git worktree. |
| `restart_required` | Install-mode freshness changed native files for the named agents. |
| `adapter_hook_skipped` | Antigravity skipped a hook event with no native equivalent. Select Claude Code, Codex or Cursor to deliver that event. If both Claude Code and Cursor are configured, remove one before the full realization. ACR writes no Grok hook because no Grok session has been seen running a project hook. Rules and skills from that package still realize. Beside Claude Code or Cursor, Grok refuses package hooks instead; see [Grok](adapters.md#grok). |
| `shared_file_requires_commit` | A generated target became authoritative shared source and should be committed. |
| `stale_transaction_staging` | An incomplete staging directory exists; only a mutating command under the project claim removes it. |
| `tessl_not_installed` | No Tessl installation remains; migration has nothing to change. |
| `uncovered-agent` | Tessl output exists for an agent outside ACR's current adapter coverage. |
| `unsupported` | Finalization retained a Tessl artifact or target without a supported v1 representation. |

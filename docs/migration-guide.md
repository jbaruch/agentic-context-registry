# Tessl-to-ACR migration guide

This is the complete adoption path for a Tessl plugin producer and each consumer project. Follow stages 0–7 in order. Each stage says what must already be true, what the command changes, what is on disk afterward, and how a refusal is retried. The detailed ownership vocabulary lives in the [migration reference](migration.md); this guide supplies the journey.

## Stage 0: prepare and publish the producer

Start in every Tessl plugin repository used by the consumer. GitHub authentication comes first: ACR reads `GH_TOKEN`, then `GITHUB_TOKEN`, then `gh auth token`, then `git credential fill`. Public sources require no token. GitHub deliberately presents a private repository without usable credentials as a 404, “not found or inaccessible”; authenticate with `gh auth login` or set a token that can read the repository.

Convert the producer before touching a consumer. ACR never guesses a repository from a package name, so a Tessl manifest without a `repository` field refuses at `required` before it validates anything:

```console
$ acr migrate tessl-plugin --dry-run
# fixture: producer
# exit: 1
```

Supply the canonical URL with `--repository`. Most real Tessl manifests omit the field, so expect to pass it:

```console
$ acr migrate tessl-plugin --dry-run --repository https://github.com/example/alpha
# fixture: producer
# exit: 0
Would convert plugin.json → agent-plugin.yaml
package: example/alpha 1.0.0
artifacts: 1
```

The dry run reports the package identity, the artifact count, and any notices, and writes nothing. It does not print the proposed manifest: those bytes exist only once the conversion has run for real. Rerun without `--dry-run`, passing the same `--repository`, to write `agent-plugin.yaml`:

```console
$ acr migrate tessl-plugin --repository https://github.com/example/alpha
# fixture: producer
# exit: 0
Converted plugin.json → agent-plugin.yaml
package: example/alpha 1.0.0
artifacts: 1
```

Read the written `agent-plugin.yaml` now, and commit it beside `.tessl-plugin/plugin.json` only if it says what you expect. Then create and push the version tag. Rehearse the immutable publication before uploading assets:

```console
$ acr publish --dry-run
# fixture: publisher
# exit: 0
Release v1.0.0 is publishable with 3 assets.
Rerun without --dry-run to upload it.
```

Producer conversion can refuse [`required`](troubleshooting.md#invalid-includes-and-package-content) when the Tessl manifest omits `repository`, [`unknown_field`](troubleshooting.md#missing-source-mappings-and-migration), [`unmapped_field`](troubleshooting.md#missing-source-mappings-and-migration), [`agent_widening`](troubleshooting.md#missing-source-mappings-and-migration), [`ambiguous_manifest`](troubleshooting.md#missing-source-mappings-and-migration), or [`manifest_conflict`](troubleshooting.md#missing-source-mappings-and-migration). Publication can refuse [`no_publishable_tag`](troubleshooting.md#commands-publishing-freshness-and-transactions), [`tag_version_mismatch`](troubleshooting.md#commands-publishing-freshness-and-transactions), or [`tag_not_pushed`](troubleshooting.md#commands-publishing-freshness-and-transactions). Apply the linked row's remedy and repeat the relevant dry-run before continuing.

The [dual-publishing contract](publishing.md#dual-publishing) is the sole reference for maintaining both manifests and using one tag. The required order is producer conversion (#11) and then immutable ACR publication (#9). Until a stable release exists, mapping the repository fails during release resolution with `source_not_published`: the release lookup returns 404, and GitHub then shows the repository while reporting no newest stable release. A draft or prerelease is never that newest stable release, so a repository holding only those reaches the same code through a `latest` mapping or a pinned version none of them is tagged with; a pinned version or explicit `@TAG` that GitHub returns as a draft or prerelease is refused as a non-stable release tag with `migrate_failed` instead. Publish the producer in this stage; `gh auth login` is not the remedy. A repository GitHub cannot show at all, because it is missing or private without usable credentials, keeps its earlier code: `migrate_failed` with the authentication hint for a `latest` or explicit `@TAG` mapping, and `tessl_version_unavailable` for a pinned version mapped without a tag.

On disk now: each producer has a committed `agent-plugin.yaml`; its original Tessl manifest and artifact sources remain; the version tag is available as a GitHub Release.

## Stage 1: inventory a fresh consumer

Start in the consumer checkout with its existing `tessl.json`, `.tessl/` installation, and native Tessl output. Do **not** run `acr init`: migration derives the selected agent set from Tessl evidence and synthesizes `agents.yaml` and `.agents/registry.lock` itself.

Run the read-only inventory and mapping rehearsal:

```console
$ acr migrate tessl --dry-run --map example/alpha=github:example/alpha@v1.0.0
# fixture: tessl-consumer
# exit: 0
Coexistence dry-run. Finalization: ready

Selected agents
  "codex"

Planned realization effects
  create  ".agents/registry.lock"
  create  ".codex/config.toml"
  create  ".codex/hooks/acr-hook.py"
  create  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"
  create  "AGENTS.md"
  create  "agents.yaml"

Tool-owned
  ".agents/registry.lock"  path
  ".agents/registry.lock"  state
  ".codex/config.toml"  path
  ".codex/config.toml"  structured-entry "freshness-session-start"
  ".codex/hooks/acr-hook.py"  file "hook-translator"
  ".codex/hooks/acr-hook.py"  path
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  file "freshness-session-start"
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  path
  "AGENTS.md"  managed-block "package-rules-079695046314d5b347dec80132e12540fa3ae12e7722722ebbf7aed212a13e6a"
  "AGENTS.md"  path
  "agents.yaml"  path
  "agents.yaml"  state

Tessl-owned (frozen)
  ".tessl/RULES.md"  path
  ".tessl/plugins/example/alpha"  package
  "tessl.json"  manifest

Unmanaged (preserved)
  (none)

Effective differences
  (none)
```

The result must report no unexpected effective differences. `--dry-run` writes nothing. ACR packages the project already installed are carried through untouched, so a gradual migration can run beside them. If nonempty pre-existing ACR state selects different agents, or requests a different version of a package the mapping names, the command exits `1` with `project_state_conflict`; run `acr migrate tessl --dry-run --json` and follow the diagnostic. A dependency request conflict names the source and both requests, with an explicit `--map` override to keep the current request. Keep the other original migration options when retrying. For agent-selection or lock conflicts, review the corresponding `agents.yaml` or `.agents/registry.lock` state before retrying. If `outdated` or `none` reports `unmapped_package`, follow [stage 2](#stage-2-resolve-missing-mappings). Empty or absent state is synthesized, so prior initialization is neither required nor desirable.

On disk now: nothing changed; the report shows the ACR state and native plan that coexistence would create.

## Stage 2: resolve missing mappings

Under `install`, ACR uses the public Tessl registry for packages without repository evidence. Under `outdated` or `none`, those packages cause an `unmapped_package` refusal unless you map or vendor them.

For an explicit mapping, use the Tessl workspace/package identity as `FROM` and a canonical GitHub source with an optional release or commit request on the right.

```console
$ acr migrate tessl --dry-run --map example/alpha=github:example/alpha@v1.0.0
# fixture: tessl-unmapped
# exit: 0
Coexistence dry-run. Finalization: ready

Selected agents
  "codex"

Planned realization effects
  create  ".agents/registry.lock"
  create  ".codex/config.toml"
  create  ".codex/hooks/acr-hook.py"
  create  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"
  create  "AGENTS.md"
  create  "agents.yaml"

Tool-owned
  ".agents/registry.lock"  path
  ".agents/registry.lock"  state
  ".codex/config.toml"  path
  ".codex/config.toml"  structured-entry "freshness-session-start"
  ".codex/hooks/acr-hook.py"  file "hook-translator"
  ".codex/hooks/acr-hook.py"  path
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  file "freshness-session-start"
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  path
  "AGENTS.md"  managed-block "package-rules-079695046314d5b347dec80132e12540fa3ae12e7722722ebbf7aed212a13e6a"
  "AGENTS.md"  path
  "agents.yaml"  path
  "agents.yaml"  state

Tessl-owned (frozen)
  ".tessl/RULES.md"  path
  ".tessl/plugins/example/alpha"  package
  "tessl.json"  manifest

Unmanaged (preserved)
  (none)

Effective differences
  (none)
```

For many mappings, commit a YAML file and pass `--mapping-file PATH`. CLI `--map` values take precedence over the file, which takes precedence over repository evidence in the package manifest. An invalid source or a malformed `SOURCE@` target in `--map` or that file is `usage` and exits 2. A file that cannot be read or decoded, or that names a package that is not a workspace/package identity, stays `mapping_file_invalid` and exits 1. `usage`, `mapping_conflict`, `mapping_file_invalid`, `source_not_published`, `tessl_version_unavailable`, and `ambiguous_tessl_version` all write nothing; use the exact retry in [Troubleshooting](troubleshooting.md#missing-source-mappings-and-migration).

A mapping to a repository with no stable release yet fails during release resolution with `source_not_published`, whether the installed Tessl version is pinned, `latest`, or the mapping names an explicit `@TAG`: the release lookup returned 404, and GitHub then showed the repository while reporting no newest stable release. Return to [stage 0](#stage-0-prepare-and-publish-the-producer) and publish the producer. A 404 for the repository itself keeps the earlier code, `migrate_failed` with the authentication hint for `latest` and explicit `@TAG` mappings and `tessl_version_unavailable` for a pinned version mapped without a tag, and `gh auth login` remedies only that private-repository case. A pinned version or explicit `@TAG` that GitHub returns as a draft or prerelease is refused as a non-stable release tag with `migrate_failed` and never reaches the availability check. This differs from [`source_not_a_package`](troubleshooting.md#missing-source-mappings-and-migration), which means a release exists but its archive has no ACR manifest, and from [`tessl_version_unavailable`](troubleshooting.md#missing-source-mappings-and-migration), which means neither the pinned version nor its `v`-prefixed form is a stable release tag while the repository publishes another stable release, cannot be shown by GitHub, or could not be inspected.

On disk now: still unchanged; every migratable package has an explicit, reviewable ACR source.

## Stage 3: apply coexistence

Apply exactly the mapping that passed dry-run:

```console
$ acr migrate tessl --map example/alpha=github:example/alpha@v1.0.0
# fixture: tessl-consumer
# exit: 0
Coexistence applied. Finalization: ready

Tool-owned
  ".agents/registry.lock"  path
  ".agents/registry.lock"  state
  ".codex/config.toml"  path
  ".codex/config.toml"  structured-entry "freshness-session-start"
  ".codex/hooks/acr-hook.py"  file "hook-translator"
  ".codex/hooks/acr-hook.py"  path
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  file "freshness-session-start"
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  path
  "AGENTS.md"  managed-block "package-rules-079695046314d5b347dec80132e12540fa3ae12e7722722ebbf7aed212a13e6a"
  "AGENTS.md"  path
  "agents.yaml"  path
  "agents.yaml"  state

Tessl-owned (frozen)
  ".tessl/RULES.md"  path
  ".tessl/plugins/example/alpha"  package
  "tessl.json"  manifest

Unmanaged (preserved)
  (none)

Effective differences
  (none)
Wrote .agents/.gitignore.
```

This one journaled transaction writes `agents.yaml`, `.agents/registry.lock`, and ACR-owned native files or managed entries. It never edits `tessl.json`, `.tessl/**`, `tessl__*` native output, Tessl-owned host spans or objects, or the Tessl-managed `.gitignore` span. During coexistence, equivalent Tessl and ACR hooks can both fire; a `duplicate-effect` notice names each pair.

Commit `agents.yaml`. Consumer migration keeps the project's freshness policy unless you pass `--freshness install`, and defaults to `install` when no policy is set. Under `install`, migration replaces exact versions from `tessl.json` with `latest`. It uses the mapped GitHub release or, without a mapping, the public Tessl registry. Explicit mapping versions and vendor choices take precedence. ACR also records missing `tessl:` snapshots for existing `latest` requests.

A `gitignored_state` notice names the ignored ACR path and the exact `<file>:<line>` rule. ACR never edits the reported rule. Un-ignore `agents.yaml` before committing. The lock follows the [freshness policy](dependencies.md#committing-the-lockfile). With tracked realization or with `outdated` or `none`, un-ignore `.agents/registry.lock` and commit it so fresh clones can use the reviewed pins. Under `install` without tracking, the lock is ignored runtime state, and a fresh clone can resolve a different Tessl snapshot with bare `acr install`. Choose `outdated` or `none` to share reviewed Tessl pins with fresh clones. When coexistence apply stores a policy, ACR writes the matching rule in `.agents/.gitignore`. Generated-only native output may remain covered by ACR's local `.git/info/exclude` block.

On disk now: Tessl remains fully installed and byte-identical; ACR state and equivalent ACR-native output coexist beside it.

## Stage 4: verify coexistence

Check the selected adapters after applying:

```console
$ acr check --agent codex
# fixture: tessl-ready
# exit: 0
Realization is current for codex.
```

Then inspect `acr list`, review both state files, exercise the coding agents, and commit the shared files and state that policy requires. `acr check` exits `3` for a safe unapplied plan and `4` for an ownership refusal. Use `acr realize --dry-run` before applying a repair. Do not delete Tessl yet; first confirm that rules, skills, scripts, and hooks have equivalent behavior.

On disk now: coexistence is verified and its ACR state is committed, while Tessl still provides an immediate fallback.

## Stage 5: vendor an unmapped package when necessary

If no publishable repository exists, vendor instead of inventing one:

```console
$ acr migrate tessl --vendor-unmapped --dry-run
# fixture: tessl-unmapped
# exit: 0
Coexistence dry-run. Finalization: ready

Selected agents
  "codex"

Planned realization effects
  create  ".agents/registry.lock"
  create  ".codex/config.toml"
  create  ".codex/hooks/acr-hook.py"
  create  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"
  create  "AGENTS.md"
  create  "agents.yaml"

Vendored packages
  "vendor:example/alpha"  ".agents/vendor/example/alpha"  sha256:81361af9a7ca2ed3c7c1a60d0be09dd70c937de200c8b6691939e30091ddf0e8

Tool-owned
  ".agents/registry.lock"  path
  ".agents/registry.lock"  state
  ".codex/config.toml"  path
  ".codex/config.toml"  structured-entry "freshness-session-start"
  ".codex/hooks/acr-hook.py"  file "hook-translator"
  ".codex/hooks/acr-hook.py"  path
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  file "freshness-session-start"
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  path
  "AGENTS.md"  managed-block "package-rules-7f6107c52799dbf2b867d54d4a5b9e58a6c7930673eedd727f233b505679b274"
  "AGENTS.md"  path
  "agents.yaml"  path
  "agents.yaml"  state

Tessl-owned (frozen)
  ".tessl/RULES.md"  path
  ".tessl/plugins/example/alpha"  package
  "tessl.json"  manifest

Unmanaged (preserved)
  (none)

Effective differences
  (none)
```

Review the destination `.agents/vendor/<workspace>/<package>`, then rerun without `--dry-run`. ACR copies only verified regular files, records a `vendor:` declaration and lock, and realizes from that immutable local tree. Commit the vendor tree and explicitly un-ignore it if needed. Direct `install`, `update`, or `resume` of a `vendor:` source is refused; later replace it with an equivalent GitHub package by rerunning migration with `--map`.

On disk now: otherwise-unmapped package bytes and their lock evidence are reproducible inside `.agents/vendor`, with the Tessl installation still untouched.

## Stage 6: rehearse rollback and recovery

There are three independent rollback boundaries. Read the safety contract's [dependency hold barrier](safety.md#dependency-hold-barrier), [journal recovery](safety.md#journal-recovery), and [migration undo](safety.md#migration-undo) before finalization.

For a bad release of a dependency declared as `latest`, rehearse the explicit temporary hold:

```console
$ acr install github:example/alpha@v1.0.0 --hold --dry-run
# fixture: github-newer
# exit: 0
install would update dependency state.
Rerun without --dry-run to write agents.yaml and .agents/registry.lock.
Held behind a rollback barrier: github:example/alpha.
Realization would apply 4 change(s) for codex.
```

Without `--hold` or `--pin`, a rollback refuses with `downgrade_choice_required`. A hold preserves `latest` behind its rejected-release barrier; only `acr resume SOURCE` moves forward again. A complete journal is recovered by retrying the original mutating command. Neither mechanism restores Tessl after finalization; that requires committed Tessl evidence.

If replacing a vendored package fails during cleanup, rollback preserves any independent edit to the local last-applied receipt. It still verifies the recorded identities of restored files before retiring the journal. If it cannot verify them, keep the named files, receipt, and journal intact and follow the recovery diagnostic. Matching contents alone do not establish file identity.

On disk now: the real project is unchanged by this rehearsal, and the operator has verified the dependency, transaction, and migration recovery procedures.

## Stage 7: finalize and remove Tessl-owned output

Before finalizing, commit `tessl.json`, any vendored source, ACR state, and shared native/config files. Run coexistence once more until it is current, then preview deletion:

```console
$ acr migrate tessl --finalize --dry-run --map example/alpha=github:example/alpha@v1.0.0
# fixture: tessl-ready
# exit: 0
Tessl finalization dry-run.
Removed: 5
Retained: 0

Selected agents
  "codex"

Planned realization effects
  (none)

Removed (rollback)
  delete  ".tessl/RULES.md"  sha256:1b91b877fcdf100880f19c36a4d553538166847a64fdd408d25c03f3a5a0ead6
  delete  ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json"  sha256:d2ff16943084693aa7196d8e35e34a715dbbe7d71578f3348ddd0517e4f4466c
  delete  ".tessl/plugins/example/alpha/rules/always.md"  sha256:0d27e6ca0cab3116cb162ce773e30af203f1f192dc880a7bad7a612fb42f857e
  delete  ".tessl/plugins/example/alpha/tile.json"  sha256:0f207e08919b52387afe7a3b7644497dd7d87db26dc44aa028d3f57d39376058
  delete  "tessl.json"  sha256:1e803810bc95587d2b50bb2c9b2ccd63f49931ba40de772f67bb336ba5223204

Retained Tessl output
  (none)

Stale tracked references
  (none)
  The scan only covers Git-tracked files in this repository.

Accepted reviewed changes
  (none)

Tool-owned
  ".agents/registry.lock"  state
  ".codex/config.toml"  structured-entry "freshness-session-start"
  ".codex/hooks/acr-hook.py"  file "hook-translator"
  ".codex/hooks/acr__jbaruch__agentic-context-registry__freshness-session-start/session-start.sh"  file "freshness-session-start"
  "AGENTS.md"  managed-block "package-rules-079695046314d5b347dec80132e12540fa3ae12e7722722ebbf7aed212a13e6a"
  "agents.yaml"  state

Tessl-owned (frozen)
  ".tessl/RULES.md"  path
  ".tessl/plugins/example/alpha"  package
  "tessl.json"  manifest

Unmanaged (preserved)
  ".codex/config.toml"  fragment
  "AGENTS.md"  fragment

Effective differences
  (none)
NOTE gitignored_state: ".agents/registry.lock"
    ignored by ".agents/.gitignore:3"
```

`finalization_blocked` exits `4` until mappings, equivalence, recoverability, ambiguity, adapter coverage, the shared skill surface, and the Tessl MCP entry are all proven. A replacement package that differs on purpose is not an unmet gate to reconcile: the same preview lists every reviewable difference under `acceptance` with a token, and `--accept-reviewed-changes TOKEN` finalizes exactly those differences. See [reviewed change acceptance](migration.md#reviewed-change-acceptance). For a config conflict, the text diagnostic names the retained file, reason and remedy. Use `--json` to read the full report and each unmet gate in `result.blockers[]`. Apply the remedies, rerun the same dry-run, then remove Tessl-owned output by dropping `--dry-run`.

Finalization removes only positively identified Tessl files, managed spans and objects. It preserves unrelated siblings and every MCP entry it cannot prove, then re-anchors affected ledger `OutputHash` values. Even after a successful apply, check `retained[]` for possible hook inputs. ACR checks retained commands, arguments and the project files they name for possible inputs. It follows one level of files. After the installation is removed, a rerun verifies the realized replacements and the surviving hook before reporting a retained `tessl.json`. The rerun exits 0 without edits when cleanup is complete. A stale acceptance token, changed output or a different explicit version request blocks completion. If inspection fails, repair the reported input and retry. ACR removes `tessl.json` last if no hook needs it and writes `.agents/registry.lock` last.

Review any scripts marked “left for you to remove” before cleanup. The [finalization rules](migration.md#finalization-and-recovery) explain which scripts ACR can remove and when a repeat run is safe.

When several entries are retained in one file, the text report lists the file once and numbers the entries underneath, showing each entry's reason and ID when available. The numbers start at 1 for each file and follow that file's record order in JSON, which preserves the full IDs.

An ordinary Tessl consumer also carries `.agents/skills/tessl__*` links and a `tessl` MCP server. Both are retired in the same transaction, each against its own positive evidence, and both are described in [Migration](migration.md#shared-skill-surface). After the cutover the consumer keeps every skill: `.agents/skills/acr__…` for a generic reader, plus the per-agent tree of each selected client. Nothing on that surface starts `tessl`, so a consumer works with the executable removed from `PATH` entirely.

Finalize may splice the Tessl-generated span out of `.gitignore`. If vendor evidence is ignored, the refusal prints `/.agents/*` plus `!/.agents/vendor/` as a suggested remedy; ACR never writes those lines. To undo finalization, restore committed `tessl.json` and vendor files with `git checkout`, restore other committed splices named by the report, and run `tessl install`.

On disk now: proven Tessl-owned output is gone, retained items are listed, ACR owns only its recorded state and native entries, and Git history contains the evidence needed to restore Tessl.

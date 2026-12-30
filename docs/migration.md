# Tessl migration

`acr migrate tessl` converts an existing Tessl consumer project to ACR. The default operation establishes coexistence; `--vendor-unmapped` preserves packages that have no GitHub source; and `--finalize` removes positively identified Tessl output only after ACR has converged and the migration is recoverable.

## Command

```text non-executable
acr migrate tessl [--freshness install] [--mapping-file PATH] [--map FROM=github:owner/repository[@REQUESTED]] [--vendor-unmapped] [--finalize] [--accept-reviewed-changes TOKEN] [--dry-run] [--json] [--project PATH]
```

Follow the [end-to-end migration guide](migration-guide.md) for the staged producer and consumer journey.

Consumer migration selects agents from the native output found by Tessl inventory, not from `--agent` or an `agents.yaml` edit alone. With no output for `claude-code`, `codex`, or `cursor`, it exits `1` with `migrate_failed` before applying migration changes. Restore or generate the Tessl consumer's native output for a supported agent, such as installed rule output under `.cursor/rules` or installed skill links under `.claude/skills`, `.codex/skills`, or `.cursor/skills`, then rerun `acr migrate tessl` with the same options. Inventory also recognizes `.claude/settings.json`, `.codex/config.toml`, and `.cursor/hooks.json`. Restore actual output for this consumer rather than creating empty evidence paths. A project with only uncovered agents has no supported migration target; `init`, `install`, `realize`, and `check` retain their own agent-selection options.

`--dry-run` performs resolution, materialization, semantic comparison, and planning but writes nothing. Without it, ACR writes only ACR-owned files and state in coexistence mode. `tessl.json`, `.tessl/**`, `tessl__*` natives, Tessl-managed host spans and objects, and the Tessl `.gitignore` block remain byte-identical. ACR never hosts a managed block inside a Tessl-owned path.

`--finalize` is a separate transaction and never applies pending coexistence changes. Every refusal the planner reaches — including the pending-coexistence and Git-tracking gates, a layout the removal cannot address, and a run whose transaction rolled back — reports `finalizationReady: false`, names itself in `blockers[]` with a remedy, and carries the invocation's own `dryRun` mode. A rolled-back run reports no removals and no re-anchors: nothing it planned survived, and the text says `refused`, never `applied`.

If neither `tessl.json` nor the `.tessl` installation exists, finalization has nothing to remove and exits `0`. The JSON envelope has `ok: true` and a `tessl_not_installed` entry in `blockers[]` explaining why `finalizationReady` is false. Migration planning does not run, so the result omits `project` and `lock`. An apply can still recover an interrupted transaction before checking for Tessl. If `tessl.json` remains without any installed plugin or tile manifest, a retained hook can still need it. Personal files and empty directories below `.tessl/` do not count as an installation. ACR checks the manifest dependencies against realized packages, verifies the recorded outputs and checks whether a hook still needs the manifest. When the hook no longer needs the manifest, preview the last deletion with `--finalize --dry-run` and run `--finalize` to remove it. With no cleanup pending, the rerun reports the kept file, writes nothing and exits `0`. Missing evidence or changed output leaves finalization blocked (exit `4`, `tessl_not_installed`). Drop any stale `--accept-reviewed-changes` token before retrying. If ACR cannot inspect the manifest, state or hook config, it reports an operational error (exit `1`, `migrate_failed`).

When finalization keeps the manifest, it saves a fingerprint under `x-acr-retained-tessl-v1` in the existing project lock. Only finalization creates it. A rerun checks the live manifest against it before cleanup. A retained `.tessl/RULES.md` can retire only when it matches the index kept by that transaction. ACR leaves new or edited indexes for manual review. Removing the last retained file clears the fingerprint. After a Tessl update changes the manifest, run coexistence against the updated installation to refresh the manifest fingerprint before finalizing again. This keeps the original rules index check in force.

A plugin or an explicit mapping can name a GitHub repository with a different identity. When cleanup keeps `tessl.json`, migration saves the original identity in `x-acr-tessl-identity` on that repository’s existing lock entry. A repeat run uses this field to verify the mapping after the plugin manifest is gone. If it is missing, supply the original `--map` to identify the replacement.

Recovery either finishes or it does not. A concurrent write to a file the transaction had already changed leaves the target matching neither the planned state nor the recorded before-image; recovery refuses to overwrite it and preserves its journal, and the refusal says so and names the journal to reconcile against instead of certifying a complete restore. It exits `4` with `finalization_blocked` while any effective diff, lossy mapping, unmapped package, ambiguous artifact, uncovered agent, unretirable shared skill link, unprovable Tessl MCP entry, untracked `tessl.json`, or untracked vendor file remains. When the planner refuses, use `--json` for the report alongside the error. Each entry in `blockers[]` includes the path and remedy. Text output for a config conflict gives the retained path, reason and remedy. An unmapped package is rejected before a report is constructed: that refusal exits `4` with `finalization_blocked` and an actionable error naming the package and the `--map`/`--mapping-file` remedy, and carries no migration `result` and no `blockers[]` in either text or JSON. Supply the mapping and re-run to reach the planned refusals.

A successful apply exits `0` with `mode` set to `finalized`. ACR applies the planned removals, preserves unrelated siblings and re-anchors affected ledger targets. Check `retained[]` for files that hooks may still use, including `tessl.json` and files under `.tessl/`. If every deletion is retained and no other edit remains, `wrote` is `false`. An ACR block reachable only through a Tessl include chain is unreachable: host selection and plan validation forbid ACR targets inside Tessl-owned paths. When scheduled for deletion, `tessl.json` is the last file removed. ACR writes `.agents/registry.lock` last.

## Reviewed change acceptance

A replacement package that intentionally differs from the Tessl original is finalized through explicit acceptance. There is no force switch and no broad deletion mode: acceptance names artifacts, one at a time, from evidence the tool itself computed.

A `--finalize --dry-run` preview reports an `acceptance` bundle. `bindings[]` carries, per mapped package, the installed Tessl package's own evidence digest and version, and the replacement's source, requested ref, resolved commit, and resolved content hash. `changes[]` carries every reviewable difference with its reason, its dropped behaviour, and both digests. `token` is the SHA-256 of that bundle, prefixed `acr-accept-1:`.

Re-running with `--accept-reviewed-changes TOKEN` recomputes the bundle from the project's current state and compares. An exact match accepts exactly the listed differences; any other value is refused with an `acceptance-stale` blocker. A matching token does not clear blockers outside those changes. Resolve any remaining blockers before finalizing. `--accept-reviewed-changes` requires `--finalize`, and `--non-interactive` never stands in for it.

The token binds evidence, not project identity. There is no project identifier in the bundle, so two projects whose installed package, mapping, resolution and differences are all identical share one token and each accepts the other's — they reviewed the same evidence and reached the same review. What invalidates a token is a change to the evidence itself:

| Bound | A change that invalidates the token |
| --- | --- |
| Installed package | Its version, or any artifact's classification, body digest, activation mode, activation globs, hook event, or dropped behaviour |
| Replacement | Its source, requested ref, resolved commit, or resolved content hash |
| Differences | A difference appearing, disappearing, or changing its reason or either digest |

Two source edits deliberately do not invalidate a token. Rewriting the text of a rule `description` does not: `description` never reaches ACR output, the bundle records that the description is dropped, and that stays true whatever it says. Reordering activation globs does not: ACR's activation model sorts them, so the order is not evidence. Everything else in the table above moves the token.

Acceptance clears the `effective-diff` and `lossy-artifact` blockers for the named artifacts. ACR still checks ownership before removing each native file. Lossy rules can include a Tessl `description` or the prose clause after the em dash in `applyTo`. ACR's activation model has no field for either. The report shows the dropped `applyTo` clause in the lossy evidence and the accepted change so you can see which condition the agent will lose.

An artifact is offered for acceptance only when ACR classified it `migratable` and recorded a digest for it. An `unsupported` artifact — an unknown hook event is the ordinary case — has no old behaviour ACR understood, so it is never offered and raises its own `unsupported-artifact` blocker, independently of whatever comparison reason its missing evidence produced. An `ambiguous` artifact is excluded the same way.

`missing-in-acr` is never acceptable: an artifact the replacement does not carry has no replacement evidence to review, so it keeps blocking. Project ambiguity, uncovered agents, unproven shared-link targets, an unprovable MCP entry, a missing shared-surface replacement, symlink escapes, untracked `tessl.json` or vendor files, pending coexistence state, and transaction recovery are outside acceptance entirely and refuse exactly as before.

Accepted differences stay in `effectiveDiffs` and are reported again in `acceptedChanges`. Nothing is relabelled as identical, in either the JSON report or the text output.

If the migration realization plan targets `.tessl/**` or a `tessl__*` native path, `acr migrate tessl` exits `4` with `tessl_owned_target` before applying the plan. The same refusal protects `acr realize` and `acr check` while a regular `tessl.json` remains installed.

A converged second apply reuses the lock, makes zero mutable-resolution calls (`LatestRelease` and `ResolveCommit`), and makes no project writes. A verified [package archive cache](dependencies.md#verified-package-archive-cache) hit also avoids downloading the archive payload. ACR still checks GitHub access and verifies package content before using it for comparison.

The pure inventory service opens the project through `adapter.NewRootSnapshot`, whose API is `ReadFile`/`ReadDir` only. `internal/migrate` imports neither `os` nor `internal/realize`; network and writes are confined to `internal/migrateapp` and the realization engine.

## Package mappings

Mappings use strict precedence: a repeatable `--map` wins over `--mapping-file`, which wins over an explicit repository in the Tessl plugin manifest, which wins over the declared tier: with `freshness: install`, a package no other tier names maps to the `github:<identity>` source `agents.yaml` already declares. Otherwise ACR never derives a repository from the Tessl package name. Within one tier, identical duplicates collapse and contradictory duplicates fail before any write.

Both `--map` and `--mapping-file` require an explicit `github:owner/repository` target without a plugin selector. The dependency commands' `owner/repository` shorthand does not apply to migration mappings.

```yaml
schemaVersion: 1
packages:
  - from: tessl-labs/good-oss-citizen
    source: github:tesslio/good-oss-citizen
    requested: v1.1.12
```

With the default, stored, or explicitly selected `install` policy, migration uses `latest` for every implicit version, including exact pins in `tessl.json`. Under other policies, when `requested` is omitted, Tessl's `latest` remains `latest`. Under those policies a pinned Tessl package version such as `1.1.12` must match exactly one stable GitHub release tag named either `1.1.12` or `v1.1.12`. An explicit `@REQUESTED` value is used as written. The mapped repository must already publish a stable GitHub release. When the release lookup for a pinned version, `latest`, or an explicit `@REQUESTED` answers 404 and GitHub then shows the repository while reporting no newest stable release, migration returns `source_not_published` and points to producer stage 0; a repository holding only drafts or prereleases reaches it through `latest` or through a pinned version none of them is tagged with, because a draft or prerelease is never the newest stable release. A pinned version or `@REQUESTED` tag that GitHub returns as a draft or prerelease is instead refused as a non-stable release tag with `migrate_failed`. The repository must also publish a valid `agent-plugin.yaml`; otherwise migration returns `source_not_a_package` and points to producer migration #11 and publishing #9.

With `freshness: install`, an unmapped package becomes a public `tessl:workspace/package` dependency tracking `latest`, unless `agents.yaml` already declares `github:workspace/package`. Then migration and finalize map the package to that declared source, keeping its request (including a `requested: local` row and its path) and reporting origin `declared`; text output prints `Mapped "workspace/package" → "github:workspace/package" (declared in agents.yaml)` for each, adding `, path "package"` (the declared path) inside the parentheses for a local row. A mapped local row is compared with the Tessl copy, so finalize can stop on an effective difference: reconcile a `missing-in-acr` difference (it is never acceptable), or accept a reviewable one. This also applies under `--vendor-unmapped`. An explicit `--map`, `--mapping-file` or manifest mapping still wins. Existing vendor choices still preserve local copies, and `--vendor-unmapped` vendors the packages no declaration maps. Under other policies an unmapped package blocks the entire run unless vendored. Add an explicit mapping when a publishable ACR package exists; otherwise vendor the installed bytes.

A legacy skill declared at the package root (for example, `"path":"SKILL.md"` in `tile.json`) needs manual migration. ACR v1 requires a skill subdirectory and realizes its complete tree; using the package root would also install `tile.json`, README files, and unrelated artifacts. Such packages are skipped even with an explicit mapping or `--vendor-unmapped`. When a root skill is present, the report retains the complete inventory under Package inventory in text output and `packages[]` in JSON, with `reason: root_skill_requires_manual_migration` and an actionable `remedy` on each affected package, including when another package fails mapping or resolution. In the source package, move `SKILL.md` and its required scripts, references, and assets into a dedicated subdirectory (for example, `skills/codex-review`) and update the skill declaration. Keep `tile.json`, README files, and unrelated artifacts outside that skill directory. If you do not control the package, ask its publisher. Reinstall or update through Tessl, then rerun migration; do not edit installed files. Alternatively, uninstall that package through Tessl, migrate the remaining packages, and add the skill to your project by hand. Other packages continue through coexistence migration; apply can write their ACR output while exiting `1` for the remaining manual migration. Finalization remains blocked.

## Vendored packages

`--vendor-unmapped` copies each still-unmapped `.tessl/plugins/<workspace>/<package>` tree to `.agents/vendor/<workspace>/<package>`. An explicit `--map` for the same package wins and prevents the vendor copy. The copy accepts regular files only, rejects symlinks and unsafe paths with `vendor_escape`, normalizes directories to `0755` and files to `0644` or `0755`, and promotes a fully staged tree with one rename.

The declaration is `source: vendor:<workspace>/<package>` with `requested: vendored`. Its lock has `kind: vendor`, the Tessl version in `packageVersion`, and a domain-separated SHA-256 over every regular file, including undeclared README, test, and metadata files. It has no commit, tag, or release ID. Realization re-hashes the local tree, synthesizes its artifact manifest in memory, makes no network request, and returns a no-op cleanup so the persistent tree cannot be deleted accidentally.

A later `--map <workspace>/<package>=github:owner/repository[@REQUESTED]` may supersede the vendor source. ACR compares the normalized `(kind, id, activation, event, digest)` sets. It rewrites source ownership and removes the verified vendor tree only when those sets are equal; otherwise `effective_mismatch` exits `4` without writes.

A `vendor_collision` names the conflicting destination or declarations. If the vendor destination contains different files, inspect it and move the existing tree aside before retrying. If a superseded tree changed before removal, save the edits elsewhere and restore the exact tree recorded in the lock before retrying. When a mapping would conflict with another incoming mapping or an existing dependency, revise the incoming mapping with `--map` or `--mapping-file` to use a non-conflicting target. Repeat the original migration invocation with the revised mapping and all other original options, including `--project` and `--vendor-unmapped` if supplied.

With `--map` alone, the old package stays in place until the ownership commit. If the command is interrupted after that commit, `acr realize` or another mutating migration in the owning project finishes the recorded cleanup without needing the mapping again. Any shared Git exclusion fence remains in place while cleanup is pending. The owning command removes it only after syncing the journal's retirement. Use an ACR version that supports the recorded journal and fence. Drain pending work in the owning project before switching binaries and do not mix versions across worktrees sharing the [Git exclusion directory](realization.md#shared-git-exclusion-records). Before the verified package is marked as disposable staging, recovery preserves a changed package or replacement rather than removing it.

If committed cleanup reports `recovery_conflict`, preserve the current files, journal, and any matching fence. For a registry lock mismatch, restore only independently verified committed lock bytes that match the recorded after-hash. Do not use the journal's before-image or regenerate the lock. For a vendor mismatch, restore the original directory at the named live or staging path with its recorded contents and modes. The fingerprint includes directory identity, so a byte-identical replacement does not qualify. Then run plain `acr realize` in the owning project. If the exact evidence cannot be recovered, leave the state intact and escalate. Do not rewrite the journal.

If a normal mapping detects that a nonempty vendor directory cannot be written or searched, it restores previous ownership while the vendor tree is still intact. Restore access and retry the mapping. A failure once recursive deletion can have started leaves the mapping committed, since restoring vendor ownership could point at an incomplete package. Restore access to the remaining files in the staging directory named by the error and run `acr realize` to finish cleanup.

Vendored dependencies remain visible in `acr list` and in a non-actionable section of `acr outdated`. `acr install`, targeted `acr update`, and `acr resume` refuse `vendor:` sources and direct the user back to migration. When a real upstream differs and `--map` cannot supersede the vendored package, `acr uninstall vendor:<workspace>/<package>` is the forward path: it prunes the dependency, realizes every covered agent, then removes the ACR-owned vendor tree through the recovery journal.

## Finalization and recovery

Finalization considers these items for removal, subject to the ownership and hook checks below. They include recognized Tessl state under `.tessl/`, `tessl.json`, verified `tessl__*` native artifacts, marked Markdown spans, exact Tessl structured hook elements, the canonical Tessl MCP server entry, and the Tessl-owned `.gitignore` block. Unrelated content is retained. `.agents/` is never removed because it contains the ACR lock and vendor tree.

For a Cursor rule, inventory records the hash of the installed plugin’s source with Tessl’s standard `.mdc` header in memory. Finalization removes the copy only if the complete file still matches. A regular file replacing a skill link has no such proof. ACR keeps it and lists it once for manual cleanup.

Finalization removes a hook group only when it matches the expected single handler for that host and event. A dispatcher must name the installed plugin and match the agent and schema version. Direct script calls must match a plugin declaration. ACR ignores JSON layout whitespace and checks native Codex array tables with the host’s line ending. Reordered keys, extra fields, comments inside the group and split tables can prevent removal. This check is stricter than [matching ACR’s own ledger entries](preservation.md).

ACR checks the commands and arguments of hooks that stay active, including hooks in untracked local settings. It checks project files named by those commands once, relative to the hook’s working directory. PowerShell and Windows command paths accept backslashes. ACR keeps possible inputs when it cannot inspect a symlink safely. It reads JSON strings without treating object and array delimiters as shell expansions. ACR keeps files whose names or filename stems appear in these inputs, ignoring case, quotes and slash style.

If a hook keeps an installed plugin manifest, ACR keeps that package with its declared files and `tessl.json` so later inventory can still read it. Native entries can retire independently. A retained skill link must still lead to an intact skill after cleanup.

ACR retires skill links only when every remaining personal hook and each project file it names contains one plain command with literal arguments. A mention of a skills directory, a glob, a directory change, shell syntax or an unreadable input keeps all candidate skill links and their installations. This includes patterns in comments and binary files. ACR skips this check for ledger-verified ACR hooks and exact Tessl entries selected for removal.

The preview and final report name the hook configuration and event and give the next preview command. Review the hook and its inputs before retrying. ACR still checks other files for direct references and computed paths and completes unrelated cleanup.

Finalization still stops before writing if a Tessl dispatcher remains. Duplicate dispatchers for the same event make removal ambiguous. ACR exits `4` before writing and names the file and event. Review the duplicates and keep only the intended entry. Remove any obsolete dispatcher that remains. Preview with `acr migrate tessl --finalize --dry-run`. Add `--json` to inspect the full inventory.

ACR deletes a script only inside the retiring plugin and only when its ledger owns that exact file and the current bytes match the recorded hash. ACR normally writes its own scripts outside `.tessl/`. The preview and final report list uncertain files once as “left for you to remove”. If `.tessl/` remains after `tessl.json` is gone, a second finalization exits `4` without writing. Review the retained files and their callers before cleaning up the remaining directories.

A `finalization_conflict` reports whether finalization stopped before applying edits, rolled back its recorded changes, or could not confirm rollback. After a refusal before edits or a confirmed rollback, review and reconcile the reported change, then preview the new plan with `acr migrate tessl --finalize --dry-run` and the original options. If rollback was not confirmed, preserve your edits and address the reported recovery issue in the owning project. Use any named journal as a reference only, then rerun finalization with the same options to retry recovery. A dry run does not recover a journal.

### Shared skill surface

`.agents/skills` is not an agent tree. It is a shared surface any generic consumer reads, which Tessl writes in addition to the per-agent trees, and its coverage is computed per entry rather than declared.

ACR owns the surface for a project whose `agents.yaml` sets `sharedSkills: true`, materializing `.agents/skills/acr__<workspace>__<package>__<skill>` as real files with the same content and modes a per-agent skill tree receives. Migration sets the field when Tessl already wrote the surface. `acr init` enables it when Antigravity needs skills from locked packages. Entries are real files, not symlinks: a symlink carries no `outputHash` in the ledger, and one pointing into a per-agent tree would break when that agent is de-selected. Rules and hooks stay out of the surface, since a generic consumer has no hook runtime and no rule-activation vocabulary.

Finalization retires a `.agents/skills/tessl__<id>` entry only when **all** hold: it is a symlink; its own target names `.tessl/plugins/<identity>/skills/…` of an installed package without following the link and without erasing an uninspected `name/..` component; that skill is `migratable` with an empty `lossy` list; and the realization ledger already owns the matching `.agents/skills/acr__…` entry. Every other entry is classified explicitly:

| Entry | Outcome |
| --- | --- |
| not prefixed `tessl__` | untouched; only its link target is read, so a retained dependency can be checked |
| a real directory or file | retained, `non-symlink-shared-entry` |
| a symlink leaving the project | retained, `skill-tree-escape`; the target is never followed |
| a symlink outside `.tessl/**` | retained, `foreign-shared-link`; finalization removes its target only if the plan below names it |
| a `tessl__` symlink whose stored `..` would erase an uninspected component | retained, `unproven-shared-link-target`; finalization then checks survival without following it |
| a per-agent `tessl__` link whose stored destination is not this package's plugin tree | retained, `unproven-native-link-target`; the user's own discovery entry is never a removal |
| a symlink into `.tessl/**` naming no migratable declared skill | **blocker** `shared-skill-orphan` |
| a removable link with no ACR equivalent yet | **blocker** `shared-skill-replacement-missing` |
| any retained entry whose route, or an ancestor on it, this run removes or prunes | **blocker** `shared-skill-dangling-dependency` |
| any retained entry whose entrypoint or bundled dependency this run removes | **blocker** `shared-skill-dangling-dependency` |
| any retained entry reaching its target through a link ACR does not own | **blocker** `shared-skill-unproven-dependency` |
| any retained entry whose inspection cannot be completed within the budgets | **blocker** `shared-skill-unproven-dependency` |
| a removable link that changed since it was inventoried | **blocker** `shared-skill-ownership-changed` |

A retained entry is only safe while its route and the skill it opens survive, and finalization removes files well outside `.tessl` — every per-agent `tessl__` native it positively owns is a deletion too. Every entry ACR keeps, including a user's own alias and a real directory the user put on the surface, is therefore compared against the removal plan that was actually built, before any mutation is staged. The comparison covers the complete effect of that plan: the planned deletions plus every `.tessl` directory the pruning pass empties, an initially empty directory and a recursively emptied ancestor included. A route that traverses a directory today and loses it to pruning is a dangling dependency, not a survivor. Its target is read, never followed for ownership, and an absolute pathname is inspected component by component rather than assumed to be an escape: an absolute target can name a file inside this very project. Reading a link grants no deletion ownership.

The target path is walked one stored component at a time, because comparing a cleaned target misses the ways a link breaks. A Tessl skill tree is itself a symlink and the plan deletes that one link rather than each path beneath it, so an alias into a nested directory loses an **ancestor** rather than its own target. A component inside the project that is itself a link ACR does not own leads somewhere the walk cannot establish; following it is the traversal that grants no ownership and can leave the project, so the dependency is unproven and the run refuses rather than guessing. The walk inspects components in filesystem order before discarding any name that can carry a dependency: lexical cleaning of `shortcut/..` drops the unowned link the kernel actually follows, so that link is unproven rather than equivalent to deleting the name. The same `name/..` shape also refuses `tessl__` retirement, on the shared surface and on a per-agent surface alike: the cleaned destination is not equivalent ownership. Leading `../` out of the directory that holds the entry, and `.` or `..` through real directories, stay ordinary path motion.

Once the route leaves the project, an external link is not accepted for the endpoint it evaluates to. Its own stored target is expanded into the walk and every component of that target is inspected in turn, so a sibling alias that identifies the project through `.tessl` state this run removes is a dangling dependency rather than a proven identity. Expansion is bounded and cycle-safe: a route that expands past the link budget, or that cycles, is an unproven-dependency refusal. A genuine external route through real directories survives, including ordinary `.` and `..` motion and normal `/tmp` placement.

Membership in the removal is decided on the identity the filesystem reports, not on the spelling alone. A route that reaches a removed directory under a differently cased name on a case-insensitive filesystem is recognized as reaching it; no name is lowercased or case-folded, so two distinct objects on a case-sensitive filesystem stay distinct. A directory cannot be hard-linked, so identity settles it for one; a non-directory can carry several entries on one inode, and unlinking the planned entry then does not unlink the other, so identity alone there is an unproven-dependency refusal rather than either proof or safety. Failed inspection or identity comparison is an actionable refusal, never proof of safety.

The retained skill's contents are inspected as well as its top-level entry, because preserving link bytes preserves nothing an agent can open. The entrypoint and the bundled entries beneath the proved endpoint are enumerated through real directories inside that subtree, and each nested link's own route is proved with the same walk rather than crawled through. Bundled code is never executed and no dependency is inferred from prose. Enumeration is bounded by finite entry and depth budgets; exhausting one, or failing to read an entry's metadata, is an unproven-dependency refusal. A normal finite external skill with a regular entrypoint, regular bundled files and real directories succeeds unchanged.

A demonstrated missing component, or a non-directory with a remaining suffix, ends the walk as already broken: a route that no longer resolved before this run is not this run's to repair or to refuse. An uninspectable component is not that. Raw user link targets and outside content remain unchanged. Comparisons are on path components, so a neighbour whose name merely starts with a removed path's name is never mistaken for one.

Per-agent retirement is proved the same way. `.claude/skills`, `.codex/skills` and `.cursor/skills` each keep their canonical `tessl__<id>` retirement, and a matching basename authorizes nothing on its own. Planning reads the destination the link actually stores — the same bytes it places in the transaction's before-image — and retires the link only when that destination is the installed package's own `.tessl/plugins/<identity>/` tree being retired. A repointed, absolute, or `name/..` destination is retained with `unproven-native-link-target`, never rewritten and never reported as a removal, and its own survival is then proved like any other retained entry. A link repointed after it was inventoried is caught by that same read.

A link naming `.tessl` state this run deletes is never retained: the target goes away and the link dangles, which is the stale-reference class finalization exists to prevent.

`.agents/skills` being a symbolic link fails the inventory outright, naming the remedy: ACR writes real files there and never writes through a link it does not own.

`.openhands/skills` has no ACR adapter and no mapped equivalent, so it blocks with a named remedy the way `gemini`, `github` and `vscode` do rather than losing its skill links silently. During finalization, `.github/mcp.json` counts as evidence for the uncovered `github` migration target. The Copilot adapter manages skills and hooks under `.github/` and leaves MCP configuration untouched.

### Instruction hosts

A Tessl-managed heading owns everything to the next same-or-higher heading or to end of file. A consumer that installed Tessl before ACR therefore ends up with ACR's own block appended inside that span, where it would read as extra content and make the whole host ambiguous. The span ends at ACR's proven ownership instead, so finalization retires only Tessl's heading and its includes and leaves ACR's block and all user prose byte-identical. The boundary comes from the same parser the preservation compiler uses: a marker-shaped user line, an unclosed marker or plain prose inside the span establishes nothing, and the host still refuses.

### MCP retirement

ACR authors no MCP server entry. Finalization retires the one Tessl integration it can positively identify, and nothing else.

Automatic retirement fires only when **all** hold: the map key is exactly `tessl`; the entry sits in the recognised server map of a **supported** agent's config; `type` is `"stdio"`; `command` is the bare name `tessl` with no path separator; `args` deep-equals `["mcp","start"]`; and the entry carries no other key. That is the object real Tessl 0.105.0 writes, verified against Claude Code, Codex and Cursor output, so an ordinary consumer cuts over with no prompt and no flag.

The mutation list is three files, named rather than derived from the detection list: `.mcp.json`, `.cursor/mcp.json`, and `.codex/config.toml`. `.vscode/mcp.json`, `.github/mcp.json` and `.gemini/settings.json` are outside the migration mutation list and stay untouched. Presence alone classifies nothing: a config holding no Tessl entry is ordinary user configuration.

A name alone never authorizes deletion, and a shape alone never does either. A user server named `tessl-proxy` survives whatever command it runs. An entry keyed `tessl` that fails the predicate — a wrapper command, an absolute path, an extra argument, an `env` block — is retained byte for byte and blocks with `mcp-ambiguous`; a config that does not parse is retained and blocks with `mcp-malformed-config`. There is no `--retire-mcp` flag and no force path: the remedy is to remove the entry yourself and re-run.

Inventory and planning read the project separately, and planning's read is what the transaction accepts as its before-image. Every structured host is therefore read exactly once during planning, and the Tessl entry is re-classified against those bytes before any selector is composed — including the Codex host where the hook dispatchers and the MCP entry splice together. An entry that changed since it was inventoried blocks with `mcp-ownership-changed` and a re-inventory remedy; a shared link is bound the same way.

An MCP config must hold exactly one document. Trailing values or garbage after it block, with or without a Tessl member in that first object: a client that cannot read its own config is not a state finalization may leave behind. A malformed supported config — including `.codex/config.toml`, which is also a hook host — blocks with `mcp-malformed-config` and a sanitized parse coordinate, raised before realization reaches the same file. Every JSON coordinate is a byte offset from the start of the file; a truncated document reports the offset where the input ends.

The same canonical object can be written where the removal cannot address it — as an inline table under a parent header, with no header of its own and no per-field location to splice. That layout blocks with `mcp-unsupported-representation` rather than failing while planning.

The removal is a `structured-entry` splice inside the same transaction as every other edit. In TOML the header token and the assignments are removed as disjoint edits: the canonical object proves ownership of the integration, not of a comment somebody wrote on the header line, between two fields, trailing an assignment, or inside a value that spans several lines. Every such comment survives with its exact bytes. Finalization updates the ledger hash and mode, reports hash changes in `reanchored[]` and keeps shared configurations shared, even when the last foreign entry disappears. Empty user arrays and tables remain in place.

When retiring a Tessl span from Markdown, finalization can restore `generated-only` ownership if every remaining byte belongs to a block verified against the ledger. Even one unowned separator line keeps the host shared.

An ownership change moves a target into or out of the local Git exclusion block, so finalization writes that block in the same transaction, through one confined edit at the location Git resolves. The dry run reports it as a `git-exclusion` note. A finalization that leaves this to the next realization is not finished: `acr check` must be clean immediately afterwards. Every foreign member and unknown field survives byte for byte; in TOML the table header is removed with its fields, and a comment written between that table and the next is preserved.

Diagnostics about an MCP entry report the config path, the container, the server key, the **names** of the fields present, a reason code naming the field that failed the predicate, and a `sha256:` digest over a canonical serialization of the whole entry. They report no field value: not an `env` value, not an `args` element, not the `command` string. An MCP entry can carry a credential, and these records reach stdout, the JSON envelope and whatever CI log captures them.

The finalization blocker quotes and may shorten the field-name list in text. The generated digest appears in full. For example, an entry with `type` set to `stdio`, `command` set to `example-mcp`, and `args` set to `["mcp", "start"]` reports the following detail.

```text
    detail: command-is-not-the-bare-name; fields present: "args, command, type"; entry sha256:a6ff24c6c15a3ccf7e6ede631cb67b1c21149fd4592c14c9be02c23322adfd61
```

Before the first mutation ACR inventories every target and stages all before-images in `.agents/.acr-transactions/`. Removal entries include hash, size, mode, symlink target, and operation `remove`; live removals are renamed into the journal's `removed/` area, with the verified before-image used as the fallback on a cross-device rename. ACR checks content again before mutation, including `tessl.json` immediately before deleting it if scheduled. Any drift is a conflict and triggers rollback. The result contains sorted `removed[]`, `retained[]`, `reanchored[]`, and `staleReferences[]` arrays; removed native rows and matching stale references include the ACR replacement path. The stale scan is limited to Git-tracked regular non-binary files, never follows symlinks, and does not flag retained `tessl mcp start` commands. `--dry-run` computes the same plan with `wrote:false`.

Inside a Git repository, both `tessl.json` and every vendor file must already be tracked. An untracked manifest names the exact remedy `git add tessl.json && git commit`. Outside Git, this check is vacuous and the report notes no version-control assumption. Once both `tessl.json` and `.tessl/` are gone, rerunning migration or finalization reports no Tessl installation with `wrote:false`.

## Coexistence and duplicate effects

ACR adds its owned Markdown blocks and structured hook entries beside Tessl's entries. It does not absorb or suppress Tessl configuration. As a result, a hook supplied by both systems can execute twice. Every such canonical event produces this mandatory warning with both launch paths:

```text
WARNING duplicate-effect session-start: tessl hook run --event=session-start + ".claude/hooks/acr__…/session-start.sh"
```

This warning lasts until finalization. Make side-effecting hooks idempotent, or defer migration if duplicate network calls, comments, prompts, or local mutations would be unsafe.

The coexistence report also identifies ACR-owned output, positively identified Tessl-owned paths frozen for this run, unmanaged fragments preserved in shared hosts, semantic diffs, uncovered agents, stale journal staging, and state paths hidden by Tessl's `.gitignore` block.

Migration realizes the detected agents as the full persisted selection. A dry run lists the selected agents and shows whether each planned removal deletes a file, drops ownership while keeping the file unchanged, or removes managed content while keeping the file. In JSON, `project.agents` holds the selection and `plan.operations[]` keeps `kind: "remove"` and `path`, with `effect` set to `delete-file`, `drop-ownership`, or `remove-managed-content`. Dry runs write nothing. If stale generated output was edited, migration reports a conflict instead of deleting it.

Migration adds the packages it maps to the ACR state a project already has. A declaration the mapping does not name keeps its requested policy, hold and extension fields, its lock keeps its release, commit, package version and content hash, and its realized output stays in place; nothing about it is re-resolved, updated or reinstalled. The one exception is a vendored source the same run supersedes with an upstream one, whose tree that run removes. A mapping that would move a package the project already declares to a different request, and a state that selects different agents, still exit `1` with `project_state_conflict` and write nothing.

Repeated migration also preserves custom extension fields on an existing mapped vendor declaration, such as `acceptance: preserve-me`. Vendor declarations still require `requested: vendored` and do not support rollback holds. A dry-run previews the retained declaration without writing it; an unchanged repeat writes nothing.

A declaration conflict names the source, its current request and the mapping's request. For a GitHub request conflict, the diagnostic supplies an explicit `--map` override that keeps the current request; include the other options from the original migration. Uninstalling a vendor does not change a remaining GitHub dependency's pin, so omitting that dependency's earlier mapping can still cause a refusal on remigration. If the mapping would drop a declaration that cannot be automatically superseded, the diagnostic names the supported `acr uninstall SOURCE` command, to use only if removing that dependency is intended. The refusal itself changes no project state.

## Crash recovery and concurrency

Coexistence apply holds a non-blocking project-directory claim from authorized recovery through the apply decision. When recovery or mutation needs a journal claim, ACR takes `.agents/.acr-transactions/.lock` under that claim. See the [realization transaction contract](realization.md#modes-and-transaction-boundary) for journal versions, Git exclusion fences, and recovery rules.

`acr migrate tessl --vendor-unmapped` stages and promotes each new package as a directory. When used with `--map`, the same journal also retires the vendor trees that the mappings supersede. An interrupted apply rolls back uncommitted promotions, restores uncommitted retirements, and clears transaction staging before retrying. Apply decides which destinations need installing and which legacy stages to retire after that recovery, under the same claim. Recovery preserves an independently created destination, never overwrites edits, and handles changed trees as follows:

- A promoted package that was deleted or moved away is already rolled back. So is one already moved to the recovery directory, including when it was edited there.
- A promoted package that changed at its destination, including a copy with the same bytes but a new directory identity, reports `recovery_conflict`. Delete it, or move it outside `.agents/.acr-transactions` to keep it, then retry. Copying a project also changes the identity of staged packages; delete each one the conflict names.
- A superseded package keeps its edits through rollback. The retry then refuses with a content hash mismatch; save the edit elsewhere, restore the locked content, and retry.
- A superseded package that is missing reports `recovery_conflict` because the restored lock still declares it. Return it to the named path and retry. Deleted legacy staging needs no restoration.

On coexistence apply, a legacy `.agents/.acr-vendor-*` stage is retired when its temporary name, private directory mode, complete tree, file modes, and bytes match a package in the current vendor plan. Dry-run and apply report each such stage as `legacy_vendor_staging_retirement`. Other candidates are reported as `ambiguous_legacy_vendor_staging` for inspection. This includes partial stages and copies of older package contents that the current vendor plan cannot verify.

Rolled-back promotions and committed retirements retain the original package directories under `.agents/.acr-recovered-vendors-<transaction-id>/`. Their files stay reachable if an editor still has them open when the journal is retired. Inspect these copies before removing them, and close any open editors or processes using them first.

For `--map` alone, the schemaVersion 4 ownership journal records the old package directories and their fingerprints before any state is written. If realization records rollback proof for the last-applied receipt, it advances the journal to schemaVersion 5. A canonical journal still rolls back. The realizer commits ownership by renaming it to `vendor-cleanup-<transaction-id>` and syncing the journal parent before moving any package. Recovery of that name checks the committed lock and resumes cleanup under the checkout claim. The journal becomes disposable staging only after the moved packages still match the recorded fingerprints. ACR versions that do not support the recorded version refuse it with `unsupported_journal_version`. Run `acr realize` with a version that supports the journal in the owning project before downgrading.

If rollback needs to restore comparison evidence from the last-applied receipt, matching file contents and permissions are not enough. ACR checks file generations, including for tracked files that lost ownership without being rewritten. When ACR cannot verify a file generation against the journal, it names the affected file and leaves the journal pending. Keep the file, receipt, and journal intact and seek recovery assistance.

Dry-run and check never create a claim or recover. A canonical journal or committed vendor cleanup is `pending_transaction`. A `.staging-*` directory is reported as `stale_transaction_staging` and remains non-blocking. Unsupported journal versions fail closed. The project filesystem must provide working advisory `flock`; `transaction_lock_unavailable` has no unsafe fallback.

Human-readable output goes to stdout. `--json` writes one success envelope whose `command` is `migrate` and whose `result` is the schemaVersion 3 migration report. A blocked finalization carries the same report in the failure envelope's `result`, so exit `4` names its cause instead of requiring two runs to be diffed. Diagnostics stay on stderr.

## Inputs

The inventory reads:

- `tessl.json`
- `.tessl/plugins/<workspace>/<package>/{.tessl-plugin/plugin.json,tile.json,tessl-package.json}` and the package `rules/`, `skills/`, and `hooks/` trees
- `.tessl/RULES.md`
- native agent outputs Tessl wrote under `.claude`, `.codex`, `.cursor`, `.gemini`, `.github`, `.vscode`, `.openhands`, and the shared `.agents/skills` surface
- MCP server maps in `.mcp.json`, `.cursor/mcp.json`, `.codex/config.toml`, `.vscode/mcp.json`, `.github/mcp.json`, and `.gemini/settings.json`

`plugin.json` is authoritative when both manifests exist. If both declare the same rule or skill ID with different paths, inventory keeps the plugin path and marks the artifact `ambiguous`. A rule or skill declared by only one manifest is not ambiguous for that reason. `tile.json` cannot express hooks, so plugin-declared hooks are not a disagreement. See the [manifest reader contracts](testing.md#tessl-manifest-reader-contracts) for how inventory differs from producer conversion.

## Ownership markers

Tessl-owned content is recognized by:

- Markdown heading suffix `<!-- tessl-managed -->` (no closing marker)
- RULES.md includes `@plugins/<workspace>/<package>/rules/<id>.md`
- structured ledgers `tessl.hooks."<workspace>/<package>"` and `tessl.native."<workspace>/<package>"`
- dispatcher `tessl hook run --plugin-path=… --event=… --agent=… --schema-version=1` at the head of the command
- native names `tessl__<skill-id>` and `.cursor/rules/tessl__rule__<workspace>__<package>__<rule-id>.mdc`
- gitignore block `# === Tessl-generated artifacts (managed by …) ===` … `# === end Tessl-generated artifacts ===`
- `${TESSL_PLUGIN_DIR}` in plugin hook commands

Native `tessl__*` skill paths are usually symlinks into the plugin tree. The inventory records those paths in `natives[]` and never follows them; `RootSnapshot` rejects a symlink at the leaf.

## Normalization

Rules take activation from the plugin-tree source file, not the Cursor `.mdc`. Tessl prepends `alwaysApply: true` onto every `.mdc`, including source files whose frontmatter says `alwaysApply: false`. `alwaysApply: true` maps to `activation.mode: always`. `alwaysApply: false` plus `applyTo:` (aliases `globs:`, `paths:`) maps to `mode: paths` with the comma-split glob half of `"<globs> — <prose>"`. The prose half and `description:` have no v1 field and are recorded in `lossy`.

The same `.mdc` is a drift detector: strip exactly one frontmatter document plus one separator newline; the remainder must equal the source bytes.

Skills are directory artifacts. The digest is `sha256` over the sorted `(relative POSIX path, exec bit, content hash)` triples of the plugin-tree files. Sibling scripts stay inside the skill directory. Tessl has no standalone script class, so `artifacts.scripts` from this inventory is empty.

Hooks come from `plugin.json` `hooks` and `nativeHooks`, never from native dispatcher entries. Consensus hooks and Claude Code and Codex native hooks use groups with a nested `hooks` array. Cursor native hooks require a flat `{"command":"..."}` entry. An entry combining `command` and `hooks` fails migration. Command parsing is a closed grammar: `{command: bash, args[]}` whose `args[0]` is `${TESSL_PLUGIN_DIR}/<relpath>`, or `bash "${TESSL_PLUGIN_DIR}/<relpath>"` or, for execution through the script's shebang, `"${TESSL_PLUGIN_DIR}/<relpath>"`, optionally followed by whitespace-separated literal arguments (for example, `session-end`). An unsupported command is reported under its script's name when it names a `${TESSL_PLUGIN_DIR}/` script. A `Bash` matcher on `PreToolUse` maps to `tool: shell` and compares equal only to an ACR hook declaring it. Native event spellings map through the [adapter vocabulary](adapters.md). A consensus declaration covers every selected agent. A native invocation must be declared for each selected agent to finalize. Matching declarations collapse to one logical hook. Migration identifies each invocation by its package-relative script path, normalized event, argument list and tool restriction, regardless of its ACR manifest ID.

The comparable object for #2 and #8 is the sorted list of `(package, kind, id, activation, event, digest)`. It contains no native filename. The v2 package OS allowlist does not change a hook's effective identity. Hooks with the same script path, event, arguments, tool restriction and content compare the same across manifest versions. A shell-restricted hook and an unrestricted one are different invocations. Multiple ACR IDs registering one Tessl invocation produce a `registration-count` difference.

## Classification

Package `packageMapping` is `github-mapped` only when the plugin manifest states an explicit `repository`. The inventory never derives a GitHub URL from the Tessl package name. Absent evidence, mapping is `unmapped` and `mappingCandidate` carries `github:<tessl-identity>` as a hint for #2's `--map`. `tesslIdentity` stays beside `name` because a mapped ACR identity can differ from the Tessl identity.

| Kind | `migratable` | `ambiguous` | `unsupported` |
| --- | --- | --- | --- |
| rule | declared, readable, activation parses | manifests disagree on path; `.mdc` drift; `applyTo:` with no parsable glob half; RULES.md names a missing file | — |
| skill | declared, `SKILL.md` present, tree readable | two packages claim one `tessl__<id>`; native copy diverges from the plugin tree; declared with `SKILL.md` absent (`missing-skill`) | tree escapes the project root. A skill that is both unsupported and duplicated stays unsupported. |
| hook | command matches the grammar, event in v1 | a selected agent lacks the invocation | event outside v1; command outside the grammar; group matcher other than `Bash` on `PreToolUse` |

A declared `SKILL.md` that exists but cannot be read fails the inventory. `missing-skill` is the absent-file case. A declared rule or skill path that is not a package-relative POSIX path, and a native JSON or TOML config that cannot be decoded, also fail the inventory.

`unmapped` paths have no v1 home: `.tessl/RULES.md`, the gitignore Tessl block, `tessl-package.json`, `.tessl/plugins/**` files unreachable from a declared artifact, symlinked entries under `.tessl/plugins/**` (`plugin-symlink`), and orphan `tessl__*` natives under adapter rule and skill roots that no installed package claims (`orphan-tessl-native`).

Shared skill entries and MCP servers are classified per entry in `sharedSkills[]` and `mcp[]`, never by file presence.

`preserved` reuses the #6 include graph and records unmanaged Markdown prefixes, user hooks beside Tessl dispatchers, `.claude/settings.local.json`, and extra files in a copied native skill directory. User-authored native rules and skills beside Tessl natives are not enumerated. Include-graph nodes under a package root and `.tessl/RULES.md` itself are dropped before that pass: they are already artifacts or `unmapped`, never user content. Extra content inside a `<!-- tessl-managed -->` heading span (through the next same-or-higher heading, or EOF) is `ambiguous` and retained.

A non-empty `lossy` list means the normalized configurations are not equivalent. That blocks #8 finalization and leaves #2 coexistence unblocked.

## Report shape

The inventory report's `schemaVersion` is `2`; the coexistence and finalization report is graded apart and is at `3`. The payload is Go structs, never `map[string]any`. Packages sort by `name`, artifacts by `(kind, id)`, and every path slice POSIX-lexically. Inventory version 2 adds `sharedSkills[]` and `mcp[]`. Migration report version 2 added `blockers[]`; version 3 adds `acceptedChanges[]` and the optional `acceptance` bundle.

Coexistence and finalization text quote package-derived values and escape control characters. The text report also quotes free-form detail carried by notes, blockers and accepted changes. Any quoted value or detail over 128 bytes of input ends with `...[truncated]` inside the quotes. Use `--json` to read the original identities and evidence, including any text shortened for display.

The example below is the **inventory** report for `acr migrate tessl --dry-run --json` when an [embedder runs ACR without a GitHub client](../internal/migrateapp/application.go). The shipped binary resolves mappings and returns the migration report instead.

```json
{
  "ok": true,
  "command": "migrate",
  "result": {
    "schemaVersion": 2,
    "dryRun": true,
    "wrote": false,
    "agents": [
      {"id": "claude-code", "covered": true, "evidence": [".claude/settings.json", ".claude/skills/"]},
      {"id": "gemini", "covered": false, "evidence": [".gemini/settings.json"]}
    ],
    "packages": [
      {
        "name": "example/alpha",
        "tesslIdentity": "example/alpha",
        "version": "1.0.0",
        "manifest": "plugin.json",
        "packageMapping": "unmapped",
        "mappingCandidate": "github:example/alpha",
        "artifacts": [
          {
            "id": "always-rule",
            "kind": "rule",
            "classification": "migratable",
            "activation": {"mode": "always"},
            "digest": "sha256:…",
            "natives": [".cursor/rules/tessl__rule__example__alpha__always-rule.mdc"]
          }
        ]
      }
    ],
    "sharedSkills": [
      {
        "path": ".agents/skills/tessl__review-change",
        "kind": "symlink",
        "target": "../../.tessl/plugins/example/alpha/skills/review-change",
        "skillId": "review-change",
        "package": "example/alpha",
        "disposition": "removable"
      }
    ],
    "mcp": [
      {
        "path": ".mcp.json",
        "container": "mcpServers",
        "key": "tessl",
        "fields": ["args", "command", "type"],
        "digest": "sha256:…",
        "disposition": "canonical",
        "reason": "canonical-tessl-entry"
      }
    ],
    "preserved": [{"path": "AGENTS.md", "reason": "unmanaged-prefix"}],
    "unmapped": [{"path": ".tessl/RULES.md", "reason": "tessl-index"}],
    "ambiguous": [],
    "unsupported": []
  }
}
```

`agents[]` lists Tessl per-agent native trees that have evidence. Migration equivalence covers `claude-code`, `codex`, and `cursor`. The migration targets `gemini`, `github`, `vscode`, and `openhands` remain uncovered. An uncovered agent is an unsupported *target*, not an unsupported artifact. #2's equivalence gate is the covered intersection. `.agents/skills` is not in this list: it is a surface with computed coverage, reported in `sharedSkills[]`.

`.agents/` is shared: Tessl writes `.agents/skills/tessl__*`, ACR writes `.agents/skills/acr__*` and owns `.agents/registry.lock` and `agents.yaml`. Finalization works by positively identified file, never by directory. `.agents/registry.lock`, `.agents/vendor/**` and `.agents/.acr-transactions/**` stay unreachable from every producer: an adapter target under `.agents` is refused as before, and the shared surface goes through a separate predicate that accepts only `.agents/skills/acr__…`.

Text output groups migratable, ambiguous, and unsupported artifacts under each package and prints the agent-coverage table plus project-level preserved, unmapped, ambiguous, and unsupported paths. Artifact classification never uses `unmapped`; that bucket is project-level only.

## Deferred

- #11 — migrate a vendored package into a publishable ACR-native repository

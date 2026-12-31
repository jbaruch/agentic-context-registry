# Transactional realization and ownership

ACR separates adapter rendering from filesystem authority. An adapter inspects native agent configuration and emits a complete set of rendered target intents. The realization engine validates those intents against the project and the previous ownership ledger, produces a deterministic plan, and applies the plan as one rollback-capable transaction.

Preservation-safe Markdown and structured-configuration compilation is implemented by `internal/preserve` (issue #6). Native destination choices and agent-specific rendering remain tracked in issue #12. Adapters cannot bypass the generic transaction and ownership checks described here. See [`docs/preservation.md`](preservation.md) for marker, graph, JSON, TOML, classification, and transition details.

With Grok, Claude Code and Cursor selected in a trusted Linux or macOS Git checkout, Grok runs its native package hook once, including when launched inside Claude Code or Cursor. With default imports, all three share package skills in `.claude/skills`. When Copilot reuses Claude Code hooks alongside Cursor, launch Copilot with `CURSOR_VERSION` unset. See [Grok hook delivery](adapters.md#grok).

## Native Windows project subset

This subset is experimental and outside the 1.0 contract; see [compatibility](compatibility.md#platform-support).

On Windows AMD64, use Git for Windows and a standalone checkout on a fixed
local NTFS volume. Start with an existing `agents.yaml` that selects only
`codex` and sets `freshness: none`. Leave shared skills and tracked realization
off. Install an explicit remote GitHub package compatible with Windows. This
subset accepts rules and, for v2 or v3 packages explicitly listing `windows`, Codex
`pre-tool-use` hooks with `.ps1` paths. The install realizes it unless `--lock-only` is given. Then use `acr check` to see pending realization work,
`acr realize` to apply it, and `acr uninstall SOURCE` to remove its ownership.
Uninstall leaves unrelated instructions and Codex configuration in place.
Ordinary writable data uses the native Windows file mode. ACR refuses metadata
it cannot preserve.

Realization registers the hook in Codex configuration and writes its script
and translators. Hook execution requires a PowerShell-backed, trusted Codex
session. The native lifecycle and enforcement fixtures do not launch Codex.
WSL is a Linux target. It uses direct-exec hooks from Linux-compatible
packages, not the Windows override.

These commands do not enable setup, update, reconciliation, linked worktrees,
local or vendor sources, skills, standalone scripts, or other hook types. Native mutations leave a
stable claim file under `.git` and use the existing transaction journal.
Windows removal stages the original file in the v6 journal so a failed
mutation can restore its identity and ACL. If a previous process left a pending
journal, preserve the checkout, journal and Git fence. Run plain `acr realize`
in the owning checkout to recover a supported journal and validate the restored
state before applying. `acr check` and `acr realize --dry-run` report the pending
journal without recovering it.

## Adapter boundary

`internal/adapter` (issue #10) is the versioned boundary adapters render through; it defines the `Adapter` interface, the data-only `Output` kinds, and `compileOutputs`, the sole trusted bridge that turns adapter output into the `Intent` values this document describes. Adapters never construct `Intent` directly and never set its merge-binding fields (`ObservedHash`, `ManagedIntact`, `ManagedOnly`, `PreservedContent`) themselves; `compileOutputs` derives them from a registered `SharedCompiler`'s proof, and both kinds needing one fail closed without it. See [`docs/adapters.md`](adapters.md) for the full contract, the capability preflight (`unsupported_adapter_capability`), and the golden-fixture harness.

The planner verifies the observed hash, the integrity of managed entries and the presence of each preserved fragment in both the observed and rendered bytes. Merging into an unowned file or promoting a generated file requires a nonempty fragment. For an already shared target, the compiler can instead certify `ManagedOnly` when the file contains only verified managed entries and structural syntax. Missing proof still conflicts.

## Ownership states

- `generated-only`: every meaningful byte or structured entry in the target is owned by ACR. An untracked target is locally Git-excluded.
- `shared`: ACR owns only the ledger entries; unmanaged content remains authoritative project source and is never locally excluded.
- `unmanaged`: ACR has no deletion or overwrite authority. Unmanaged targets are not written to the ledger.

Generated-only output that gains unmanaged content moves through a `promote` plan. A shared target stays shared during realization, even after the last unmanaged entry disappears. ACR reports a `merge` to update the ledger and keeps the file visible to Git. If the observed file disappears before planning, the merge conflicts.

`acr realize` recreates a missing generated-only Markdown file such as `AGENTS.md` from the current package contributions. If the file exists, ACR still verifies the ledger-owned markers and their content.

### Adopting output after a lost ledger

Restore a missing lock from backup when available. On Unix, follow the printed install sequence to authorize local directories, resolve the declared packages, write the lock and realize the selected agents. Windows Codex can use a lock rebuilt on a supported Unix host. Packages following `latest` may advance.

Install saves dependency changes before realization checks native files. If realization refuses, the declaration and lock can already be in place. Realize, install and freshness can adopt a file whose bytes and executable bits match the locked output. Without a ledger, as in a fresh clone, ACR also treats these as its own older output and updates them to the current release:

- The exact `acr__` path the selected adapter generates for a skill tree, hook or script, excluding the coordinator's shared tree under `.agents/skills`. A ledger that omits such a path means someone else wrote the file, so it stays.
- Validated Markdown markers claimed by current contributors.
- [Native hook commands](preservation.md#json-and-toml) in the corresponding package and artifact namespace.

Without a ledger or a local receipt, nothing tells an older release from an edit inside these outputs, so local edits there can be lost. When the local receipt records the earlier bytes, an edit stops the command before any write. Any other differing file is kept, and install lists the paths to move elsewhere before repeating the same command. Personal settings and prose in shared files are preserved during a merge.

When rebuilding a missing ledger, ACR requires each remaining receipt path to appear in the new ledger, in a verified layout migration that retires the file, or under an artifact the same agent still receives under a new file name. Install also lists surviving generated files from the receipt for artifacts or agents the current selection drops. Moving them aside preserves them for inspection. Earlier outputs omitted from the receipt can survive recovery. An unexpected file in a skill tree still fails native validation. Move it outside the skill tree after reviewing its contents. A leftover `.cursor/hooks.json` returns as `shared` because Cursor treats an existing `version` field as the project's.

A separately named Git-tracked hardlink to a generated target blocks recovery.

## Plan operations

Plans use the following stable operation names:

| Operation | Meaning |
| --- | --- |
| `create` | Create a missing generated-only target |
| `update` | Replace unchanged, wholly owned output |
| `merge` | Change only adapter-rendered ownership inside a shared target |
| `preserve` | Explicitly retain an unchanged target |
| `promote` | Move generated-only output to shared ownership |
| `conflict` | Refuse a write or removal because authority or preconditions are insufficient |
| `remove` | Delete proven wholly owned output, or remove final managed entries while retaining a shared file |

File bodies are intentionally omitted from JSON plan output. Paths, before/after hashes, ownership transitions, modes, reasons, and Git-exclusion changes remain reviewable.

## Ownership ledger

`.agents/registry.lock` stores a `realization` object alongside immutable dependency resolutions:

```yaml
realization:
  schemaVersion: 1
  targets:
    - path: .claude/rules/team-guidance.md
      mode: 420
      ownership: generated-only
      outputHash: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
      excluded: true
      entries:
        - source: github:example/team-context
          artifactId: team-guidance
          artifactKind: file
          sourcePath: rules/team-guidance.md
          adapter: claude-code
          adapterVersion: 1.0.0
          managedHash: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

Each target records the complete output hash and ownership composition. Each owned entry records its dependency source, logical artifact and source path, ownership granularity, adapter identity/version, and managed-content hash. Paths under `agents.yaml`, `.agents`, and `.git` are reserved and can never be authorized as adapter targets. The machine-readable shape is part of [`schemas/registry-lock.schema.json`](../schemas/registry-lock.schema.json).

A shared-surface target carries `owner: coordinator` and lives only under `.agents/skills/acr__…`. The discriminator and the path prove the same thing: a coordinator-owned target elsewhere, or a shared-surface path with no owner, is refused rather than resolved.

ACR writes ledger version 1 for ordinary adapter ownership. A coordinator-owned target requires at least version 2. Any entry whose source selects a plugin, such as `github:example/tools#review`, requires at least ledger version 3 and outer lock version 7. An npm ownership entry requires ledger version 4 and outer lock version 8, even after its declaration and resolution have been removed. This includes ownership carried forward for an omitted adapter during `acr realize --agent`. A skills-sh ownership entry requires ledger version 5 and outer lock version 9 wherever that entry is retained. Its full source includes the skill selector. Native names begin with `acr____skills-sh__` and stay stable across commit changes and directory moves. Tessl ownership requires ledger version 6 and outer lock version 10, including retained entries. Its native names use the `acr____tessl__` prefix to distinguish them from other sources. The checkout-local receipt uses the same ledger format. Readers accept versions 1 through 6 and refuse a ledger whose contents require a higher stamp.

## Checkout-local evidence

`.agents/.acr-applied.json` records the generated-only targets this checkout last successfully applied. Git can replace the committed ledger during a pull without changing ignored native files; the receipt retains the hashes needed to distinguish those old outputs from user edits. The optional `shared` array records shared targets so a missing-lock rebuild can check their managed blocks and configuration entries. These hashes can only block a rebuild. Older receipts can lack this field. Each linked worktree has its own receipt. Non-Git projects use the same path.

`internal/realize` owns the receipt schema and writes it through the realization journal. Writers use `schema_version: 2` for file-only evidence and version 3 when the receipt also contains directory evidence. The reader also accepts version 4 receipts written by a development build and ignores their obsolete lock checksum. Version 1 receipts are unusable evidence and fall back to committed comparison, without upgrading or trusting their historical hashes. The JSON object requires `schema_version`, `ledger`, `checkout` and `files`. The nested ledger uses the content-based `schemaVersion` described above (1 through 6), with the same target shape. Every target must be `generated-only`; a single `file` entry's `managedHash` must equal its target's `outputHash`.

`checkout` records the checkout root directory's `device` and `inode`. Each item in `files` requires `path`, `device`, `inode`, `size`, `mtime_seconds`, `mtime_nanos`, `ctime_seconds` and `ctime_nanos`, obtained from `os.Stat`/`syscall` metadata on Darwin and Linux after native outputs are applied. File bindings correspond exactly to the ledger's targets. Readers require the live checkout identity and each target's complete metadata to match before accepting its receipt hash. Missing, changed or unavailable metadata grants no receipt permission for that target; committed comparison still applies. An older CLI generating B and a user restoring A's bytes, Git switching a tracked output away from A followed by restoring A, and mixed backup restores invalidate the file binding even when the hash and mtime are restored. A receipt copied from another checkout fails its checkout binding. Platforms without this metadata write no target evidence.

Readers walk the exact JSON schema and validate the ledger and file bindings, rejecting duplicate or case-variant keys, unknown fields, nulls, wrong types, missing required fields, canonical duplicate target paths, invalid hashes, unsupported versions, malformed JSON and trailing values as unusable evidence. Optional ledger targets, owner and excluded fields may be omitted, but never null.

The committed ledger determines ownership, planning paths, adapter coverage, omission, retention and deletion. For a committed generated-only target, unchanged live bytes and mode may match either the committed tuple or an eligible receipt tuple, preferring the committed match. Receipt eligibility requires the same canonical destination, target owner and complete artifact identity set (source, artifactId, artifactKind, sourcePath and adapter). Hashes and adapterVersion are comparison data. A receipt never mixes a hash from one tuple with a mode from another. A receipt alone authorizes no write or deletion. The [Cursor rule migration](#cursor-rule-migration) also verifies the committed replacement and the former projection. When rebuilding a missing ledger, ACR also checks whether the receipt names paths outside the proposed ledger and reports them before replacing the receipt. The compiler uses prior entry hashes only when the complete observed file matches eligible evidence, retaining committed ownership and attribution.

### Cursor rule migration

When package rules move to `AGENTS.md`, ACR removes the old `.cursor/rules` files it wrote, also after a pulled lock or a lost ledger. It keeps and reports an edited file, and a tracked one unless the project sets `track_realized`; review it, move it outside `.cursor/rules` and retry. A full realization likewise removes an untracked skill copy it wrote when another tree now serves that agent. If ACR cannot verify a copy as its own, it reports the files; move them outside the discovery tree and retry.

### Rolling back Codex and Cursor hook adapters

When rolling back from adapter 1.1.0 to the preceding 1.0.x adapters, keep the current `.agents/registry.lock` and native output in place. Run the older ACR CLI’s `acr realize`, followed by `acr check`, before restoring historical project state. The current lock still records ownership of `.codex/hooks/acr-hook.py` and `.cursor/hooks/acr-hook.py`, allowing the older CLI to remove them and restore its hook definitions. After both commands succeed, restore any required historical `agents.yaml`, lockfile and corresponding tracked shared configuration together, then run the older CLI’s `acr realize` and `acr check` again.

Do not restore the historical lock first. That removes the translator ownership records before cleanup; the local receipt cannot authorize their deletion. The older CLI can then report a current state while leaving orphan translators. A later upgrade [adopts](#adopting-output-after-a-lost-ledger) an orphan that still holds the bytes it writes, and fails with `realization_conflict` on one that differs. To remove the orphans with the older CLI instead, restore the matching upgraded lock and shared configuration before performing the ordered rollback. Preserve edited files and resolve reported conflicts; do not grant receipt-only files deletion authority.

### Receipt maintenance

The receipt has no authenticated provenance. Someone who deliberately fabricates same-identity evidence containing an edited file's exact hash, mode, live checkout identity and file metadata can cause that edit to be accepted and replaced. Metadata binding prevents accidental stale-evidence replay; it does not authenticate the writer. The receipt is local historical evidence, not a security boundary against its own writer.

A successful full realization maintains the receipt with the applied generated-only ledger. An explicit `--agent` selection replaces only the processed agents' evidence and keeps only eligible omitted agents' actual prior evidence, even if the incoming lock already records newer output. Coordinator targets follow the shared-surface selection boundary. Deleted targets and targets promoted to shared ownership leave the generated-only ledger. Failed or conflicting runs never seed evidence from observed files. A converged legacy checkout can run the upgraded CLI before pulling a lock bump to establish evidence.

The receipt and `.agents/.gitignore` (containing the anchored rule `/.acr-applied.json`) participate in the same journal as outputs and dependency state. Existing ignore-file content and permissions are preserved; the rule is installed before the receipt. The ignore file converges when a canonical receipt rule occurs after every unescaped negation. A later unrelated negation may cause one appended canonical rule; subsequent converged runs leave auxiliary files untouched. Preparation rechecks eligible target bindings under the apply claim. The transaction verifies every state file against its preparation bytes, permissions and existence before any write, including an intended no-op, and refuses stale state with retry guidance. Parent paths are validated and existing mode-000 state files are refused before opening; deliberately restore readable permissions and retry.

When the native plan has no changes, the receipt is rendered and compared before journaling. Fully converged receipt and ignore files remain untouched, without journal creation or writes. Missing, stale, corrupt or wrong-mode receipts still receive transactional maintenance. Plans with native mutations render the receipt after output renames establish final file metadata; its actual after-hash is durably journaled before the receipt write. Both auxiliary files use regular-file reads bounded at 32 MiB and reject symlinks. Check and dry-run treat an oversized receipt as unusable evidence and fall back to committed comparison; old outputs after a pulled lock bump can still conflict. Apply refuses an oversized receipt before journaling because its before-image exceeds the supported bound: back up/remove the named local receipt and retry `acr realize`, preserving `.agents/registry.lock`. Oversized ignore files and other I/O or unsafe-path failures remain refusals in every mode.

By default, successful `acr realize`, the realization phase of `acr uninstall`, non-finalizing `acr migrate tessl` coexistence apply, and install-mode freshness maintain the receipt and ignore rule. `acr migrate tessl --finalize` leaves both unchanged; a subsequent realization may refresh them. Check, dry-run, none/outdated freshness, and [tracked realization](#tracked-realization) do not maintain them. Auxiliary-only maintenance does not report native drift or request agent restarts. Receipt and ignore-file maintenance is excluded from returned realization operations and change counts. Rollback and crash recovery restore these files with the other transaction files. Restoring outputs may change their metadata and invalidate old evidence; recovery never invents a new binding.

An interrupted uninstall rolls back before commit and resumes vendor cleanup after commit. Vendor migration can compensate for a cleanup failure during the original apply. That restoration recovers native outputs and dependency state while leaving `.agents/.gitignore` and independent receipt edits in place. If the forward migration used a receipt to compare an older local output against a newer committed target and then displaced that proof, the rollback journal records the forward receipt generation and the proven output generations. Once product restoration is verified and synced, rollback can rebind that prior evidence to restored outputs, but only while the receipt still matches the exact generation written by the forward run. An independently deleted, edited, or replaced receipt is never overwritten.

The rebound receipt does not expand ownership. It supplies comparison evidence only for a matching checkout, file generation, destination, and artifact identity in the restored committed ledger. Without verified proof, recovery does not create a new binding. The next check uses the restored state without auxiliary writes, and the next ordinary realize refreshes the receipt and maintains the ignore rule. Genuine generated-file edits remain conflicts.

The receipt never enters the committed lock or generated-target inventory. ACR never stages it and refuses an already tracked receipt, including filesystem aliases of case-insensitively matching indexed spellings, with guidance to run `git rm --cached -- .agents/.acr-applied.json`. Index queries and metadata inspection are limited to those spellings. Hardlink-alias detection is best effort within those candidates; unrelated tracked paths are not scanned. Keep `.agents/.gitignore` when later initializing a non-Git project as a repository so ordinary staging still excludes the receipt.

### Empty native directories

A version 3 receipt adds a nonempty `directories` array sorted by canonical project-relative `path`. Each item requires `path`, `device`, `inode`, `birth_seconds` and `birth_nanos`. ACR creates directories in place with checkout-confined `mkdir`, preserving the destination parent's normal ACL and setgid inheritance. For generated native outputs, ACR observes the new directory's identity immediately after a successful `mkdir`, on macOS and on Linux filesystems that report creation time. If identity is unavailable, ACR records no ownership. Finding an existing directory or receiving an already-exists error does not confer ownership. The journal writes this evidence with the rest of the checkout-local receipt, and a subset realization carries evidence for omitted outputs while their directories still match. Version 2 receipts supply no directory evidence.

After a successful uninstall, install or realization, ACR tries to remove matching empty parents of removed or already absent generated files, deepest first. This covers a version change that drops a skill or hook, including a rollback, and an agent removed from `agents.yaml`. It leaves native container and shared surface roots alone. It preserves directories that are nonempty, still needed, symlinked, or without usable checkout-local evidence, including preexisting directories and replacements that do not match the recorded identity. Dry runs, failed commands and tracked realization do not prune. Cleanup is best effort and nonrecursive. ACR rechecks directory identity just before requesting directory-only removal, which verifies emptiness in the same syscall. An interruption or a failed cleanup of temporary package files after commit can leave empty directories, and later commands do not remove them. Pruning is the last step before ACR releases the project claim.

The project claim coordinates ACR commands, but not other processes renaming directories. A process that swaps the exact generated directory name between successful `mkdir` and the first identity observation can cause ACR to record a replacement's identity. A swap at that name after the final identity check but before directory-only removal can cause ACR to remove a different empty directory. Neither operation can recursively delete contents.

Missing, corrupt or unsupported evidence grants no additional overwrite permission: ACR falls back to the committed-ledger comparison and supplies recovery guidance when it refuses. Missing evidence is normal on first use, and a safe successful realization seeds it. ACR cannot reconstruct evidence lost before an upgrade or after deletion. If a checkout already pulled a bump without usable old evidence, review/back up edits, delete only the listed generated-only files, and run `acr realize` once. Preserve shared files and `.agents/registry.lock`; see [troubleshooting](troubleshooting.md#conflicts-and-ownership).

## Shared skill surface

Session-start freshness reports a conflict if local agent settings would require changing the project’s shared skill layout. Run `acr install` when the project still has unlocked dependencies, or a full `acr realize` when its lock is complete.

`.agents/skills` is a surface any generic consumer reads, not an agent tree. A project whose `agents.yaml` sets `sharedSkills: true` gets one coordinator-owned copy of every package skill at `.agents/skills/acr__<workspace>__<package>__<skill>`, with the same content and modes a per-agent skill tree receives, ledger-owned and hash-verified like any other target. Rules and hooks stay out of it: a generic consumer has no hook runtime and no rule-activation vocabulary. Codex, Cursor, Grok, Copilot and Antigravity also load the surface, so they normally reuse it. Cursor and Grok reuse this copy even when their compatibility settings cannot be read. Claude Code still writes `.claude/skills` (see [skill layout](adapters.md#skill-layout)).

The surface is compiled by the coordinator, not by an adapter, and validated through a predicate separate from the adapter boundary's. `realize.ValidateTargetPath` keeps refusing every `.agents` path, so no package can name `.agents/registry.lock`, `.agents/vendor/**` or `.agents/.acr-transactions/**`; `realize.ValidateSharedSurfacePath` accepts only `.agents/skills/acr__…`, and the engine's ledger, planner, transaction and journal checks accept either.

Ownership follows the same rule `--agent` already follows for per-agent outputs. An invocation covering every configured agent owns the surface and re-derives it; a temporary `--agent` subset omitting one leaves the surface exactly as it is, so no entry is orphaned. `acr uninstall` realizes across the configured/ledger union and therefore removes the uninstalled package's shared entries; clearing `sharedSkills` retires the whole surface through the ordinary removal path.

An existing file or directory occupying an `acr__…` path is a realization conflict: nothing is overwritten. `.agents/skills` being a symbolic link is refused, because ACR writes real files there and never writes through a link it does not own.

## Modes and transaction boundary

- Dry-run returns the complete plan without writing files or the ledger.
- Check returns a changes result for any non-empty conflict-free plan and a conflict result for unsafe state.
- Apply takes an exclusive non-blocking project transaction claim, recovers any prior complete journal before planning, preflights every target hash, and writes through same-directory temporary files.

Before the first target rename, before-images and their hashes, sizes, modes, and planned after-hashes are synced below `.agents/.acr-transactions/.staging-<id>` and atomically renamed to a canonical journal. Native files, Git exclusion changes, `agents.yaml`, `.agents/registry.lock`, `.agents/.acr-applied.json`, and `.agents/.gitignore` are one recovery unit. The writers in `internal/realize` use schemaVersion 1 for file-only journals, 2 for vendor promotion or retirement, 3 for journals with `exclusionEdit`, and 4 for post-commit vendor cleanup. The vendor cleanup writer atomically promotes a v4 journal to v5 when it records `appliedRollback`. That field records the installed receipt generation and the generations of receipt-compared targets. Targets with no mutation entry are verified during compensation but never rewritten.

When vendored uninstall prunes a declaration without changing the registry lock and the package tree still exists, `internal/realize` writes a v7 cleanup journal. It records the verified lock hash and mode as `retainedLock` instead of writing or rolling back the lock. A v8 uninstall journal binds cleanup to the hash and mode of both committed dependency files, including a retained lock when applicable. It can record an absent package so recovery can remove empty parents without touching a tree that appears later. After the commit rename, uninstall always rolls cleanup forward.

Recovery accepts valid v1–v5, v7, and v8 journals without upgrading them. Version 6 records Windows file removal identity (`originalRemoval`). Recovery of a v6 journal requires a build that supports that format. Recovery rejects unsupported versions, `vendor-cleanup` outside v4/v5/v7/v8, `exclusionEdit` in v1/v2, `appliedRollback` outside v5/v7, and `retainedLock` outside v7/v8. Legacy Git entries without `exclusionEdit` recover only from a verified before-state. The journal is removed only after all final state bytes are durable.

Native validation accepts ordinary directories, including empty ones left by file removal or already present in a skill tree. ACR removes only the [empty directories it can prove it created](#empty-native-directories). Validation walks every descendant leaf: unknown files, symlinks, special entries, and inspection errors still fail. A previously ledger-owned whole file may pass validation so the planner can check its recorded hash and mode, including when it was modified. File removals and ledger updates remain in the same transaction and roll back together on failure; existing directories keep their permissions through rollback and recovery.

The Windows file-transaction writer uses schemaVersion 6 when it records `originalRemoval`. Version 5 is allocated separately to last-applied receipt rollback proof. A v6 journal contains at least one file removal and binds every removed file to its original NTFS volume, file identity, and security descriptor. It can also carry a Git exclusion edit. Recovery rejects `originalRemoval` under any other version and leaves valid older journals in their original format. A Windows recovery that needs this identity cannot reconstruct it from an older byte-only removal record.

A rollback retry restores targets that match the after-state, leaves targets already at the before-state alone, and fails with `recovery_conflict` without touching anything when a target matches neither. Unsupported journal versions fail closed. Dry-run and check inspect for pending rollback or committed cleanup before loading project state or fetching packages. They recheck while planning and report incomplete `.staging-*` residue without deleting it. They never claim or recover a transaction. Mutating commands remove stale staging under the claim. A realization that finds the lock missing leaves staging intact. Filesystems must support advisory `flock`; ACR waits for a live writer to release its lock or for the waiting command to be interrupted. After acquiring the lock, ACR evaluates any persistent fence. It can clear a retired journal’s leftover fence automatically and reports a blocking fence without waiting. Unsupported lock semantics return `transaction_lock_unavailable` with no fallback. While a regular `tessl.json` is installed, a plan targeting `.tessl/**` or a `tessl__*` native path is refused as `tessl_owned_target` at exit `4` by `acr realize` and `acr check`.

After finding a valid rollback journal, `acr realize --dry-run` without `--agent` reports no agents selected if the project state and ledger validate and no agents are configured. This preview does not recover anything. For interrupted setup, run plain `acr realize` in the owning project to recover the journal before retrying setup. `acr check` still reports the pending journal, as does a dry-run with an explicit agent selection. Committed cleanup and recovery conflicts take precedence over agent selection.

Realization and migration finalization also claim the directory containing Git's resolved `info/exclude` before reading it for a write. Sibling projects and linked worktrees that share that file may receive `transaction_busy` without changing their outputs or ledger. Retry once the other command finishes. If the diagnostic identifies a pending journal, use `git worktree list` to locate the owning checkout. Retry the interrupted command only in the project that owns the journal so it can recover the shared exclusion file. After `git worktree move`, retry in the owner's new location. Its old path disappearing does not release the shared fence. If journal retirement cannot be synced, the shared fence remains in place until a retry confirms that the journal is durably absent in the owning project. Before removing a linked owner with a pending journal, follow the [retirement procedure](#retire-a-linked-worktree-with-a-pending-exclusion-fence).

Recovery leaves an exact before-state of `info/exclude` alone. It restores or removes an after-state only when its bytes, mode, and installed file generation match the durable journal. Even an unchanged ACR write cannot be recovered automatically if ACR stopped after replacing the file but before recording its generation. Older journals without that proof also fail closed. A `recovery_conflict` for an unproven exclusion leaves the file, its separator receipt, the other targets, the journal, and the shared fence intact. Before reconciling, save any live exclusion separately. Then use the named journal's verified before-image and mode, or restore absence if it records no original file, and retry in the owning project. Recreating the after-state bytes cannot supply the missing proof. Do not remove the journal or fence to bypass recovery.

Ordinary `acr realize` and `acr migrate tessl` hold a non-blocking lock on the existing project directory from authorized recovery through the apply decision. With no transaction residue, no shared Git exclusion fence, and nothing to update, they write no project files. They leave an absent `.acr-transactions` absent and a verified empty directory untouched, even if it is read-only. They still verify package content and check current state, including the local receipt and Git exclusions. The package cache and temporary extraction directory are outside the checkout in the default configuration.

When a command needs a journal claim, it takes the transient `.lock` under the project directory claim, then the shared Git exclusion claim if needed. ACR retires a lock only if the current acquisition created it and still holds the matching lock. It removes only matching, empty claim directories created by that acquisition. Pre-existing `.agents` and `.acr-transactions` directories stay in place. A pre-existing `.lock`, including one left by an interrupted or failed acquisition, keeps its bytes and mode and is reused by later mutations. An idle lock is neither contention nor a pending transaction. This does not change journal recovery or stale staging cleanup.

Claim retirement follows the originally opened directories if the project is renamed. These checks do not guarantee safe removal if another program replaces claim entries independently. Do not delete or replace a claim while another command may be running. Concurrent mutations require ACR processes using the same locking protocol. Mixing older and newer binaries is unsupported.

ACR keeps the selected project directory open from the first recovery and state reads through planning and apply. If the project moves or another checkout takes its name, ACR stops when it detects the change. Any journal already published belongs to the original checkout. It reports automatic rollback only if recovery of the exact canonical journal completes in the owning project. A retirement error does not establish that a canonical journal still exists. Run `acr check --project PATH` against the owning project for a read-only diagnosis. When Git metadata stayed at its recorded location, retry the interrupted mutating command in the owning project to recover a pending journal or finish cleanup.

If the checkout moved together with its Git metadata, `acr check --project PATH` at the new location can report a pending journal but cannot recover it. A persistent exclusion fence can return `transaction_busy` even when no other command is running. Preserve the journal and fence. Return the same checkout and its Git metadata to the original location without overwriting a replacement. Retry the interrupted mutating command there, then run `acr check` to verify the result. If the original location cannot be safely restored, preserve both trees and the records. ACR does not relocate these records.

A linked checkout renamed outside Git can leave its registration pointing to the
old location even though the metadata did not move. ACR reports
`transaction_busy` when it cannot verify that registration under a fence.
Preserve the journal and fence, return the same checkout to its original
location, and retry the interrupted command. Repair the Git registration only
if you can verify it points to the same checkout and metadata.

### Shared Git exclusion records

`internal/realize` owns both companion records beside Git's resolved `info/exclude`. Both are bounded private JSON files written with mode `0600`, and readers require canonical records. The separator receipt uses `schema_version: 1`. The fence reader accepts versions 1, 2, and 3. Writers publish version 2 for ordinary exclusion transactions and version 3 for exclusion transactions with post-commit vendor cleanup. Version 3 has the same before-images and bindings as version 2 but requires a reader that recognizes the committed cleanup journal name. ACR publishes and syncs this fence before applying changes, so readers limited to versions 1 and 2 refuse the shared claim while cleanup can still be pending. Owner preparation can publish version 2 terminal proof after a durable rollback, not while committed vendor cleanup is pending.

| Record | Writer and shape | Reader and retirement |
| --- | --- | --- |
| `acr-exclusion-separator` | Exclusion apply and owner rollback record the separator byte offset plus one, the exclusion SHA-256 digest, and its installed file generation. | The exclusion planner only uses a receipt when the offset points to a newline and the digest and generation match the live file. An unrecognized receipt is left alone and never proves separator ownership. For an unsupported version, the planner reports `unsupported_git_exclusion_receipt_version` and advises using a matching reader. A recognized owned receipt is replaced on a proven rewrite or removed when its separator is retired. |
| `acr-exclusion-journal` | Both transaction writers sync a fence before the first target mutation. It records the journal ID and the project, resolved Git common and exclusion directories, and linked worktree registration directory if applicable, each with its path and device/inode identity. A linked registration also includes its `commondir`-based worktree identity to detect reuse. `exclude` always holds the verified before-state. `receipt` is null if the transaction cannot change it, or holds its verified before-state. Each image records presence, and when present the bytes (base64), byte size, SHA-256 digest, and permission bits (a JSON number). An absent image is `{"exists":false}`. The exclusion image is capped at 32 MiB and the receipt image at 1 KiB. Only a prepared v2 fence includes `retirement`, the SHA-256 digest of the canonical v2 record without that field, domain-separated from the draft proof that did not sync owner rollback. It binds the completion proof to the project, journal, repository, registration and before-images. | The shared claim and reconciliation command validate the schema, image integrity, and live Git binding. Normal owner completion or recovery retires the fence after syncing journal retirement. Explicit reconciliation can retire it only with terminal proof, an absent linked registration, and exact shared before-state. A v1 fence supports normal owner recovery or owner preparation but cannot prove retirement on its own. Unknown versions stay closed until a reader supporting the recorded schema is used. Malformed or unreadable fences also stay closed until the original valid record is restored. This is a fail-closed gate, not an ordinary busy lock. |

Before switching writers, finish or recover pending state in its owning project using a build that supports the recorded journal and fence. Stop writers across all projects and worktrees that share the exclusion directory and switch them together. Do not mix versions or downgrade with pending state. For pre-release drafts with unversioned companion records or v1/v2 journals containing `exclusionEdit`, use the matching safe draft build to drain pending state from a verified before-state before upgrading. Preserve live files separately first. Do not restamp the records or recreate an after-state to supply missing proof. An unversioned separator receipt left after draining has no proof value to the new reader.

If a pre-release build left a version 2 fence paired with a version 4 vendor cleanup journal, keep writers stopped in the other worktrees and run a build that understands committed vendor cleanup in the owning project. Drain the pair before restarting the other writers. ACR does not restamp an existing version 2 fence during cleanup recovery.

### Retire a linked worktree with a pending exclusion fence

Keep other ACR writers and Git mutations stopped while retiring the owning worktree. Use the procedure for the recorded transaction phase.

#### Committed vendor cleanup

If the owner reports pending committed vendor cleanup, preserve the worktree, journal, and fence. Run plain `acr realize` in the owning project with an ACR version that supports the recorded journal and fence. Neither `acr prepare-exclusion` nor `acr reconcile-exclusion` retires this phase. Preparation cannot give removal clearance or publish rollback proof for committed cleanup.

Only after confirming that the committed cleanup journal, its staging, and the matching shared fence are gone, remove the worktree using normal Git rules. A later package archive error from `acr realize` does not by itself mean local cleanup failed. Check the local records before attempting removal. If recovery reports a conflict, follow the [committed cleanup guidance](migration.md#vendored-packages).

#### Rollback retirement

A live or moved owner can recover a rollback journal by retrying the original mutating command in the matching project. To remove the worktree instead, use this procedure.

1. In the owning project, run `acr prepare-exclusion`. For a nested project, use its directory, not the worktree root. ACR verifies the project and its linked registration, checks local dependency authorization, and rolls back its exact journal without starting a new transaction. It verifies and syncs the owner and shared before-state, then syncs journal retirement before publishing and syncing terminal proof in the existing fence. On failure, keep the worktree, journal or retirement staging, and fence intact. For a local authorization refusal, locate or restore the verified owner with its original registration and matching authorization before retrying preparation there. If you cannot verify the owner or authorization, leave the records intact and escalate. A staged retry verifies and syncs the before-state without replaying rollback.
2. After preparation succeeds, run `git -C WORKTREE_PATH status --short --ignored --untracked-files=all` using the owning worktree's root path. Back up local files you want to keep outside the worktree. Ordinary Git removal also deletes ignored files. If the owning project retains its idle `.agents/.acr-transactions/.lock`, keep ACR mutations stopped and follow the printed backup command. Then run `git worktree remove WORKTREE_PATH` from a surviving checkout. ACR leaves removal to the operator.
3. From a surviving checkout, run the printed `acr reconcile-exclusion` command with the exact recovery record digest. If you need the command again, retry the blocked operation in the surviving project. Its diagnostic includes the selected project path. It verifies the retirement proof, repository, absent registration and exact shared before-state. It syncs and retires **only** the fence. If interrupted, retry the original sibling command. If it still names the same fence, rerun reconciliation with that digest.
4. Retry the original sibling realization or migration finalization.

A before-state mismatch keeps the fence closed. Preserve the live exclusion file, receipt and fence separately in a private backup directory. In a **prepared** retirement, resolve the discrepancy against the recorded before-images in the fence. A non-null image specifies exact bytes (base64) and numeric permission bits, or original absence when `exists` is false. A null receipt image means leave that file alone. Reconciliation never restores these files itself, touches the Git index, or writes surviving project outputs or ledger. Preparation preserves the recorded receipt bytes and mode, so a restored receipt may no longer match the exclusion file's generation and will no longer prove separator ownership.

**Unwitnessed removal is not repairable by reconciliation.** Without terminal proof, a missing registration and missing or reused old path look the same whether Git removed the worktree or someone moved it outside Git and pruned the registration. Even exact shared before-images and a matching fence digest cannot distinguish those cases. Preserve the journal and fence. Locate the matching checkout or, if possible, restore it and its Git metadata from a trustworthy backup. Retry only in the verified owning project. Do not delete, edit or re-create its fence to unblock siblings. If a pre-release draft issued proof but its journal is gone, keep the fence intact and refer it to the Factory judge. That proof does not establish a durable owner rollback.

## Tracked realization

Opt in with `acr init --track` when initializing a project or `acr realize --track` when adopting tracking for an existing project. Init records intent only. A successful full realization records the inventory and its digest in `.agents/registry.lock` in the same transaction as the output. The digest requires lockfile version 6 or higher. A selected source in the resolutions or inventory raises the lock to version 7. A lock without the digest keeps the normal content-based version. Subsequent full runs need no flag. A dry run writes nothing. `acr uninstall` renews a current digest. An explicit `--agent` run never records a new complete digest, even if its selection happens to cover every configured agent.

ACR leaves Git exclusions, any existing ignore blocks, and the Git index unchanged in this mode. It neither creates nor refreshes the checkout-local applied receipt or its ignore rule. ACR deletes an unedited file it wrote and an installed package no longer needs, and leaves the deletion for you to stage. Files of a removed package or agent stay on disk, except a `CLAUDE.md` or `AGENTS.md` that held only ACR's text, and skill copies and Cursor rules that Grok or Cursor would load twice. Review what stays before staging a deletion.

A setup write from `acr init` or first install refuses if a pending transaction owns `agents.yaml` or `.agents/registry.lock`, even when tracking is already enabled. A setup write with `--track` also refuses if the transaction may restore the Git exclusion file or the local receipt ignore rule. Run `acr realize` without `--track` in the owning project, then retry setup. Keep tracking disabled during recovery only if the pending transaction may restore the exclusion file or ignore rule. A dry run takes no mutation claim. Even with the same agents and freshness policy, init can enable shared skills for locked packages or create `AGENTS.source.md` from existing project instructions. The [lock policy block](dependencies.md#committing-the-lockfile) is written under the same claim, with or without `--track`. That write also refuses while a pending transaction may restore `.agents/.gitignore` itself, and proceeds beside one that restores only other paths, such as the Git exclusion file. When the selection, shared skills and lock policy block are current and there are no instructions to migrate, init writes nothing and takes no claim. Capability refusals occur before init writes setup state or migrates instructions.

A first install with an explicit plugin selector such as `github:owner/repo#plugin` journals the agent selection, dependency declaration, and lock together. If resolution succeeds but a disjoint journal already occupies the transaction slot, the install reports `pending_transaction` without writing project state. Run plain `acr realize` without `--track` in the owning checkout, then retry the same install. Ordinary init and an unqualified first install can still proceed beside a disjoint journal.

Bare `acr install` checks that the dependency state is settled even when resolution produces no changes. If interrupted while waiting for another writer, it reports `transaction_busy`. If an interrupted transaction still owns either state file, run plain `acr realize` in the owning checkout before retrying.

When `acr realize` rolls back a pending transaction before planning, it reports the rollback separately from realization. In JSON, `result.rolledBack: true` means rollback completed, even if realization then fails. If rollback leaves no agents configured, realization exits `1` with `realization_failed`. Retry your original setup command without editing project state or supplying a temporary agent to `acr realize`.

For a first selected install, ACR verifies and syncs the original state before retiring the recovery journal. If verification or sync fails, keep the journal, address the reported error, and retry plain `acr realize` in the owning checkout.

1. Review `agents.yaml`, `.agents/registry.lock`, all paths in the lock's `realization.targets` (also listed by `acr verify --json`), and any tracked changes outside the new inventory.
2. Stage the state and each intended path. If an existing repository, global, sibling-worktree, or legacy rule ignores a path, adjust your own ignore rules or use `git --literal-pathspecs add -f -- PATH` for each exact reviewed path. Do not force-add a directory or the local receipt.
3. Commit the state and output together. In a clean checkout or linked worktree of the reviewed commit, run `acr verify` without first running realize.

The optional `realizationHash` in the lock binds the normalized agent selection, shared-skills and effective freshness settings, dependency declarations and locked resolutions, and the complete canonical ownership inventory as recorded by a full realization. The verifier compares each inventory file's bytes with its recorded SHA-256, including the unmanaged portions of shared files, and compares Git's owner-executable bit. Git does not preserve other permission bits, and checkout filters must preserve the recorded bytes. Verification against a recorded lock is read-only and does not fetch or run anything, invoke Git, recover transactions, or consult the local receipt or version cache. If the lock is missing, the verifier reports how to restore or install it.

`acr verify` verifies the working files against the local state, not their Git index or commit provenance. It does not authenticate upstream packages, re-render output, or independently discover omitted files. Use a clean checkout of a trusted, reviewed commit for commit-bound evidence. Exit `3` means the evidence is absent, stale, or disagrees with the files. Invalid project or lock data is an operational error. A state-only install/update or a partial realization can leave evidence stale until a full realization. Having native files available offline does not make their hooks offline. Choose `freshness: none` if the ACR session-start hook should not check for or install updates.

## Session-start freshness realization

`freshness: outdated|install|none` in `agents.yaml` controls an ACR-owned session-start hook. When the field is absent, realization deterministically selects `install` and an apply persists that value. For `outdated` and `install`, `internal/realizeapp` appends a synthetic ACR package after all locked packages before invoking the unchanged adapter coordinator. `none` appends nothing, allowing the normal ledger-driven removal path to clean up only the previously owned hook.

The hook's `outdated` execution uses a read-only interface to dependency status and writes only its machine-local throttle record outside the project. Its `install` execution calls dependency reconciliation with `dryRun=false` and then this same realization service in apply mode. Reconciliation refreshes only declarations requested as `latest`; explicit tags and commits remain pinned. Both paths consult the dependency rollback-hold seam before accepting a newer release.

Install-mode restart guidance is derived from the returned plan. Any non-`preserve` file operation marks the owning native adapter as affected; the notice also names selected readers of changed skill trees and shared root rules. Shared targets use current and previous ledger entries to identify their owners. A ledger-only change does not require a restart. Reconcile and realization failures retain their existing transactional guarantees and are converted to session-start notices by the freshness application boundary.

## Git behavior

In standard and linked Git worktrees, ACR asks Git for the authoritative `info/exclude` path. Realization and migration finalization maintain one marked block per worktree and project, including projects at the Git root. Patterns are anchored at the Git worktree root. Linked worktrees share the file, so Git applies the **union** of the patterns in every linked worktree. A path excluded by one worktree may therefore be ignored in another. Separate block ownership does not make the ignore rules private.

Only generated-only, untracked targets appear in these blocks. ACR leaves the Git index unchanged. Promotion removes the target from the project's block in the same transaction that updates its ownership ledger. ACR preserves other live owners' blocks, user bytes, and the file's permissions. The block identity follows a linked worktree across directory aliases and `git worktree move`. Removing and re-adding a worktree does not give the new checkout ownership of the old block. For ordinary removal, use `git worktree remove`. The next realization with Git exclusions enabled collects a block when its owner record matches the markers and the current repository, and its registration slot is absent or holds a different verified identity. Collection preserves the calling worktree’s blocks and is disabled when `GIT_COMMON_DIR` is set or the calling worktree’s registration cannot be verified in the selected common directory. A reused slot must resolve to the same repository and have a readable Git backlink. A prunable worktree keeps its block while its original registration exists. ACR keeps blocks with unverifiable ownership or registration state. Realizing a project in its original linked worktree refreshes its owner record.

ACR is the sole writer and reader of the worktree owner record. It writes `# ACR WORKTREE OWNER v2 <base64>` immediately after a linked worktree block's opening marker. The payload uses standard base64 without padding and encodes these three fields in order, with one NUL byte between adjacent fields.

1. Linked worktree identity, in the form `linked:<registration-name>:<device>:<inode>:<mtime-ns>`, using the identity and modification time of the registration's `commondir` file.
2. Project path relative to the worktree root, with a trailing slash for nested projects and an empty field for the root project.
3. Repository identity, in the form `<device>:<inode>` for the Git common directory.

For blocks with owner records, ACR requires the record to be byte-identical to what it writes before collecting the block. Hand-edited owner records are unsupported.

A pending exclusion journal keeps its fence and the shared exclusion file intact until recovery or reconciliation. Follow the [retirement procedure](#retire-a-linked-worktree-with-a-pending-exclusion-fence) before removing a linked worktree that owns a pending fence.

ACR appends new blocks so existing negation patterns do not override generated exclusions. If the file needs a terminating newline before the first block, ACR records that byte's position and the file generation in a local `acr-exclusion-separator` receipt beside `info/exclude`. An unchanged file with a valid receipt returns to its original bytes once the last block is removed, regardless of removal order. After an external edit or replacement, or if the receipt is missing, invalid, unsupported, or cannot be confirmed after an interruption, ACR removes only its marked block and may leave the extra newline. ACR does not interpret or remove old standalone separator comments, even if a copied comment matches the surrounding bytes.

Legacy ACR blocks lack worktree ownership. During apply, `acr realize` retires a legacy block at the current project scope once every registered worktree has a verified block for that scope, even if some legacy patterns are stale. ACR identifies the primary block by its marker pair, derived from the primary Git directory identity and project scope, and checks the scope against the stored patterns. Each linked block must also carry its matching v2 owner record. Leftover files without a current exclusion can become visible in `git status`. ACR skips retirement if the file contains a negation or resolves outside the common Git directory. It checks for pending journals in the registered worktrees, including nested projects. The cleanup uses the same shared claim and transaction as other exclusion edits.

If an owned block is missing, a worktree or its journals cannot be verified, or a pending journal remains, ACR keeps the whole block. Re-realize the affected project in each worktree that needs an owned block and recover pending journals in their owning projects. Use `git worktree list` to find registrations that may need to be restored or removed with Git. ACR lists worktrees again immediately before replacing the exclusion file. If the list changes, ACR rolls back the transaction and keeps the legacy block. A worktree can still register after the final check, and a concurrent operation in another worktree can publish a journal after its scan. If either happens before retirement finishes, run `acr realize` in the affected worktree to recover any pending journal and rebuild its owned block. Do not restore an old whole-file exclusion snapshot over a completed transaction or mix old and new ACR writers against the same file.

For `# BEGIN ACR WORKTREE OUTPUTS v1` blocks without an owner record (primary blocks and older linked blocks), ACR checks whether the markers can match any registered worktree at the root or at a nested scope inferred from the stored output paths. It collects the block only when it can rule out those owners, the file is inside the common Git directory, and it contains no negations. When ACR retains an ambiguous block, `ambiguous_legacy_git_exclusion` names the exact file and both markers. Recover pending journals in their owning projects and run `acr realize` in every registered worktree and nested project that may own the block. Only if no registered owner remains and no ACR command is running, delete the indicated lines, including both markers.

Shared targets are never excluded and should be committed as project source. Non-Git projects use the same ownership and transaction rules without Git-specific operations.

Implicit discovery respects Git's ancestor ceilings and stops at a filesystem boundary unless `GIT_DISCOVERY_ACROSS_FILESYSTEM` is enabled. A repository outside that search is not a metadata failure. If ACR confirms that it cannot search an applicable `.git` directory or open its regular `HEAD` for reading, it stops without falling back to standalone operation or an outer repository. Restore read and directory search access before retrying.

Recovery resolves the same `info/exclude` file when the project is opened through a directory symlink.

Each Git inspection command has a five-second deadline. ACR stops Git and its helpers on timeout, interruption, or terminal hangup, including while draining output after Git exits. Cancellation detected before journaling starts leaves the planned changes unapplied. ACR disables `core.fsmonitor` during inspection. If inspection times out, check for blocked reads of Git metadata or ignore files before retrying.

In a Git worktree, a nonempty regular `AGENTS.source.md` at the project root
opts into generated Markdown hosts when tracked realization is disabled. ACR
generates `AGENTS.md` and, when Claude Code is selected, a `CLAUDE.md` that imports
it. Source mode refuses either generated destination if it is tracked, even
when `CLAUDE.md` contains only `@AGENTS.md`. It also refuses extra prose in a
generated host. ACR adds the generated hosts to `info/exclude` even with zero
packages. Before staging changes, run `git check-ignore AGENTS.md CLAUDE.md`
and verify that it lists each generated host. Remove any conflicting `.gitignore`
negations, such as `!/AGENTS.md`, and recheck. See
[manual migration](preservation.md#migrate-project-instructions-to-a-tracked-source).

## Safe removal

An omitted or explicitly removed generated-only target is deleted only when its current hash and mode match the ledger and Git does not track it. ACR also deletes a tracked `CLAUDE.md` or `AGENTS.md` that held only its own unedited text. With `track_realized`, a tracked file that a still-installed package no longer writes for a selected agent is deleted too. Explicit uninstall or retirement of an output surface retains other tracked generated-only bytes and releases ledger ownership. Without `track_realized`, when an active client would still load a tracked file beside its replacement, move the reviewed old file out of the discovery tree and update the Git index before realizing. The same ownership release applies to unchanged tracked standalone scripts dropped by a still-installed package; modified dropped scripts remain conflicts. When a still-desired dependency drops any other generated-only whole file on an enabled surface, including Cursor rules and native or shared skills, realization without `track_realized` instead refuses a tracked file before any ledger write, naming the path and recorded `managedHash` with guidance to review the file, remove it from Git and the working tree, and retry. This preserves ownership evidence until the file is removed. An already-missing indexed file does not block realization. Changed generated output normally conflicts; a compiler-rendered removal may retain newly added unmanaged bytes when it is bound to the exact observed hash, confirms intact managed regions, and provides a nonempty preservation proof. The same transaction removes its local Git exclusion.

Removing the last managed entry from a shared target drops its ledger record. The compiler removes the recorded entries even from tracked files. ACR preserves user content and JSON object structure. If only managed content was present and removal leaves an empty or whitespace-only result, ACR deletes the untracked file. It retains a tracked path that had other content and leaves a line ending in an otherwise empty TOML or Markdown file so the next realization can merge into it. Omitting a shared target always conflicts.

Native skill-tree validation tolerates a real directory named exactly `__pycache__` when its direct children are all regular files with a case-sensitive `.pyc` suffix, including an empty cache. Empty directory scaffolding and historical managed files retain their existing validation behavior; other unexpected files, symlinks, and special entries remain refused.

Undeclared runtime caches never enter the ownership ledger. Realize, check, dry-run, in-place helper updates, uninstall, and rollback leave those caches untouched. Removal remains ledger-driven: ACR removes only authorized managed files and drops their ownership, leaving unowned caches and their containing directories in place. Declared `.pyc` assets remain ordinary managed files subject to the existing hash, mode, Git tracking, and transaction rules.

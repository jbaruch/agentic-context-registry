# Preservation-safe shared compilation

`internal/preserve` is the production `adapter.SharedCompiler`. It turns data-only Markdown and structured-config contributions into candidate files and preservation proofs. Adapters never provide a host document, observed hash, ownership classification, or preservation fragment.

## Classification

Shared compilation uses the observed bytes, the ownership ledger and validated contributions.

- A missing target containing only desired managed regions is `generated-only`.
- A ledger-proven generated target remains `generated-only` while its managed regions are intact and exhaustive.
- Intact generated output that gains an unowned byte or structural entry is promoted to `shared`.
- Existing nonempty content without a ledger starts as `shared`. [Recovery](realization.md#adopting-output-after-a-lost-ledger) can establish generated ownership for a complete set of managed blocks or a config consisting entirely of recognized handlers.
- Existing zero-byte targets fail closed; they cannot produce a non-vacuous preservation proof.
- A shared target stays shared during realization. If the compiler verifies every recorded entry and finds only managed content and structural syntax, it can certify `ManagedOnly` against the observed hash. A shared merge can then proceed with zero preserved fragments. A missing or changed managed entry still conflicts.

## Markdown blocks

Managed blocks use complete ASCII HTML-comment lines at column zero:

```text
<!-- acr:begin id=<64-lower-hex> source=github:<owner>/<repo> artifact=<kebab-id> adapter=<kebab-id> prefix=<none|lf|crlf> -->
<adapter-rendered body>
<!-- acr:end id=<same-64-lower-hex> -->
```

The ID is `hex(sha256("acr-block-v1\x00" + source + "\x00" + artifactID + "\x00" + adapterID))`. Target paths and version numbers are excluded, so an upgrade replaces the same block in place. `compileOutputs` stamps the registered adapter ID into the compiler request; marker attribution never trusts adapter-supplied identity.

The scanner records byte offsets and splices only spans the ledger owns or the current run writes. Malformed, unmatched, nested, duplicate, or attribution-mismatched ACR-looking markers conflict. A ledger-owned block whose bytes differ from its recorded hash conflicts as edited. Existing marker line endings remain unchanged. New blocks use the host's first line ending, defaulting to LF.

A well-formed block with no ledger entry is adopted when a current insertion has the same ID, and conflicts otherwise. This is how a fresh clone or linked worktree realizes a committed shared file when the [lockfile policy](dependencies.md#committing-the-lockfile) leaves `.agents/registry.lock` uncommitted. The ID binds the source, artifact, and adapter, so the block names the exact contribution the run writes. Its body may come from an older package release, and without a ledger hash ACR cannot tell older content from an edit inside the markers. Adoption therefore rewrites the whole span to the current output. Text outside the markers is preserved byte for byte. A block for a package, artifact, or adapter the run does not write still conflicts.

`prefix` records a separator inserted before an opening marker. The separator belongs to the managed span. Removing a block from a host that originally lacked a final newline therefore restores the original bytes without leaving an extra newline. BOMs, CRLF, mixed line endings, missing final newlines, and every other unmanaged span remain byte-identical.

## Include graphs

`DiscoverIncludeGraph` walks regular project files without following symlinks. Every regular `CLAUDE.md` and `AGENTS.md` is a root. A nested symlink is skipped by the walk and not used as a root. Before the walk, realization resolves a qualifying project-root `CLAUDE.md` symlink or a regular `.claude/CLAUDE.md` in a qualifying linked `.claude` directory to its real file. It plans the resolved file as the instruction root and leaves the link in place. This support does not redirect Claude settings, skills, scripts, or hooks through that directory link. The graph recognizes `@<path>` as the first non-whitespace token outside fenced code and ACR blocks, then follows included Markdown recursively.

Relative paths resolve against the importing file's real directory. For example, when `.claude` links to `nested/child`, `@../rules/style.md` in its `CLAUDE.md` reaches `nested/rules/style.md`. Absolute paths name their target directly. Filesystem-backed discovery resolves symlinks and parent components in filesystem order, then checks the real target against the real project root. In-project spellings such as `@./rules/style.md`, `@rules/../rules/style.md`, and `@rules//style.md` still reach the same file from the project root. A path that resolves outside the project is `invalid_include`.

On a case-insensitive filesystem, a verified case-only alias is accepted using the target's on-disk spelling. If that spelling cannot be expressed as a single printable UTF-8 token relative to the importer, such as when it contains whitespace, the include is refused. The diagnostic tells you to rename or move the target and use its exact spelling.

Instruction-root alias resolution must end at a regular file inside the opened project root. An upward ancestor walk compares directory metadata with that root using `os.SameFile`. Project-prefix case differences are accepted for these instruction-root aliases, but an outside hardlink to an inside file does not establish containment. Intermediate links may leave and reenter. Rooted metadata checks refuse aliases of reserved project state (`agents.yaml`, `.git`, and `.agents`, including descendants), even under filesystem-equivalent spellings, before target-content reads or automatic setup writes. Ordinary planning enforces the same boundary, retaining the coordinator-owned shared-skill exception.

After safety validation, project-root aliases require exact directory-entry component names for the resolved destination and every existing regular conventional instruction root, including unselected hosts. Case-equivalent instruction destination spellings are unsupported; the refusal names `CLAUDE.md`, its target, and the offending component, with guidance to align on-disk native-host names and link-target spelling. Ordinary roots retain their observed spellings without recovery. Distinct case-sensitive paths and distinct exact hardlink entries remain separate. Reads and planned writes use the resolved project-relative destination. Retargeting the alias after planning cannot redirect the output. Resolution and identity checks are separate operations, not an atomic filesystem snapshot. The existing transaction revalidates parents and the destination before its rooted temporary-file write and rename, but a destination swapped for a symlink after the final check can still have that link replaced by the rename; this change does not redesign the transaction.

Edges record source paths and lines. Diagnostics are sorted and carry resolved chains. Failed include normalization identifies the importing file and line without exposing out-of-project targets. Diagnostics after successful normalization retain project-relative targets. Invalid or unresolved targets, duplicate direct or transitive paths, and cycles block selected roots in the affected connected component. The same findings remain warnings for unrelated components. `Reachable` supports transitive include reuse; `DeepestSharedHost` chooses the deepest hostable common file that every other hostable common file includes or is included by, so a set of sibling imports never hosts a block; excluded Tessl-owned files neither host nor count as siblings.

`DiscoverSelectedIncludeGraph` is the realization variant: an include naming one of the instruction hosts that run writes resolves even when the file is absent, because the run creates it. Deselecting every Markdown adapter removes an ACR-created host while a user's import of it survives, and reselecting must discover the host before it can regenerate it. `DiscoverIncludeGraphSnapshot` keeps the plain reading, where a missing target is unresolved like any other.

## JSON and TOML

JSON compilation validates syntax and Unicode with `encoding/json/jsontext` before a byte-offset scanner decodes any keys or values. TOML compilation uses the pinned `github.com/pelletier/go-toml/v2/unstable` parser for decoded keys and source ranges. Neither format is unmarshaled and remarshaled as a document.

Existing key order, whitespace, comments, and unowned raw values remain in place. One exception applies to Codex hooks. A managed `[[hooks.E]]` group replaces an existing inline array for that event when its brackets contain only whitespace or are empty. Uninstall leaves the key absent, which also means no handlers. Owned values update at their current offsets. New entries are sorted by structural identity. Removal deletes only the recorded member or array element and its required delimiter. Duplicate decoded JSON keys, duplicate fully qualified TOML keys or tables, repeated desired locations, identical managed elements in one container, and multiple matches for one managed hash all conflict.

A structured managed hash binds the format, decoded container path, entry kind, field key where applicable, and raw value under a domain separator. Realization, uninstall and migration finalization first check the exact digest. Array position is irrelevant, so moving or removing a neighboring handler leaves ownership intact.

- For JSON, ACR also checks compact and HTML-escaped spellings. After a key reorder, it renders the observed value in the adapters' current and historical field orders, including Claude's older `args` field and Antigravity's sorted map keys. The rendering must preserve every key, type and value. ACR keeps the foreign layout for an unchanged entry and records the adapter's spelling in the ledger.
- For Codex, ACR compares the complete hook group with the recorded LF or CRLF rendering. Changes to quoting, indentation, field order and array-table syntax can match, including event arrays inside `hooks = { ... }`. ACR refuses `[[hooks]]` as an array parent, added fields or comments inside the managed group, and groups with descendant tables outside the removable span. Finalization also refuses to remove a foreign group with such a descendant.

An upgrade can add, remove or change package fields after a reorder if exactly one observed entry still reproduces the **previous** digest. Editing the observed entry conflicts even if the edit matches the new package. If ACR cannot reproduce the digest, for example because the old writer used an unknown key order, it refuses the upgrade. Restore the entry as last written by ACR and run `acr realize --dry-run`.

When the current contribution reproduces the recorded digest, a conflict can identify the first differing field or array length. For hook arrays, ACR identifies a candidate only if its matcher and command select a single handler. Otherwise the diagnostic names the event and expected matcher. If the old value is unavailable during upgrade or removal, the diagnostic gives the unmatched digest. Use `--json` to inspect the full proposed entry when available.

JSON removal preserves whitespace around each member and its comma, including blank lines, indentation and line endings.

A desired entry with no ledger entry is adopted when exactly one unowned entry sits in the container the run writes to and already holds the value the run writes. This lets a fresh clone or linked worktree without a committed lockfile realize a committed `.claude/settings.json`, `.codex/config.toml`, or `.cursor/hooks.json`. Adoption uses the managed-hash matcher above, so a re-indented JSON entry is adopted in its layout and a Codex hook is matched as the array tables ACR renders. The file's bytes do not change; only the ledger gains the entry.

When the target has no ledger record, ACR also recognizes a hook by its native command in the same event and container. The executable must point into the exact `acr__` hook directory for the adapter, package and hook ID. ACR can update the executable name and literal arguments. The surrounding handler and translator wrapper must match. For paired Codex commands the encoded Windows arguments and executable must agree with the POSIX invocation. A path mentioned in a shell command, an extra handler, or an added project field grants no ownership. Multiple matches conflict as `duplicate_config_entry`.

Other differing entries stay unmanaged. An occupied field conflicts. ACR retains an unrelated array element beside the new one. Adapter validation can refuse conflicting handlers.

The TOML dependency is pinned to v2.4.3. Weekly Go module Renovate updates are the renewal mechanism; position and merge contract tests protect upgrades.

## Ownership transitions and removal

Promotion during an ensure operation returns shared ownership, a nonempty proof, and `shared_file_requires_commit`. The realization transaction removes the target's local Git exclusion while applying the promoted file and ledger. ACR does not stage the file. Other checkouts of the commit adopt its managed blocks and config entries without a ledger, as described in [Markdown blocks](#markdown-blocks) and [JSON and TOML](#json-and-toml).

A partial uninstall removes the departing package's entries and retains the other entries and shared ownership. Removing the final package releases ownership and preserves unmanaged content, including empty TOML arrays and table headers. JSON keeps its object structure. When a verified managed-only file would be empty apart from whitespace, ACR deletes it if untracked. Tracked paths remain in place. ACR leaves a line ending in an otherwise empty tracked TOML or Markdown file so reinstall can preserve it.

A changed generated-only target can also retain newly added unmanaged content on removal when the compiler proves the exact observed hash, intact managed regions and nonempty preserved content. Neither removal emits `shared_file_requires_commit`. An unchanged untracked generated-only target can still be deleted as wholly owned.

Dry-run reports `promote`, `merge`, `remove`, and Git-exclusion changes without writing. Apply performs the file, ledger, and exclusion changes in one rollback-capable transaction.

## Tests

Unit tests cover graph diagnostics, marker conflicts, byte-preserving Markdown updates, JSON/TOML structural updates and removals, promotion, shared merges, uninstall and reinstall, and hash-based array lookup. Text-only goldens live under `internal/preserve/testdata` and run through `adaptertest.RunGolden`; `-update` rewrites only each case's `want/` directory.

## Migrate project instructions to a tracked source

1. Run `acr init` in a Git worktree with `track_realized` unset. It copies
   project prose from one tracked root `AGENTS.md` or `CLAUDE.md` into a new
   `AGENTS.source.md` when the prose is a prefix before any ledger-owned
   ACR blocks. A tracked `CLAUDE.md` containing only `@AGENTS.md`, optionally
   preceded by a single Markdown heading, counts as a forwarding
   wrapper. Init prints the remaining commands and leaves the hosts and index
   untouched. Use `acr init --dry-run` to preview the migration.

   Init saves the requested selection and skips extraction when both hosts
   contain prose, an untracked host contributes prose, a tracked host is missing,
   project prose contains an import directive or follows a managed block, or
   markers are malformed, edited, or lack ledger ownership. One notice names
   the reason and points here. When the source already exists, init skips
   extraction silently.

   If init fails after creating `AGENTS.source.md`, it leaves the file in place.
   Review the source and either keep it to skip extraction on the next run or
   delete it before rerunning to try extraction again.

   To migrate manually, copy the project-authored text into a nonempty regular
   `AGENTS.source.md` at the project root in the order agents should read it.
   Reconcile it with any existing source, omit ACR blocks and Claude's
   forwarding import, and review the source before removing any host.
2. Untrack the hosts, including a tracked Claude forwarding wrapper. For a
   project using both hosts, run `git rm --cached -- AGENTS.md CLAUDE.md`.
   Include only tracked hosts.
3. Delete the reviewed working copies. If Codex is selected and the root
   `AGENTS.override.md` is nonempty, move its project instructions into
   `AGENTS.source.md`, review the merged source, and remove the override.
   Run `acr install` to lock dependencies and rebuild the hosts.
4. Inspect the generated hosts. If the root ignore file excludes the whole
   `.agents/` directory, replace that rule with `/.agents/*`. After any rule
   ignoring `.agents/*`, add `!/.agents/.gitignore`. Add `!/.agents/registry.lock` there too
   for `freshness: outdated` or `none`. Stage the edited ignore file.
5. Run `git add -- agents.yaml AGENTS.source.md .agents/.gitignore`. For
   `freshness: outdated` or `none`, stage the rebuilt ledger with
   `git add -- .agents/registry.lock`. For `freshness: install`, untrack
   any previously committed lock with `git rm --cached -- .agents/registry.lock`.
   Review the staged changes and run `git commit`. See the
   [lockfile policy](dependencies.md#committing-the-lockfile).

Make subsequent project edits in `AGENTS.source.md`. See
[source-mode Git behavior](realization.md#git-behavior) for tracked-host
refusals and exclusions.

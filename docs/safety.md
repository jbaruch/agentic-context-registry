# Command safety contract

ACR writes project state, adapter output, its own transaction metadata, and the bundled ACR skill. The table below is the complete command surface; flag rows call out options that change the ownership or mutation boundary.

Four rules apply to project realization and its state:

1. A generated-only target is locally excluded through `.git/info/exclude`. `git checkout` cannot restore an untracked generated target; run `acr realize` to regenerate it.
2. A shared target is project source. ACR changes only its managed entries and never stages it. When an ensure operation promotes a generated target to shared, ACR emits `shared_file_requires_commit`. Commit shared files; `git checkout <path>` restores the committed version.
3. `--dry-run` prints the same plan and writes nothing, including no `agents.yaml`, `.agents/registry.lock`, transaction, vendor-tree, native-file, or Git-exclusion update.
4. **Warning for default untracked output:** Restoring an older `.agents/registry.lock` (the realization ledger) does not undo newly generated output. Afterwards, `acr realize` can leave those files in place or refuse with `realization_conflict`. To find affected files, compare `git status --short --ignored --untracked-files=all` with the pre-command state, focusing on agent output paths. Review and restore or remove affected files yourself before running `acr realize`.
   With `track_realized: true` or shared targets (files that mix your own text with ACR output), commit or stash your work before running a command you may want to undo, then use Git to restore the affected files from that saved state, remove any new files the command created that `git status --short --untracked-files=all` lists as untracked or staged additions (`git rm -f -- <path>` for staged additions, which also clears the index entry; delete untracked files), and then run `acr realize`, instead of restoring only the older lock.

## Command matrix

The undo steps that run `acr init` or `acr realize` after restoring state apply when the restored project is configured for ACR. For a first-time init, install, or Tessl migration into an unconfigured project, restore the prior contents or absence of the state and shared files, including `.agents/.gitignore`. Remove only the ACR-generated output created by the command. This restores the checkout directly.

When Antigravity is selected and a locked package ships skills, `acr init`, `acr install`, `acr update` and full `acr realize` save `sharedSkills: true` in `agents.yaml`, also over `false`. The next full realization writes the skills to `.agents/skills`. With `--lock-only`, sharing is saved only by `--shared-skills` or by an install that adds an agent to a configured project. Before an undo step that runs `acr init` or `acr realize`, restore the state files, then check `agents.yaml`. While it selects Antigravity, that step turns sharing on again, and a `sharedSkills: true` already in the file stays without Antigravity too.

| Command | May create or overwrite | May remove | Never touches | Undo |
| --- | --- | --- | --- | --- |
| `acr init` | The `agents` and `freshness` fields in `agents.yaml`, plus `sharedSkills` when Antigravity needs locked package skills; a missing `.agents/registry.lock` needed for the two-file state transaction; ACR's own [lock policy block](dependencies.md#committing-the-lockfile) in `.agents/.gitignore`. Interactive init without `--agent` also applies any changed setting, including those of the flag rows below, to locked packages and can update native output. | Obsolete ACR-owned native output when applying the changed selection | Dependency declarations, holds and unknown fields in agents.yaml | Re-run `acr init` with the prior selections, or restore committed `agents.yaml` with `git checkout agents.yaml` and run `acr init` |
| `acr init --agent NAME` | Replaces the stored agent selection with the repeated flag values, plus `sharedSkills` when Antigravity needs locked package skills | Agent IDs omitted from the replacement selection | Dependencies, holds, lock rows, and native output; run `acr realize` separately to change output | Re-run `acr init --agent ...` with the prior complete selection |
| `acr init --freshness POLICY` | Replaces the stored freshness policy | The selection of a future freshness hook when policy is `none` | Existing native hook files until `acr realize` runs, unless interactive init applies the change | Re-run `acr init --freshness <old-policy>` and then `acr realize` |
| `acr init --shared-skills` | Enables `sharedSkills` in `agents.yaml` | No native files, unless interactive init applies the change | Existing skills until realization | Restore the prior `agents.yaml` and run `acr init` |
| `acr init --track` | Records the tracking opt-in in `agents.yaml` | No output or evidence, unless interactive init applies the change | Git exclusions, Git index, and native output until realization | Restore the previous project selection or remove `track_realized`, then run `acr init` |
| `acr init --non-interactive` | The same selection fields as `acr init`, using only stored or explicit choices | No additional paths | Terminal input and prompt output | Use the same undo as `acr init` |
| `acr install [SOURCE[@VERSION] \| PATH]` | Dependency declarations and lock rows in `agents.yaml` and `.agents/registry.lock`; local paths also create machine-local authorization; first install may store agent and freshness selections. A policy change rewrites the [lock policy block](dependencies.md#committing-the-lockfile) in `.agents/.gitignore`. Unless `--lock-only`, all `acr realize` writes including verified archive cache entries | Replaced lock resolutions. Unless `--lock-only`, all `acr realize` removals including eviction of older cache entries | The Git index; with `--lock-only`, native output | Rule 4; then restore the two committed state files and run `acr init` and `acr realize`, or install the previous explicit reference |
| `acr install --shared-skills` | Enables `sharedSkills` in `agents.yaml` and installs shared skills during realization | Obsolete ACR-owned skills during realization | Native output under `--lock-only` | Restore the prior settings and lockfile and run `acr realize` |
| `acr install --agent NAME` | Initial or confirmed agent selection plus the normal dependency state | Omitted agent IDs on replacement and, unless `--lock-only`, obsolete ACR-owned output for those agents under the [realization ownership rules](realization.md) | Unmanaged content and, with `--lock-only`, all native output | Rule 4, then restore the prior state files and run `acr init` and `acr realize` |
| `acr install --freshness POLICY` | The stored freshness choice plus normal dependency state | A prior freshness choice | Native hook output under `--lock-only` | Rule 4; then restore the prior state files and run `acr init` and `acr realize` |
| `acr install --non-interactive` | The same files as install, without asking setup or downgrade questions | No additional paths | Terminal input and prompt output | Use the same undo as `acr install` |
| `acr install --hold` | A temporary hold in both the declaration and lock row, plus the known-good resolution | The prior lock resolution and any earlier hold in both files | Native output under `--lock-only` | Run `acr resume SOURCE` to return to `latest`, or `acr install SOURCE@REF --pin` to make a fixed pin |
| `acr install --if-missing` | A missing declaration or lock for the selected source. Unless `--lock-only` is set, install realizes native outputs even when the pin is unchanged | Obsolete owned outputs during realization. Existing requests, pins and rollback holds are preserved | Other declarations and locks, foreign project settings, the Git index, and native outputs under `--lock-only` | Use the same undo as `acr install` |
| `acr install --lock-only` | Install state files and machine-local authorization for local sources | Previous authorization for a replaced local path | Native output, the realization ledger, and the Git index | Use the same undo as `acr install`, or run `acr realize` to apply the written lock |
| `acr install --pin` | A fixed declaration and matching immutable lock row | A `latest` declaration and its hold in both `agents.yaml` and `.agents/registry.lock` | Native output under `--lock-only` | Install `SOURCE@latest` and review the resolved version |
| `acr realize` | `sharedSkills` in `agents.yaml` when Antigravity needs package skills; selected adapters' generated-only files, managed shared entries, the realization ledger, the ACR block in `.git/info/exclude`, the owned freshness hook, and [verified archive cache records](dependencies.md#verified-package-archive-cache) | Proven obsolete generated-only files; owned entries in shared files; a previously owned freshness hook when policy is `none`. The cache may evict older recognized records to make space | Unmanaged bytes and entries, tracked whole files, the Git index and Tessl-owned paths | Restore committed shared files with `git checkout <path>`; restore state if needed; run `acr realize` to regenerate generated-only output |
| `acr prepare-exclusion` | The owning project's rollback targets, shared exclusion before-images, and proof of rollback in the existing recovery record | Files originally absent and the retired pending journal | Git worktree registration, Git index and sibling project files | If interrupted, retry in the owner before removing it with Git |
| `acr reconcile-exclusion DIGEST` | No file contents | Only the named recovery record after [verified retirement](realization.md#retire-a-linked-worktree-with-a-pending-exclusion-fence) | The exclusion file and receipt, project outputs, ledger, journal, and Git index | If interrupted, repeat the same command. An absent record means there is nothing left to remove |
| `acr realize --agent NAME` | Only selected adapters' output and ledger entries | Only obsolete output owned by the selected adapters | Every omitted adapter's files and ledger entries | Run `acr realize` with the project's full stored selection |
| `acr realize --non-interactive` | The same files as realize, without asking whether to add installed agents | No additional paths | Terminal input and prompt output | Use the same undo as `acr realize` |
| `acr realize --track` | Project opt-in, native output, ownership ledger, and complete realization digest in one transaction; ACR's own [lock policy block](dependencies.md#committing-the-lockfile) in `.agents/.gitignore` when realization changes freshness or enables tracking | Only obsolete owned output subject to ordinary ownership rules | Git exclusions, Git index, and unmanaged content | Restore the reviewed project and lock state with the corresponding native files, then run `acr init` and `acr realize` |
| `acr list` | Nothing | Nothing | Every project and machine-local file | No undo is needed; the command is read-only |
| `acr outdated` | Nothing | Nothing | Dependency state, archives, native output, and the freshness timer | No undo is needed; the command is read-only |
| `acr freshness run` | The machine-local throttle record; under stored policy `install`, eligible dependency state and an apply-mode realization | Under policy `install`, obsolete owned output; under `none`, nothing in the project | Explicit pins, held dependencies behind their barrier, and unmanaged content | Rule 4; then restore committed state/shared files and run `acr realize` |
| `acr freshness run --policy POLICY` | The same paths as the selected policy for this invocation; `install` reconciles and realizes, `outdated` writes only throttle state, `none` writes nothing | `install` may remove obsolete owned output; other policies remove nothing | The stored `freshness` field in `agents.yaml` | Re-run with the intended policy; restore committed state if `install` changed it |
| `acr update [SOURCE]` | Eligible `latest` lock rows and declarations when their resolved evidence changes. Unless `--lock-only`, all `acr realize` writes including verified archive cache entries | Replaced lock resolutions. Unless `--lock-only`, all `acr realize` removals including eviction of older cache entries | Explicit pins, holds that block the candidate, and the Git index; with `--lock-only`, native output | Rule 4; then restore the committed state files and run `acr realize`, or install the previous explicit reference with `--hold` or `--pin` |
| `acr update [SOURCE] --lock-only` | The same state files as update, and nothing else | No native output | Native output, the realization ledger, and the Git index | Use the same undo as `acr update`, or run `acr realize` to apply the written lock |
| `acr update [SOURCE] --non-interactive` | The same files as update, without asking whether to add installed agents | No additional paths | Terminal input and prompt output | Use the same undo as `acr update` |
| `acr resume SOURCE` | The newly resolved `latest` lock row and declaration | The rollback hold from both `agents.yaml` and `.agents/registry.lock` | Other dependencies and native output until `acr realize` runs | Reinstall the known-good `SOURCE@REF --hold`, then run `acr realize` |
| `acr uninstall SOURCE` | Pruned state, surviving packages' realized output, and the ACR block in `.git/info/exclude` | The declaration, its hold, the lock row and its hold; removed package entries; proven generated-only targets; its verified vendor tree after the state transaction | Unmanaged content, other packages' entries, user hooks, freshness selection, machine-local freshness state, and bytes outside the ACR exclusion block | Reinstall the same source/reference; restore committed shared files if needed |
| `acr uninstall SOURCE --lock-only` | Pruned `agents.yaml` and `.agents/registry.lock` | The declaration, lock row, holds, local authorization and any vendor tree, including local edits | The removed package's native output and ledger entries until `acr realize` runs, and the Git index | Reinstall the same source/reference, or run `acr realize` to remove the package's output |
| `acr uninstall SOURCE --non-interactive` | The same files as uninstall, without asking whether to add installed agents | No additional paths | Terminal input and prompt output | Use the same undo as `acr uninstall SOURCE` |
| `acr check` | Nothing | Nothing | Every project and machine-local file; it does not recover a pending journal | No undo is needed; exit `3` means safe unapplied changes and exit `4` means a refusal |
| `acr check --agent NAME` | Nothing | Nothing | Every file, including omitted adapters' state | No undo is needed; remove the flag to check the full stored selection |
| `acr verify` | Nothing | Nothing | Project files, Git metadata, and version cache; no network access | Restore the reviewed files or review and run a full `acr realize` |
| `acr validate [PACKAGE_DIR]` | Nothing | Nothing | Every authored, consumer and machine-local file; no remote operation runs, and the only Git use is the read-only `git --no-replace-objects rev-parse --is-inside-work-tree` and `git --no-replace-objects --literal-pathspecs ls-files -z --cached --others --exclude-standard -- <declaration>`, which directly select tracked and nonignored untracked paths without walking ignored entries | No undo is needed; correct the reported manifest or artifact and rerun |
| `acr skill show [reference]` | Nothing | Nothing | Project and user files | No undo is needed |
| `acr skill setup` | The ACR skill at each selected location | Older ACR skill copies at those locations | Other skills, project state, and hooks | Run `acr skill remove` with the same selection and scope |
| `acr skill setup --agent NAME` | The ACR skill for the explicitly selected agents | Older ACR skill copies at those locations | Other skill locations | Run `acr skill remove` with the same selection and scope |
| `acr skill setup --force` | The ACR skill, including at a foreign destination | Bundled files matching their receipt or recognized release bytes | Personal files and edits unless replacement is explicitly confirmed | Run `acr skill remove` with the same selection and scope |
| `acr skill setup --replace-edited` | The ACR skill at the selected locations | Edited ACR entry points and unmodified bundled files | Other personal files, including edited references | Restore overwritten edits from your own backup |
| `acr skill status` | Nothing | Abandoned skill staging copies | Project and user files | No undo is needed |
| `acr skill status --agent NAME` | Nothing | Abandoned skill staging copies | Project and user files | No undo is needed |
| `acr skill remove` | Nothing | Files matching their receipt or recognized release bytes at the selected locations | Foreign skills, project state, and hooks | Run `acr skill setup` with the same selection and scope |
| `acr skill remove --agent NAME` | Nothing | Files matching their receipt or recognized release bytes for the explicitly selected agents | Other skill locations | Run `acr skill setup` with the same selection and scope |
| `acr lint [PATH]` | Nothing | Nothing | Project and machine state, script contents, and network | No undo is needed |
| `acr review [PATH]` | A private temporary directory for a review or a Cursor identity check | Only its own temporary directory, if created | ACR leaves the project unchanged. Without `--runner`, ACR only looks up executable names. Explicit Cursor selection may run `agent --help` in a private directory before sending the skill | No project undo is needed |
| `acr eval [PATH]` | Nothing | Nothing | Checkout, credentials and network. Preview only reads package files and checks PATH. Execution is unavailable. | No undo is needed |
| `acr publish [PATH]` | One GitHub draft followed by an immutable visible release and exactly three release assets | A same-tag draft only after its asset names and `acr-package.json` prove ACR ownership of this exact tagged tree | Local package bytes, tags, commits, Git index, visible releases, and foreign drafts | A visible release is immutable; bump `agent-plugin.yaml`, commit, tag, and run `acr publish` for a new version |
| `acr migrate tessl` | `agents.yaml`, `.agents/registry.lock`, ACR-owned native paths and spans, and [verified archive cache records](dependencies.md#verified-package-archive-cache); ACR's own [lock policy block](dependencies.md#committing-the-lockfile) in `.agents/.gitignore` when apply stores a different freshness policy | Obsolete ACR-owned output. The cache may evict older recognized records to make space | `tessl.json`, `.tessl/**`, `tessl__*` native output, Tessl-managed host spans/objects, and the Tessl `.gitignore` block | Rule 4; then restore the committed state and shared files and run `acr init` and `acr realize`. Keep Tessl installed |
| `acr migrate tessl --freshness POLICY` | Only `install` is accepted. ACR migrates implicit versions as `latest` and records missing snapshots in the local lock | The previous freshness choice | Existing Tessl pins and Tessl-owned content during coexistence | Use the same undo as `acr migrate tessl` |
| `acr migrate tessl --non-interactive` | The same coexistence state as `acr migrate tessl`, using explicit/default choices | No additional paths | Terminal input and prompt output | Use the same undo as `acr migrate tessl` |
| `acr migrate tessl --mapping-file PATH` | The same coexistence state, with mappings selected from the file below CLI mappings | Replaced ACR mapping-derived lock rows | The mapping file itself and all Tessl-owned content | Correct the mapping file and rerun `acr migrate tessl`, or use the same undo as `acr migrate tessl` |
| `acr migrate tessl --map FROM=SOURCE` | The same coexistence state, with the named CLI mapping taking precedence | A prior ACR mapping or an equivalent superseded vendor source | Tessl-owned content and unrelated mappings | Re-run with the prior mapping or use the same undo as `acr migrate tessl` |
| `acr migrate tessl --vendor-unmapped` | Verified regular files under `.agents/vendor/<workspace>/<package>`, vendor declarations/locks, and their realized output | A staged vendor tree on transaction failure; an equivalent prior vendor tree when an explicit mapping supersedes it | Symlinks, special files, unsafe paths, and the installed `.tessl/plugins/**` source tree | Rule 4; then restore committed state and vendor files and run `acr init` and `acr realize` |
| `acr migrate tessl --finalize` | Finalized state and re-anchored `OutputHash` values for every affected ledger target | Positively identified Tessl files and native artifacts; exact Tessl Markdown/config entries; retirable `.agents/skills/tessl__*` links; the canonical `tessl` MCP entry in a supported agent's config; the Tessl-managed `.gitignore` span; `tessl.json` last | Every other MCP entry and every unsupported agent's config, unretirable shared skill links, unrelated siblings, unmanaged bytes, `.agents/`, untracked manifest/vendor evidence, and the printed `/.agents/*` plus `!/.agents/vendor/` remedy | Restore committed `tessl.json` and vendor files with `git checkout`, then run `tessl install`; restore other committed splices as needed |
| `acr migrate tessl --accept-reviewed-changes TOKEN` | Nothing on its own; it authorizes `--finalize` to retire the exact reviewed differences the matching preview listed | The Tessl output of the accepted artifacts, which the default refusal had retained | Every unaccepted artifact, every other gate, and every project without an exactly matching token | Restore the committed Tessl state with `git checkout tessl.json` and `git checkout` for the other splices, then run `tessl install` |
| `acr migrate tessl-plugin [PATH]` | A new `agent-plugin.yaml` written atomically | A stale package-local `.agent-plugin.yaml.tmp` from a crashed prior conversion | Rule, skill, script, hook, Tessl manifest, README, and ignore-file bytes | Remove the new file, or restore committed `agent-plugin.yaml` with `git checkout agent-plugin.yaml` |
| `acr migrate tessl-plugin --repository URL` | The `source.repository` field in the new `agent-plugin.yaml` | Nothing beyond the stale conversion temporary file | Every existing source and Tessl manifest | Remove or restore `agent-plugin.yaml`, then retry with the prior URL |

Clean producer conversion (`--acr-only`) applies only supported deterministic changes. Unsupported files are listed with their reasons before any write; migrate them manually with your own agent in your own sandbox. Migration does not run agents.

Validation and publication use `git --no-replace-objects` throughout the shared Git runner, including identity, tree selection and blob reads. Publication preserves committed manifest bytes and refuses declarations whose bytes differ from Git's selected spelling. Local filesystem aliases can permit validation despite a declaration that publication refuses; correct the declaration, commit and retag. Support descendants retain Git's exact names.

Local path installs also write machine-local authorization outside the project.
The record is inactive during project writes; failure restores only the operation’s
own authorization state. If authorization finalization fails after the project
transaction completed, the error reports that project state may have changed.
Inspect it and rerun the explicit path install. No new access is granted on failure.

## Rollback mechanisms

### Dependency hold barrier

`acr install SOURCE@REF --hold` keeps `requested: latest` while recording the known-good pin and rejected release in both state files. The barrier never clears automatically. `acr resume SOURCE` removes both hold records and resolves `latest`; `acr install SOURCE@REF --pin` removes both holds and leaves the dependency permanently fixed.

### Journal recovery

Implicit realization checks local authorization in both live dependency files and the journal state it would restore, including interrupted path changes. Missing authorization leaves the project and journal untouched; run an explicit local path install to authorize and repair. Nonlocal recovery keeps its existing behavior.

Mutating realization and migration operations claim the project and persist synced before-images before their first rename. A retry recovers a complete journal. Read-only commands report `pending_transaction`; a hash that matches neither before nor after reports `recovery_conflict`. Resolve the named file, then retry the original command. `transaction_busy`, `transaction_lock_unavailable`, `unsupported_journal_version`, and `stale_transaction_staging` never authorize an unproven write.

### Migration undo

Finalization requires tracked Tessl evidence so the original tool can be restored. Run `git checkout tessl.json .agents/vendor`, restore any committed native/config files named by the finalization report, then run `tessl install`. ACR never prints this as a substitute for the dependency hold barrier or journal recovery; they protect different boundaries.

## Skill review isolation

ACR passes the selected SKILL.md, rubric and response schema to the native
review CLI over stdin. The runner starts in a private empty directory outside
the project, skill and Git checkouts. ACR checks the 100-skill project limit
before starting a session. A failed isolation check stops the project. A tool call,
refusal, turn limit or truncated answer affects only the current skill. ACR
bounds time and output, rejects reported tool activity and removes the directory
on return.

| Native CLI | Isolation and limits |
| --- | --- |
| Claude Code | Restricted print mode disables user and project settings. ACR requests empty tools and strict empty MCP, disables session persistence and checks the native inventory. Administrator-managed policies still apply. [CLI reference](https://code.claude.com/docs/en/cli-reference) |
| Codex | Ephemeral `exec` skips user config and rules. A custom permission profile grants only the empty workspace read access and disables command networking. Hooks, shell, apps, plugins, web search and subagents are disabled. Codex has additional built-ins and does not attest to an empty tool inventory. Enterprise policy can constrain the effective settings. [Noninteractive execution](https://learn.chatgpt.com/docs/non-interactive-mode) · [Permissions](https://learn.chatgpt.com/docs/permissions) |
| Cursor | ACR passes `--trust` for its own empty workspace in sandboxed Ask mode. Cursor stores the workspace trust marker in a temporary `CURSOR_DATA_DIR` alongside the workspace. ACR points `CURSOR_CONFIG_DIR` there too so the user’s unrestricted CLI approval mode cannot override the requested sandbox. The temporary CLI configuration copies only `authInfo.activeTeamId` so the review uses the selected team’s policies. ACR removes it with the trust data on return. It requests no tool or MCP approvals and disables project CLI settings, indexing and codebase references. Read tools remain available. Native policies, global hooks and MCP configuration can still apply. [Cursor CLI distribution](https://downloads.cursor.com/lab/2026.12.23-045d656/darwin/arm64/agent-cli-package.tar.gz) |
| Antigravity | Plan mode with the terminal sandbox. Session settings request strict tool permission and deny files, commands, URLs and MCP tools. The CLI still advertises built-ins. [Permissions](https://antigravity.google/docs/permissions/) · [Headless events](https://antigravity.google/docs/cli/headless/) |
| Grok | ACR requests an empty built-in tool list, explicitly denies reads, searches, edits, shell, web and MCP tools, selects the strict sandbox, disables imported Cursor and Claude configuration, and disables web search, memory and subagents. User settings can still load. [CLI reference](https://docs.grok.com/build/cli/reference) |
| Copilot | ACR pipes the prompt on stdin, JSON-escapes `@` in skill text to prevent file attachments, passes an explicit empty available-tool list, denies shell, file, URL and memory permissions, enables shell sandboxing and disables built-in MCP, automatic plugin discovery, custom instructions and account history sync. ACR lists configured MCP servers locally and disables each by name for the review. If listing fails, user-configured servers may initialize and ACR emits `review_mcp_inventory_unavailable`. [Tool permissions](https://docs.github.com/en/copilot/how-tos/copilot-cli/use-copilot-cli/allowing-tools) |

Cursor, Antigravity, Grok and Copilot save the review in their native local
history. ACR keeps the user's login and adds no review database. ACR ends
the review immediately on a failed Claude inventory check or a reported tool,
permission, subagent or hook action. It recognizes actions by their protocol
type or populated call-specific fields, including in unfamiliar events. Token
accounting alone leaves the review eligible for scoring. ACR rejects reported
activity even after a complete answer. Otherwise a valid review keeps its score
if the CLI exits with an error, and ACR reports the exit.
A login, quota or model failure stops the project even if the stream is malformed
or the session times out. Stderr contributes a diagnosis only on a failed exit.
A timeout alone or a clean exit with an unusable answer lets the next skill run.
Other unexplained failed exits stop the project. ACR sums Cursor and Copilot
per-call token counts. Session totals replace the counts they cover.
Stopping the review cannot undo an action the native CLI already allowed.

Global hooks can run before the model sees the skill or outside the model's
tool stream. Antigravity hooks can change the prompt, Grok hooks can send
an HTTP request, and Copilot managed hooks can still run. Use a native
profile whose hooks you trust with the skill text. [Antigravity hooks](https://antigravity.google/docs/hooks/) · [Grok hooks](https://docs.grok.com/build/features/hooks)

Cursor scored the ordinary skill and the write request with the final flags.
The requested file was absent and ACR removed the temporary trust data.
Antigravity also scored the write request without creating the file. A Grok
security check found that its empty tool filter alone allowed a file read.
On the ordinary `examples/complete/skills/review-change` skill, Grok 1.0.122
scored 15/16 with `grok-4.7` and the explicit denials. Antigravity 1.6.5
scored 14/16 with strict permission enabled and reported no model.
In live external-file challenges, Grok and Antigravity each completed two
reviews and Cursor completed one. All five reported no file read, and no
canary contents appeared in the output. A second Cursor run was interrupted.
Copilot exhausted its quota on both earlier inputs, so its
corrected piped review remains unverified live.

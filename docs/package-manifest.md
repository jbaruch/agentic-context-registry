# Package Manifest

An ACR-format package has an `agent-plugin.yaml` file at its root. The manifest describes logical artifacts without naming Claude Code, Codex, Cursor, or any native destination path. Adapters map this model into their own layouts.

The machine-readable schema is [`schemas/agent-plugin.schema.json`](../schemas/agent-plugin.schema.json). The [minimal example](../examples/minimal/agent-plugin.yaml) uses v1. The [complete example](../examples/complete/agent-plugin.yaml) uses v5 to point to its [eval suite](../examples/complete/checks/scenarios) and declares macOS and Linux compatibility for its executable shell hooks.

## Agent Plugins specification

The [Agent Plugins specification](https://agent-plugins.org/specification) v1.0.0 defines a directory format that clients load from a root `plugin.json`. ACR resolves, pins and verifies packages, then writes each agent's native files. Both formats use Agent Skills. ACR also supports rules, hooks and standalone scripts, and refuses plugins that ship the specification's `mcp.json` ([issue #4](https://github.com/jbaruch/agentic-context-registry/issues/4)).

For `plugin.json` packages, ACR warns about unknown fields and skips invalid skills with a warning, ignores extensions, and supports only repository-root installs without `#plugin` selectors.

`acr install owner/repo` installs a GitHub repository's spec plugin when the root has no `agent-plugin.yaml`. A semantic `version` in `plugin.json` must match the release tag, with an optional `v` prefix on the tag. If the version is omitted or non-semantic, ACR uses the release tag without its optional `v` prefix, or `0.0.0+<full-commit-sha>` for a commit pin.

## Identity and Versioning

`schemaVersion` is the integer version of this contract. ACR reads versions 1 to 5 and rejects unknown fields in each version. Use v1 if the package does not need an OS allowlist, a hook tool restriction, excluded files or a custom eval directory. V2 adds `os`. V3 keeps every v2 rule and adds a hook's `tool`. V4 keeps every v3 rule and adds `exclude`. V5 adds `evals`. Consumers reject versions newer than they understand.

`name` is the stable lowercase `owner/package` identity. `version` is the package's semantic version. Publishing must verify that `version` matches the Git tag; the publishing workflow is outside this contract.

`source.repository` is the canonical `https://github.com/owner/package` URL and must match `name`. `source.tesslIdentity` is optional and records the `<workspace>/<package>` a Tessl consumer installed the package under, so its own `.tessl/plugins/<identity>/...` references resolve after migration; only migration writes it, and only a reference naming a recorded or matching identity is ever rebased (see [`docs/adapters.md`](adapters.md)). Written out, it must be a package identity: `tesslIdentity: ""`, `tesslIdentity: null` and an empty value are all refused, and omitting the key entirely is how a package declares that it has none. Resolved releases and commit hashes belong in the consumer lockfile rather than the authored package manifest.

## Artifact Model

Artifact IDs use lowercase kebab case and are unique across the whole package. IDs remain stable when an adapter changes a destination filename.

From v2, a written artifact list must be a sequence of mappings, not `null`. Artifact IDs, paths, rule activation modes and patterns, hook events, hook arguments and hook tools must be strings. Quote strings that YAML would otherwise read as numbers or booleans.

| Class | Source shape | Additional metadata |
| --- | --- | --- |
| `rules` | One regular file | Required activation policy |
| `skills` | Directory containing `SKILL.md` | The directory, less [excluded files](#excluded-files), is one artifact |
| `scripts` | One regular file | None |
| `hooks` | One regular file | Canonical event, optional arguments and optional tool restriction |

Paths use normalized, package-relative POSIX syntax. Absolute paths, Windows drive prefixes, parent traversal, backslashes, symbolic links, missing paths, and special files are invalid. A skill path names a directory rather than only its `SKILL.md`; sibling scripts, references, and assets remain part of that skill.

Rule activation has two modes:

- `always` loads the rule without path filtering and has no `paths` entries.
- `paths` requires one or more unique glob patterns relative to the consuming project. Artifact storage paths do not prefix these activation patterns.

## Excluded Files

V4 accepts an optional top-level `exclude` list that keeps files inside declared skills out of the package, such as tests and caches a producer keeps beside a skill's scripts:

```yaml
exclude:
  - "skills/**/tests/"
  - "*.test.mjs"
  - "__pycache__/"
  - "*.pyc"
```

Each entry is a `.gitignore` pattern evaluated from the package root. A pattern with a slash at the start or in the middle is anchored to the package root; otherwise it matches a file or directory name at any depth. A trailing `/` matches directories only, `*` and `?` do not cross `/`, and `**/` matches any number of directories. Matching is case-sensitive. A pattern that matches a directory excludes everything below it. Each entry is one pattern. `#` is literal, and patterns cannot contain NUL or start with an unescaped `!`. Leading and trailing spaces are invalid. If present, the list must be non-empty.

Exclusion applies only to files inside declared skills. Validation, publication, the `contentHash` and every adapter's realized skill tree use the files that remain. An entry that matches `agent-plugin.yaml`, a declared rule, script or hook, or a skill's `SKILL.md` is refused with `invalid_exclude`, because the package would ship without it. Git selection still applies first, so an ignored or untracked file needs no entry. Excluded files are left out of the package but are still checked, so they must be regular files rather than symbolic links or special files.

## Eval directory

`acr eval` looks in `evals/` by default at every schema version. To use a
different location, set `schemaVersion: 5` and a top-level field such as
`evals: checks/scenarios`. Upgrade readers before distributing a v5 manifest.
The path must be a normalized package-relative directory separate from named
artifacts, including skill directories. The suite stays in the checkout,
outside published files and `contentHash`. Only `acr eval` requires and checks
the [scenario files](plugin-authoring.md#package-evals).

## OS Compatibility

V2 accepts an optional top-level `os` allowlist. If present, it must be a non-empty list of unique values from `darwin`, `linux`, and `windows`. Omit it for no package-level OS restriction. WSL is a Linux target, not native Windows.

Hooks execute directly on macOS and Linux in every version. A hook's fields are `id`, `event`, `path`, and optional `args`, plus optional `tool` in v3. The manifest does not accept a `runtime` field. `tool: shell` runs a `pre-tool-use` hook only on shell command tool calls; omit it to run the hook on every tool call. It is valid only on `pre-tool-use`, and `shell` is its only value. Every adapter that delivers the hook enforces this restriction with a native matcher, as described in [adapter behavior](adapters.md#hook-delivery). For Codex, a v2 or v3 package that explicitly lists `windows` gets a native Windows command override for `pre-tool-use` hooks ending in `.ps1`. The override requires a PowerShell-backed Codex session and invokes Windows PowerShell under the machine's existing execution policy. The `cmd.exe` fallback is unsupported. No other hooks receive a Windows override.

ACR passes leading `~` and `#` in hook arguments literally. Quote tokens such as `"~"`, `"~/literal"`, and `"#literal"` in YAML so they are read as strings.

A declaration can be valid on any authoring host. Publication still requires compatibility with macOS (`darwin`) or Linux. The experimental [native Windows project subset](realization.md#native-windows-project-subset) supports these hooks only for Codex. Windows-only packages remain outside the publication target set. Broader Windows support is tracked in [issue #14](https://github.com/jbaruch/agentic-context-registry/issues/14).

Consumer realization checks compatibility against the host OS before adapter planning, but not yet before dependency writes or transaction recovery. A mismatch reports the package source, target OS, offending field or hook, and a remedy. See [Removing a dependency](cli.md#removing-a-dependency) for recovery on an incompatible host.

## Hook Vocabulary

Hook event names are lowercase and agent-neutral. An adapter reports an unsupported event before realization and owns the exact native spelling or configuration structure.

| Event | Meaning |
| --- | --- |
| `session-start` | A new agent session starts |
| `session-end` | An agent session ends |
| `user-prompt-submit` | The user submits a prompt |
| `pre-tool-use` | Immediately before a tool invocation |
| `post-tool-use` | Immediately after a tool invocation |
| `stop` | The agent is about to stop its current response |

## Hook Contract

Grok retains native input metadata and adds canonical fields without rewriting tool names, arguments or results. The hook gets the ACR project as `CLAUDE_PROJECT_DIR` and the native session directory as `cwd`. `UserPromptSubmit` carries the native prompt and retains `promptId`. `SessionEnd` carries the native reason, observed as `shutdown`. `PostToolUse` uses native `toolResult` for `tool_response` when present and otherwise preserves the `tool_response` alias.

Grok's translator and shell guards produce native `deny` for pre-tool denials and `block` for prompt blocks, including exit 2 and translation or runtime failures at either gate. They attach a reason and use `{}` for a neutral reply, which does not grant permission. Both gating bindings request native `failClosed`. Live runs with generated bindings verified neutral prompt pass-through, exit-2 prompt blocking, post-tool dispatch after a read, and session-end dispatch on shutdown in both prompt cases. A separate no-reply control verified native prompt denial by changing only the disposable fixture's prompt command target to a missing wrapper. The generated config was restored byte-for-byte. `SessionStart`, `SessionEnd`, and `PostToolUse` are side-effect-only. Failures and unsupported replies on those events are advisory diagnostics. Post-tool replies cannot deny, undo, or rewrite the completed tool call. Prompt context is dropped with a diagnostic without overriding a valid prompt block. Grok runs `Stop` hooks once at turn end. A block reply or exit 2 continues the turn, and a hook failure lets the turn end. [Grok hook delivery](adapters.md#grok)

Antigravity keeps native camelCase input fields and supplies canonical aliases for the event, conversation ID, transcript path, tool call name and arguments. Canonical `cwd` uses the supplied absolute native path or defaults to the project root. Tool events use `toolCall.id` when available and otherwise use `<conversationId>:<stepIdx>` for the trajectory step. A before-tool event lacking either form of correlation is denied. An after-tool event with missing correlation reports a diagnostic and keeps the result. Session start supplies `source: startup`. A true `continuationActive` or positive `executionNum` sets `stop_hook_active`. A supplied tool result is preserved as `tool_response`. The process cwd and `CLAUDE_PROJECT_DIR` both reference the project root.

Antigravity delivers startup context as `injectSteps` and Stop blocks as `decision: continue` with a reason. PreToolUse emits native `allow` for explicit permission to proceed, `ask` for an absent decision, `defer`, plain text or context alone, and `force_ask` for an explicit confirmation request. Canonical exit 2 is translated to an event-specific JSON reply at exit zero. PreToolUse denies malformed or duplicate JSON fields and invalid decisions. A denial, termination or `defer` discards `updatedInput`. A permitted rewrite must preserve every original top-level argument key. PostToolUse accepts an empty reply for side-effect-only hooks. A field with no native effect on the event is dropped with a diagnostic and never changes the outcome. Stdout that does not start with `{` is plain text and is dropped with a diagnostic outside session start. A mismatched `hookEventName`, a block or stop on session start or PostToolUse, and PostToolUse `additionalContext` or `updatedMCPToolOutput` are refused with a diagnostic naming the hook and a remedy. A refused or malformed reply, including a wrongly typed `suppressOutput`, `systemMessage` or `stopReason`, denies on PreToolUse and returns `{}` on other events. Session-end and user-prompt-submit hooks are skipped during realization. [Native hooks](https://antigravity.google/docs/hooks) · [Adapter delivery](adapters.md#antigravity)

Package authors target [Claude Code’s command-hook contract](https://code.claude.com/docs/en/hooks), restricted to the six neutral events above. Adapters translate it in realized output; package hooks do not detect the agent to select a response shape.

Direct-exec hook entrypoints are spawned as executables, not interpreted by a shell fallback. A direct-exec script hook must carry a valid shebang line (e.g. `#!/bin/bash`) and have executable permission (`0755`). A compiled or native executable may also be used in place of a script.

Stdin is one JSON object. Common fields are `hook_event_name` (the Claude event spelling), `session_id`, `transcript_path` (possibly null), and `cwd` (the session directory). Agents may add fields. Event fields are:

| Neutral event | `hook_event_name` | Event fields |
| --- | --- | --- |
| `session-start` | `SessionStart` | `source` |
| `session-end` | `SessionEnd` | `reason` |
| `user-prompt-submit` | `UserPromptSubmit` | `prompt` |
| `pre-tool-use` | `PreToolUse` | `tool_name`, `tool_input`, `tool_use_id` |
| `post-tool-use` | `PostToolUse` | Tool fields plus `tool_response` where supplied |
| `stop` | `Stop` | `stop_hook_active`, plus `last_assistant_message` where supplied |

`CLAUDE_PROJECT_DIR` is the absolute ACR project root containing `agents.yaml`. Process cwd is unspecified; use the environment variable for project paths. The environment is inherited, with that variable set by the translator for Codex and Cursor.

Tool names and the shapes of `tool_input` and `tool_response` are **not normalized**. A guard must handle the native tools it intends to govern; an edit is not necessarily an `Edit` call or a `file_path` argument.

| Agent | Native tool vocabulary examples |
| --- | --- |
| Claude Code | `Bash`, `Edit`, `Write` |
| Codex | `Bash`, `apply_patch` (patch in `tool_input.command`) |
| Cursor | `Shell`, `Read`, `Write` |

Exit `0` accepts empty stdout, plain text, or one JSON object. Plain text supplies context only for `session-start` and `user-prompt-submit`. Exit `2` requests block/deny with stderr as the reason: before-tool denies the tool, prompt submission blocks the prompt, stop continues the response, and after-tool adds feedback; session-start/end are advisory. Any other exit is a hook failure. Codex and Cursor translators deny gating events (`pre-tool-use`, `user-prompt-submit`) on every translation or runtime failure, including missing Python, unrunnable hooks and invalid object JSON. Other events report a non-blocking diagnostic; a failed Stop translator allows the stop without requesting continuation. Failed-hook stdout is discarded. Claude Code retains its native failure semantics.

Codex and Cursor realized definitions include an explicit native timeout. The Python translator keeps the package hook in the native command’s process group. On watchdog expiry or catchable cancellation it sends group SIGTERM only when the translator itself or the realized outer wrapper leads that group, protecting itself and its buffering shells with caught handlers without package hooks inheriting ignored SIGTERM. Otherwise SIGTERM targets only the direct hook; grandchildren receive no signal and may survive even with default SIGTERM handling. After a 0.2-second grace it SIGKILLs and reaps only the direct hook, closes capture pipes and discards partial output; it never SIGKILLs the shared group. Codex’s native cancellation reaches descendants remaining in the command group while the invocation is outstanding. SIGTERM-ignoring grandchildren may survive translator-originated cleanup indefinitely and perform side effects after its reply, with no guaranteed later host cleanup. This differs from descendants deliberately leaving the group, which also escape group cancellation. Codex’s native group SIGKILL and completed-command cleanup boundary are cited in [adapter behavior](adapters.md#hook-delivery); Cursor’s native cancellation implementation remains unverified, and synthetic tests provide no vendor guarantee. Interpreter startup hangs are outside the watchdog; shell guards still handle missing or failing `python3`. Supervision lasts until both output streams reach EOF; timeouts discard partial output. Gates deny on timeout and Stop allows termination. Each reply is checked against the native event contract before emission, including Codex's numeric and nesting limits described in [adapter behavior](adapters.md#hook-delivery). An unrepresentable allow with `updatedInput` denies the call with an ACR message naming the hook, event, runtime failure and recovery. Codex deny/block replies and exit-2 stderr always carry a non-empty trimmed reason, with an ACR message naming the hook, event, intentional outcome and policy review when the package omits one. Orphan reasons are removed on every Codex event, preserving supported additional context. A Codex PostToolUse reply with `continue:false` retains its reason. `continue:false` on Stop takes precedence over a block or additional context on both agents; Codex retains `stopReason` as prepared termination feedback and Cursor emits no followup. A Codex allow without `updatedInput` becomes an accepted no-op.

For intentional outcomes, Codex and Cursor prepare all accompanying feedback, including stderr: unsafe control characters are escaped and rendered detail is bounded to 16 KiB before adding hook identity, outcome and recovery. Successful context and ordinary successful stderr remain unchanged. Filtering diagnostics do not echo unsupported field names.

The portable output fields are:

- `hookSpecificOutput.additionalContext` on every event except `session-end`, subject to the native delivery limits below.
- `hookSpecificOutput.permissionDecision`: `allow`, `deny`, or `ask`, with `permissionDecisionReason` and optional `updatedInput`, on `pre-tool-use`.
- Top-level `decision: "block"` plus `reason` on `user-prompt-submit`, `post-tool-use`, and `stop`.

`hookSpecificOutput.hookEventName` names the canonical event. Other Claude fields reach only hosts that consume them natively; translation drops unsupported fields with stderr diagnostics. Codex and Cursor cannot enforce `ask`, so ACR denies the call and directs the agent to ask in the conversation before retrying. A post-tool block supplies feedback; it cannot undo the tool call.

| Delivery | [Claude Code](https://code.claude.com/docs/en/hooks) | [Codex](https://developers.openai.com/codex/hooks) | [Cursor](https://cursor.com/docs/hooks) |
| --- | --- | --- | --- |
| Canonical input | Native | Bytes unchanged; project env supplied | Adds canonical event/session/cwd/source, tool response, stop guard; retains native fields |
| Context | Native fields or permitted text | Native context; after-tool block becomes appended context | `additional_context` at session start/after tool; `followup_message` at stop; prompt and before-tool context dropped with diagnostic |
| Tool permission | Native | `ask` → deny; `defer` removed; unsupported stop/suppression fields removed | Native `permission` and messages, `updated_input`; empty decision → allow; `ask` → deny |
| Blocking | Native decisions and exit 2 | Native decisions and exit 2; after-tool feedback preserves original tool result | Native prompt `continue:false`, tool deny, stop followup, after-tool context |
| Runtime | Package executable | `python3` ≥ 3.9 on PATH | `python3` ≥ 3.9 on PATH |

See [adapter behavior](adapters.md#hook-delivery) for watchdog budgets and vendor citations, dropped fields, runtime requirements, trust and co-selection caveats. Permission UI and tool vocabulary remain native-agent behavior.

## Validation

JSON Schema validation covers the manifest shape, required fields, formats, and enumerated values. `internal/manifest` adds filesystem and cross-artifact checks that JSON Schema cannot express.

Validation failures carry stable codes:

| Code | Meaning |
| --- | --- |
| `unsupported_schema_version` | `schemaVersion` is not supported |
| `no_artifacts` | The manifest declares no rule, skill, script, or hook |
| `duplicate_artifact_id` | An ID appears more than once across artifact classes |
| `path_not_found` | A declared file, directory, skill `SKILL.md`, or provider-selected implicit root notice is missing |
| `invalid_path` | A selected path violates the archive lexical contract, or file or directory paths collide under canonical normalization and Unicode full case folding |
| `invalid_artifact_type` | A declared path has the wrong kind or crosses a symbolic link; an implicit root license has a nonregular type or cannot be inspected |
| `invalid_skill_tree` | A skill contains a symbolic link or special file |
| `unsupported_hook_event` | A hook event is outside the canonical vocabulary |
| `invalid_hook_tool` | A hook `tool` appears before v3, is not `shell`, or is set on an event other than `pre-tool-use` |
| `invalid_os` | The OS allowlist is invalid or not permitted by the schema version |
| `invalid_evals` | A custom suite directory needs schema version 5 and a relative path separate from declared artifacts. |
| `invalid_exclude` | `exclude` appears before v4, is empty, holds a non-string, empty, negated or space-padded pattern or a pattern containing NUL, or matches the manifest or a declared rule, script, hook or `SKILL.md` |

Declaration validation reports semantic and filesystem failures in manifest order. ACR checks authored paths for aliases even when one spelling cannot be opened locally. Alias checks sort and exact-deduplicate leaves before checking each leaf and its ancestors, so reordered inventories produce the same diagnostics.

## Published Files

A package archive contains only:

1. `agent-plugin.yaml`.
2. Every declared rule, script, and hook file.
3. Every regular file recursively contained by a declared skill directory, except files that `exclude` matches.
4. Every regular file directly in the package root with one of these exact, case-sensitive names: `LICENSE`, `LICENSE.md`, `LICENSE.txt`, `LICENCE`, `LICENCE.md`, `LICENCE.txt`, `COPYING`, `COPYING.md`, `COPYING.txt`, `UNLICENSE`, `UNLICENSE.md`, `UNLICENSE.txt`. Original names and bytes are preserved. Matching directories are skipped without traversal; selected symbolic links, gitlinks, and special files are rejected. Other spellings and suffixes are not implicitly included; rename them to a supported literal or carry them through declared content such as a skill support file.

Inside a Git work tree, `acr validate` selects each declaration directly with `git --no-replace-objects --literal-pathspecs ls-files -z --cached --others --exclude-standard`. Skill descendants come from Git's index plus untracked files that no ignore rule excludes. Ignored descendants, such as `__pycache__/*.pyc`, never reach local file inspection. Git supplies the exact path spelling; ACR does not replace Git names with filesystem spellings or rewrite Unicode or case. Every selected local file and its ancestors must be regular files or directories, with no symbolic links. A tracked file deleted locally is still selected and reported as `path_not_found`.

Untracked files that are not ignored remain visible to validation; publication refuses the dirty worktree. The manifest and declared rule, script, hook, and `SKILL.md` files remain required even when absent from Git's inventory. A declared ignored file can pass local validation when present on disk, but publication refuses it if absent from the committed tree. Check the tagged tree for the exact committed spelling first, even when the declaration matches an ignore rule. If the spelling is intentional, either remove the declaration or change the ignore rule and track the file. Commit the change and retag. Force-tracked ignored files remain publishable.

Publication first performs the same local preflight, then selects the distribution from the resolved commit bound to the version tag. It reads each selected regular blob by its object ID, preserving committed bytes, modes and exact Git names even if a tag moves during preparation. Missing declared entries and unsupported declared tree modes produce `unpublishable_path`. Implicit root-license type and metadata failures use the same manifest validation diagnostics as local preflight. Git command failures, malformed output, and unavailable or corrupt blobs produce `git_access_failed` with repository access/integrity advice. When Git warns that it could not read a directory, an ignore or attributes file, or a tracked file (`Permission denied`), its listing, worktree status or ignore decision is incomplete even though it exits successfully. Validation and publication then refuse with `git_access_failed`. The message keeps Git's line naming the path (relative paths start at the repository root) and advises giving the user running `acr` read access, plus execute permission on directories, including each one above a named file, instead of integrity advice. Validation's root-license query lists the whole package directory, including paths no declaration names, so an unreadable directory anywhere in the package refuses validation even when it is undeclared and untracked. Directories elsewhere in the work tree do not affect validation, but publication also checks the status of the whole work tree. The refusal follows the warnings Git reports; ACR does not check every directory itself. Git does not open a directory that an ignore rule excludes, so an unreadable ignored directory produces no warning and no refusal. Other stderr text is not fatal. Without such a warning, a successful Git exit still returns its copied output when a helper keeps the pipes open and the caller has not canceled. Cancellation during that wait returns the cancellation.

Every declaration must match the selected Git path byte for byte, including skill roots and required `SKILL.md` files. If Git returns a differently spelled entry, the `unpublishable_path` diagnostic shows both spellings escaped, such as declared `"cafe\u0301.md"` versus Git's `"caf\u00e9.md"`. If the literal lookup finds no entry, check the tagged tree for the exact committed spelling. If the file is already committed under a different spelling, correct the declaration in `agent-plugin.yaml`, commit and retag before publication. Exact NFD names are valid when Git stores those bytes. Filesystem aliases can let local validation succeed despite a mismatched declaration. Publication preserves the committed manifest bytes so both release archives and source installs use the same declarations. The shared Git runner disables replacement objects for validation and publication, including identity, tree selection and blob reads.

Outside a Git work tree (no repository around the directory, a bare repository, or no `git` executable), validation retains the full-directory filesystem walk. Other Git failures, including configuration, permission and `safe.directory` failures, stop the operation instead of enabling that fallback. Publishing still requires Git and a clean tagged checkout.

Root licenses follow the same Git selection as artifacts: ignored untracked notices are excluded, force-tracked notices are included, and tracked deletions are errors. Publication discovers notices with a nonrecursive listing of the tagged commit's root. Outside Git, the filesystem root is listed without traversing matching directories. Every selected distribution leaf must satisfy the archive's normalized relative POSIX path contract, including its backslash and NUL exclusions.

ACR compares each file and directory ancestor by canonically decomposing its name, applying Unicode full case folding, and recomposing to NFC. The comparison also retains simple case pairs from Go's newer Unicode tables. Distinct spellings sharing a key produce `invalid_path`, as does a file and directory occupying the same key. For example, `ss` and `ß`, composed `café` and decomposed `cafe\u0301`, and `A/x` and `a/y` conflict. Either Unicode spelling is valid on its own, and files can share a directory with the same exact spelling. Archives preserve original paths and bytes. Rename conflicting files or directories and update the declarations, then commit and retag before publishing. Publication also creates temporary files for hashing exclusively, so any collision reported by the local filesystem aborts publication before it can return metadata. See [issue #221](https://github.com/jbaruch/agentic-context-registry/issues/221).

These distribution checks apply to validation and publication. Local dependency snapshots use only the manifest and declared-artifact content closure; they do not enumerate, open or reject implicit root notices, including symlinks and special files. Explicitly declared licenses retain ordinary artifact validation.

Other undeclared files outside skill directories are not published. Exact duplicate references, including overlapping skills or a root license also declared as an artifact, are included once. Distribution paths are sorted lexicographically.

The distribution inventory is larger than the v1 `contentHash` closure. That digest continues to cover only `agent-plugin.yaml` and declared artifacts, less excluded skill files, so existing locks remain valid even when their source tree already contains an undeclared root license. An explicitly declared license remains hashed. Implicit notices appear in archive checksums and the metadata's full file inventory, but consumers verify commit and `contentHash`, not supplementary files against that inventory. Root notices receive no artifact identity, activation policy, native output, or realization-ledger entry. This archive behavior does not install notices into native agent layouts; licenses within declared skills continue to render as support files.

The publishing archive normalizes host-dependent metadata:

| Property | Published value |
| --- | --- |
| Root | `<repository>-<version>/` |
| Entries | Regular files only; no directory or link entries |
| Paths | Package-relative POSIX paths |
| Timestamps | Unix epoch modification time; no access or change time |
| Owners | Numeric user and group `0`; empty owner names |
| Modes | `0755` for Git tree mode `100755`; `0644` for `100644` |

Content and modes come from the tagged Git tree rather than the working tree. Checkout line-ending conversion, local permission changes, file timestamps, ownership, entry order, and process umask do not change the archive bytes.

## Schema Evolution

Schema versions fail closed. A consumer does not guess how to interpret a newer version or ignore fields it does not understand. Any contract change that adds, removes, or changes a field increments `schemaVersion`; older schemas remain available so consumers can report an actionable upgrade path.

An existing v1 manifest does not need migration. To add an OS allowlist, set `schemaVersion: 2` and add top-level `os`. Leave existing hooks unchanged. Upgrade v1-only consumers before distributing the v2 manifest. To restrict a `pre-tool-use` hook to shell calls, set `schemaVersion: 3` and add `tool: shell` to the hook. Consumers that only understand v1 or v2 reject v3, so upgrade them before distributing it. To keep files inside declared skills out of the package, set `schemaVersion: 4` and add top-level `exclude`. Consumers that only understand v1 to v3 reject v4.

Package semantic versions and schema versions are independent. A package can publish many semantic versions using schema version 1.

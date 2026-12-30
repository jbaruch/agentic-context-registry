# Producer conversion from Tessl plugin manifests

`acr migrate tessl-plugin [PATH]` offers two producer modes. The default adds `agent-plugin.yaml` for dual distribution and preserves source files. `--acr-only` plans and applies a supported clean conversion, including target identity and retirement of selected Tessl producer metadata. PATH is the plugin package root and defaults to `.`.

```text non-executable
acr migrate tessl-plugin [PATH] [--dry-run] [--json] [--repository URL] [--acr-only [--package-version SEMVER] [--conversion-input PATH]]
```

Consumer inventory (`acr migrate tessl`) is a separate command. This page covers only producer conversion.

For the default mode, follow the [dual-publishing contract](publishing.md#dual-publishing). Clean mode uses the explicit tag sequence below.

Both default conversion and `--acr-only` preserve an existing `evals/` tree byte for byte.
Run `acr eval PATH` in the converted checkout to preview the suite at its default location. After a nested `--acr-only` conversion the suite stays at `PACKAGE_PATH/evals`. To preview it with the generated manifest, move it to an unused `evals/` at the output root and run `acr eval .` there. To keep the nested layout, first upgrade the publishing workflow’s `acr-version` to a release that accepts schema 5, then set `schemaVersion: 5` and `evals: PACKAGE_PATH/evals` in the root manifest. The generated tag workflow pins v0.23.0, which accepts schemas 1–4.

## Clean ACR-only conversion

Choose the target repository in the command. A clone URL ending in `.git` is normalized to the repository URL. Its `OWNER/REPO` becomes the ACR package identity even when the original Tessl name differs. The source version is preserved unless `--package-version` overrides it. Neither identity nor version needs a post-conversion manifest edit.

```text non-executable
acr migrate tessl-plugin plugins/example --acr-only --repository https://github.com/OWNER/REPO --package-version 1.2.3 --dry-run --json
acr migrate tessl-plugin plugins/example --acr-only --repository https://github.com/OWNER/REPO --package-version 1.2.3 --json
```

Text previews list file changes and package contents. Receipt diffs are available with `--json`. Review the dry-run's before/after file contents, diffs, removals, permission bits, identity and version, and `publishedFiles`. For files changed by [reviewed conversion input](#reviewed-conversion-input), the report omits file contents. Apply the same command without `--dry-run`. Commit the resulting repository, create and push `v1.2.3`, and run `acr publish` at the repository root, or use the translated tag workflow. The command executes no package scripts, agents, model services or publishing operations.

Version 1 JSON reports always include `before` and `after` as strings, including an empty string for a missing file image. For a file image that is not valid UTF-8, the text field shows replacement characters (U+FFFD) and the report also includes `beforeBase64` or `afterBase64` for that image. When present, that field is authoritative and decodes with standard base64 to the exact bytes. Otherwise, the UTF-8 bytes of the text field are exact. The `diff` field is display-only and may contain replacement characters.

The enclosing Git checkout is the output boundary; outside Git, the selected directory is the boundary. The converter writes root `agent-plugin.yaml` and retains nested package files with prefixed artifact paths. Multiple authored packages, competing ACR manifests, symlinks in selected producer/workflow paths and path escapes refuse. Unrelated repository symlinks are preserved without traversal. The shared Tessl parser still validates artifact IDs, hooks, activation and manifest disagreements.

Clean conversion supports these deterministic changes:

- In a non-executable root `README.md`, replace a literal `tessl install SOURCE-MANIFEST-NAME` in a closed, top-level fence directly under `## Installation`. The fence must be unlabelled or labelled `sh`, `shell`, or `bash`, and contain no other command, argument, or shell syntax. Only the command bytes change. The replacement is `acr install github:OWNER/REPO`, bound to the explicit `--repository` and the mapped package identity. It requests the destination repository's latest stable GitHub release with an installable ACR publication. It does not pin `--package-version` or promise the same release, agent selection, install paths, or recovery behavior as Tessl.

- Translate `tessl plugin lint` and `tessl plugin lint .` to `acr validate .` when a standalone Markdown instruction names “the root of the checkout containing this file” and the selected package is at that root. For example, write “Run `tessl plugin lint .` from the root of the checkout containing this file.” or put just the Tessl command in a `sh`, `shell`, or `bash` fence introduced by “From the root of the checkout containing this file:”. Unqualified phrases such as “the repository root” and “the checkout root” do not identify which checkout to use. The converter does not rewrite commands in raw HTML, including ordinary HTML tag blocks that continue to the next blank line. Use an ACR build that includes `validate`. The commands both validate a local package, but their diagnostics and exit statuses are not interchangeable. Nested or dynamic targets, executable paths, wrappers, and other operations are not translated.
- Keep public provenance labels, checkout-only `.gitignore` data and stable Pyright `include` paths. In shell scripts and recognized shell fences, preserve literal Tessl text only when the source establishes a nonexecuting use. Runtime files use the shell scanner for `.sh` paths or an exact first-line `#!/bin/sh`, `#!/bin/bash`, or `#!/usr/bin/env bash` header, with LF or CRLF. In the executable body, only backslash immediately followed by LF can continue a shell word. A CR remains part of the shell input. Examples of preserved text include lexical comments, literal redirection paths, known option values for standard launchers, and fixed-format `printf` output that is neither captured nor redirected in the analyzed source. That rule also applies inside literal interpreter bodies and to interpreter arguments in slots proven to reach the direct print. It does not guarantee output goes to a terminal or resolve inherited descriptors outside the analyzed source. Captured output stays unproven even if immediately reprinted. Redirected output and assignment values also retain their diagnostics. A proven fixed `printf` format still reports detected Tessl state or metadata references.

  Shell preservation requires supported syntax and a locally established utility binding. A proven search-path change can invalidate a bare name without invalidating an explicit system path. Opaque earlier commands, unsupported syntax, and unproven shell expansions can withhold a later exemption, even for an explicit system path. These contexts do not cause refusal by themselves. The converter checks shell expansions separately from their surrounding arguments, and checks literal interpreter bodies and simple `env -S` split words together with trailing arguments. Noninteractive `sh -n` can prove that a literal body is not executed, but not that its parent command avoids expansion. The converter does not execute scripts, evaluate expressions, or discover executable names assembled entirely at runtime. Refusals report the original path, line, and unresolved behavior before starting a transaction.
- Resolve a Markdown inline code span when its decoded value is exactly one declared file path. Markdown padding can include LF or CRLF, and escaped pipes in GFM table cells count as literal pipes. A unique destination changes only the path and preserves the span's delimiters and padding. An unchanged destination preserves the entire span byte for byte. Missing and ambiguous owned paths refuse before writes, as do replacements that would break the existing code span. A complete installed skill path can also be rewritten as one operand in a single-line span. In a span attached to a word, a later operand can name a complete static skill file. Only unquoted, unescaped spaces and tabs, including spaces from LF or CRLF folds, separate these operands. Vertical tabs, form feeds, and bare CR remain part of the word. In shipped Markdown, that later operand can start with one `./`, which conversion removes when writing the canonical path. Empty quote pairs at either edge of a supported operand, as in `""skills/check/data.txt` or `"skills/check/data.txt"''`, contribute nothing to the argument and keep their original bytes, as do the fold and the first operand. Unsupported compound owned paths still refuse.
  In shipped Markdown instructions, a complete code span such as `skills/example` can also name a retained directory. The path must identify one declared skill root with a publishable `SKILL.md` and a supported native rebasing boundary. Conversion adds the trailing slash to the repository-relative path and preserves the surrounding prose, delimiters, and padding. It does not infer paths from bare skill names.
  A recognized bare URL stays unchanged, including its query and code spans that start inside the URL. This includes GFM `www.` links and scheme URLs with internationalized hostnames. Only the first URL attempt in a token counts. If it is malformed, a later link-like suffix cannot shield a code span from lookup. Raw whitespace and Markdown boundaries such as the end of a link, HTML anchor, or table cell start a new token.
- Outside inline code, rewrite complete references to existing files in declared skill trees into repository-relative paths, including owned `.tessl/plugins/<source-identity>/...` references and whole cross-skill link destinations. It uses the same boundary scanner as native realization for ordinary text. A canonical skill root with a trailing slash is also supported. Missing files, other directory-only references, dynamic suffixes, emphasis without code delimiters, quoted interiors, opaque structured contexts, redirections and other unsupported owned paths refuse in all authored files. Literal links to declared rule files in the non-shipped package README can remain checkout links. Other standalone rule and hook references outside inline code refuse because native rebasing has no path contract for those artifacts. Hook paths use the shared closed parser. Owned runtime paths in hook arguments require manual migration. Foreign references and attribution remain unchanged.
  In a Git checkout, a skill file must be tracked or nonignored to supply an exact destination. A whole Markdown file destination can use angle brackets and start with one `./`. An exact skill-file code span or link destination in shipped Markdown must rebase in the native renderer, even if its checkout spelling is already canonical. Conversion and realization share the Markdown boundary rules. An opener attached to an ordinary word is not a native boundary for the first code operand or the link destination. If native rendering would skip a shipped skill-file operand, conversion reports the original line and refuses before writing. A non-shipped package README keeps literal checkout links to declared rules, including one leading `./` and any fragment.
- Resolve a legacy installed directory only when it names one declared skill tree or a real subdirectory with published content. In the top-level `include` array of a checkout-only, non-executable `pyrightconfig.json`, remove the owned mount prefix and keep the relative path, supported glob suffix and other JSON bytes. Two written components that can match `.tessl` and `plugins`, including with an intervening whole-component `**`, identify a possible mount in either a relative or absolute operand. A recursive `**` can also supply either mount component when the other component contains literal text, as in `packages/**/plugins/**` or `packages/.tessl*/**`. These uncertain mount scopes require review and do not authorize a rewrite. An ordinary recursive glob like `docs/**/*` does not by itself identify a mount. Review other match syntax manually. The converter does not expand globs.
  An exact directory selector may contain literal spaces, as in `"./skills/alpha/bin tools"` after migration.
- In shipped Python skill files, a lexically proven comment can name a declared skill directory by its complete path, such as `# See skills/example for the schema.` A shebang, if present, must name a supported Python interpreter. The active source encoding declaration is left unchanged. The checkout- and package-relative interpretations must identify only one destination, with a publishable `SKILL.md` and a native rebasing boundary. Conversion rechecks that the source file and entrypoint are publishable before writing and before completing the transaction. It replaces only the directory operand with its repository-relative spelling and trailing slash. String bodies, partial paths and separate filenames in the comment do not authorize a rewrite.
- In shipped Python skill files, one whitespace-delimited bare skill root can also be rewritten inside a plain function docstring. The function must be an undecorated top-level `def` with a simple list of parameter names and a provable indented body. Its first direct statement must be one unprefixed triple-quoted literal with no escapes or tabs. The path must identify one checkout or package-relative destination with a publishable `SKILL.md`. Conversion adds the trailing slash to the checkout-relative path and checks the whole file through the native renderer so only authorized paths change. Assignments, arguments, later strings and parenthesized mentions do not authorize this rewrite. This intentionally changes the function's `__doc__` wherever Python retains docstrings, so introspection and generated help can show the new path. The function's executable statements are unchanged. If the original `__doc__` value must be preserved, migrate the reference manually.
- In shipped `test_*.py` skill fixtures, a complete unescaped single- or double-quoted assignment in the leading block of literal assignments or a proven function suite can become a repository-relative path for native realization. The converter keeps the quote delimiter and adds a trailing slash to a bare skill root. In a function suite, it can also collapse a parenthesized sequence of adjacent ordinary literals to one literal when their combined value names an exact published skill file. Comments between the literals prevent that rewrite. Both forms require a native rebasing boundary. A proven fixture assignment can be rewritten alongside a proven function docstring in the same file when native rendering changes only the authorized operands. Unrecognized suites do not authorize rewrites, but the converter still checks later strings and split mounts. If ambiguous indentation breaks scope proof, a complete statement at column zero can establish a fresh scope. Mounts in f- or t-string replacement expressions are reported for review and never rewritten. If the converter cannot establish a lexical boundary, it refuses conversion rather than guessing. The converter decodes simple and numeric escapes only to flag unsupported operands for review. It does not evaluate Python or resolve named Unicode escapes. Review computed operands and assignments whose boundaries cannot be proven manually.
- Recognizing a mount is not proof of a rewrite. Only the exact owned installation prefix in a normalized relative POSIX directory path, optionally starting with `./`, can be rewritten. Absolute paths, alternate separators, internal dot steps, foreign and aggregate mounts, and detected mount-shaped fixture strings that could also be prose require review.
- Scan stamped CHANGELOG sections through the source version literally. Preserve their bytes and exact surviving checkout paths. Reviewed input can replace unresolved references or [archive obsolete records](#archive-an-obsolete-changelog-record). Unreleased sections follow the ordinary instruction checks. Preserve supported rule activation globs in the manifest and put any accompanying scope condition in the rule body, where adapters can read it after stripping the original frontmatter. Activation paths describe the consumer checkout. Literal path components, component-local `*` and `?`, and whole-component `**` are supported when the pattern cannot select checkout-root Tessl state and does not target a nested Tessl installation. For example, `skills/tessl-helper/**` and `docs/release!/*.md` stay unchanged, while `.tessl*/plugins/**` and `**/*.py` require a reviewed policy conversion. Negation, extglobs, character classes, braces, and other unsupported syntax also require review. A native skill destination does not prove equivalent activation scope.
- Retire only the selected `.tessl-plugin/plugin.json`, `tile.json`, `.tesslignore` and `.tileignore` files when present. Empty directories stay. Ignore entries carried into `exclude` are noted as such. Other retired ignore entries are listed in notes with literal, directory and simple-glob matches against the publication inventory; other ignore syntax needs review against the complete `publishedFiles` list. Original name, repository, homepage, author and license metadata becomes comments in the distributed manifest. Root agent instructions, consumer `tessl.json`, install state, foreign installed content and unrelated files stay untouched.
- For a repository-root or standalone package, retire only the comments and markers of a recognized Tessl block in the active root `.gitignore`. ACR matches the complete Coding Policy template or the exact historical block from frequent-flyer-advocate. The original exclusions and user lines keep their bytes and order. The converter preserves the active filename's authored spelling and leaves inactive root case variants unchanged. It adds an exception only when needed to admit the root `.agents/registry.lock` file. Other paths, including a directory named `registry.lock`, keep their ignore decisions. Both package types use native filename lookup for nested `.gitignore` files. Git checkouts use Git's effective pattern case setting. Standalone packages get one result for both pattern settings on the current filesystem, without consulting Git configuration. Moving the package to a filesystem that resolves names differently can change which files Git reads.
- Conversion refuses unknown, altered or ambiguous active blocks, newly activated nested ignore files (including applicable index entries), and observed case variants that a folded lock exception could expose. Even without a new exception, conversion refuses when a competing spelling could prevent ordinary Git staging from recording the lock as `.agents/registry.lock`. A distinct empty directory or one containing only ignored files does not supply a staging spelling. An embedded Git repository may itself be staged even when it has no worktree files. Conversion refuses embedded Git metadata at the exact `.agents` directory or a gitlink indexed at `.agents`. With `core.ignoreCase=true`, a case-equivalent index spelling such as `.Agents` also blocks conversion. The index check applies even when the directory is missing from disk. Make `.agents` an ordinary project directory, reconcile any conflicting gitlink in the outer index, and rerun the dry-run. If standalone verification encounters embedded metadata in a potential alias, rerun the dry-run from the intended Git checkout. If an active nested ignore rule excludes the lock, the diagnostic names its source, winning line and matching mode. Standalone diagnostics describe the mode tested, not a detected Git setting. The root `.gitignore` cannot override this rule. Reconcile it in the effective nested source, preserve unrelated ignore decisions, and rerun the dry-run. Clearing the nested rule does not establish that ordinary Git staging will admit the lock. Apply rechecks the effective ignore and staging decisions and refuses or rolls back if they no longer support the preview.
- Git can still apply a root `.gitignore` from its index when a sparse checkout leaves the file off disk. Dry-run and apply refuse in this case. Include `.gitignore` in the sparse checkout or run `git sparse-checkout disable` to materialize it, then rerun the dry-run.
- If a blocking nested ignore comes only from the index, inspect the index copy with the `git show` command in the diagnostic. Materialize and reconcile the file without losing unrelated rules before rerunning the dry-run. Evaluating ignores and staging may read effective Git-configured excludes outside the conversion's output boundary. The report does not include the contents of those excludes.
- Preserve source permission bits, including executable status. A planned fresh regular file with mode `000` refuses as `unsupported_file_mode` before a successful plan or any writes: ACR cannot preserve verification access on the new inode. The original source stays intact. Unchanged readable `000` files in deterministic conversion and intentional deletion of readable `000` metadata remain supported. Ordinary read-only files and traversable read-only directories remain supported. Publication normalizes permissions through Git to executable `0755` and ordinary `0644`; installation and native materialization preserve those statuses. No consumer `chmod` or interpreter-prefix repair is required.
- Preserve license and notice bytes. Regular root files with one of the [twelve exact, case-sensitive names](package-manifest.md#published-files) ship automatically. Rename other spellings to a supported name or carry them inside a declared artifact. Conversion protects exact, dot-suffixed and hyphen-suffixed `LICENSE`, `LICENCE`, `COPYING`, `UNLICENSE`, `NOTICE`, `COPYRIGHT` and `AUTHORS` names (case insensitive) at every depth, including the repository and selected-package roots. A protected notice outside the published inventory still blocks clean conversion with its path.

Markdown shell fences are classified as copyable shell text. A physical CRLF counts as LF for this check, but a literal CR stays part of the text. This does not normalize the file on disk or change how executable files are scanned.

### Recognized publication workflow

The supported form has `on.push.branches: [main]`, an optional name, and one Tessl job on `ubuntu-latest` containing only `actions/checkout@v4` with no options followed by `tesslio/patch-version-publish@v1`. Workflow-level `permissions` may be omitted. An explicit map must include `contents: write` and may also include `pull-requests: write`. Publisher inputs are `token: ${{ secrets.TESSL_TOKEN }}` and a literal `path` equal to the selected package (`.` may be omitted). Optional step/job names are accepted. YAML aliases, merges, duplicate keys, additional steps, other publisher inputs and custom workflow logic refuse.

The converter creates `.github/workflows/acr-publish.yml`, triggered by `v*` tags, calling the ACR reusable workflow at commit `d3bc96b33b42293aecd1702c04aa94513a3dab1b` with explicit `path: .` and `acr-version: v0.23.0`. Renew these pins after stable ACR releases with workflow contract verification. This deliberately changes automatic patch publication on main into explicit version tags. The old publication job is removed; independent test jobs retain their exact bytes and original trigger. A workflow containing only that publisher is retired. Dependent jobs, unknown Tessl logic, conflicting output, review gates and skill-review thresholds have no automatic translation. The converter picks a translator only from decoded `uses` values, so comments and strings that name a publisher do not affect the choice. If one workflow uses both publishers, or more than one of either, the converter refuses it. A flow-style jobs map refuses when removing the publisher job would change any other job.

### Fleet publisher callers

A job calling `jbaruch/coding-policy/.github/workflows/publish-plugin.yml` is translated in place to `jbaruch/agentic-context-registry/.github/workflows/publish-from-branch.yml`, with the workflow and its `acr-version` both pinned to ACR commit `1a80595d89fba49b5bae626f8b537633216d816d` (v0.23.0). This publisher accepts manifest schemas 1 through 4, including `exclude` from `.tesslignore`. Only a repository-root package whose caller pins the fleet publisher at `af116ebf18a7c46a672bf176064908736bc8ac28` is translated. The caller must also have a block-style job and `with` map, push-to-branch triggers with optional plain `workflow_dispatch`, and `contents: write` plus `id-token: write` permissions. Its literal inputs are limited to `stamp-changelog`, the default `publish-mode: auto-bump`, a committed `pre-publish-script`, `python-version` and `skill-review-credit-outage`. Translation changes only the `uses` pin, the forwarded secrets and the dropped inputs, and it adds `acr-version`. Triggers, permissions and sibling jobs keep their bytes. The decoded result must match exactly, or the converter refuses.

`publish-from-branch.yml` runs `scripts/publish-from-branch.py` from the pinned ACR commit. The script refuses tag refs and superseded runs.

Run only a trusted pre-publish script. The publisher removes `GH_TOKEN` and `GITHUB_TOKEN` from its environment, but `actions/checkout` persists Git credentials for the release push. The pre-publish script can use those credentials to push with `contents: write`. The publisher stops if the script leaves tracked or unignored changes.

The publisher bumps from the highest `vX.Y.Z` tag and stamps the CHANGELOG, as the fleet does. It commits the bump as `github-actions[bot]` with the run commit as parent and pushes without force. Finally it tags that exact commit and runs `acr publish`. On the first release the version is the manifest version, which `--package-version` sets. The fleet commits each published version back to the manifest, so the converter treats the manifest version and every root `CHANGELOG.md` `## X.Y.Z` heading as released by Tessl. It refuses before any write unless `--package-version` is higher than all of them, as the fleet's auto-bump would be. For frequent-flyer-advocate at 0.9.40, pass `--package-version 0.9.41`. Pick a version above the latest one Tessl published, which the converter cannot query. Tessl plugin lint and skill review are not carried over; `acr validate` runs before every release.

### Obsolete publisher placeholders

For a repository-root producer, fresh clean conversion can remove one exact `TESSL_TOKEN=` or `TESSL_TOKEN=REPLACE_ME` line from the root `.env.example`. The same plan must replace a tracked publisher's explicit token binding. A caller using `secrets: inherit` alone does not qualify. The example must be a tracked, non-executable UTF-8 file outside the published inventory. Only the assignment and its own line ending are removed. Preview and apply omit example values from their reports.

The converter checks surviving tracked files and newly planned output. Automatic retirement is limited to the generated tag publisher or a translated fleet caller with a single publisher job, no script input, and no other workflow logic. It admits the generated ACR manifest without hooks or scripts, the root `.gitignore`, plain Markdown prose (optionally with unconditional rule frontmatter), and simple literal assignments in the rest of the example. Arbitrary scripts, templates, other configurations, retained jobs, and unsupported forms are indeterminate even when no literal token name is found. This is not a general analysis of runtime behavior or of undeclared consumers outside the tracked and planned files.

Independently of that removal proof, fresh conversion checks surviving workflow YAML for references that may select the legacy token, including computed lookups, bare `if` expressions, and inherited secrets on reusable workflow calls. An unresolved workflow dependency refuses conversion even without a placeholder. The check uses admitted workflow bytes after publisher translation and does not follow reusable workflows.

If removal cannot be proven, conversion leaves the checkout-only example byte-for-byte unchanged and reports the reason without example values. A bare mention does not prove either use or safe removal. Excluded paths, such as `.claude/skills/.gitignore` or a local `.env` file, are not opened for this proof. Retention does not waive existing source, publisher, or distribution checks.

A token mention inside an exact, validated reviewed changelog archive does not by itself block retention. The archive must still be visible in the planned checkout-only changelog, and it does not count as proof for removal. References outside those reviewed wrappers are still checked.

Removal requires the selected worktree's index to match admitted checkout bytes and remain stable through apply. An unavailable index or a `GIT_INDEX_FILE` or `GIT_COMMON_DIR` override prevents removal. Receipt replay runs neither fresh check.

### Transactions and repeat application

Planning reads source manifests, maps artifacts and validates complete metadata and file inventory through the same opened root. Custom symlinks anywhere in the selected path refuse, including outside Git; ordinary macOS `/var`, `/tmp` and `/etc` anchors are recognized. This protects coherent planning and retains source revalidation, without promising safety against a hostile host.

Apply checks the conversion input inventory's exact digests and modes again before writes and checks each edited file at its write boundary. An exclusive `.acr-producer-transaction` directory holds synced before-images and staged output. Creation is exclusive; detected races refuse. If a conversion fails before commit, rollback restores the original files and modes. Rollback failures explicitly name the affected paths and retain backups. An interrupted transaction blocks a new conversion until its backups have been inspected and recovery completed; the command never silently discards an interrupted claim.

An accepted schema-2 or schema-3 upgrade changes only the receipt. Apply checks the converted output and the original receipt's regular-file status, bytes and full mode before claiming the transaction and again after staging. It writes, sets the mode, syncs and closes the complete schema-4 receipt before moving the live path into `.acr-producer-transaction/original-000000`. Apply verifies the moved object's identity, bytes, mode and required ownership before installing the staged receipt. If verification or installation fails, Apply attempts to restore the moved object without replacing anything at the live path. An occupied destination is left untouched. A directory requires an atomic no-replace rename, which is available on supported macOS and Linux filesystems. If restoration cannot be done safely, Apply reports incomplete rollback and retains the object for recovery. Apply refuses without replacing the receipt if staging cannot preserve its full mode (including sticky, setuid and setgid), its owner, or its group when setgid is set or the group and other permissions differ.

The successful exclusive link of the staged schema-4 receipt to the live path commits the upgrade. The preceding rename only moves the original out of the way. An Apply error before installation reports `current: false` and `wrote: false` with no receipt change or upgrade note. An error after installation still exits with status 1. JSON retains the committed result, including `current: true`, `wrote: true`, the receipt change and the upgrade note. Text reports both the failure and the completed upgrade.

If an interruption or rollback leaves `.acr-producer-transaction`, stop other writers before recovery. Inspect the live `.acr-producer-migration.json` and look for `original-000000` in the claim directory. The live path can be absent if the process stopped between the move and installation. If it is absent, restore the retained object to the live path without overwriting anything. Do not promote the staged `receipt.json` as a substitute. If both the live and retained paths exist, leave the live object in place and preserve both until you can determine which belongs there. Verify the recovered live path and converted output before clearing the claim and retrying. If you cannot identify or restore the correct object, keep the claim for recovery. This uses the existing synced-file contract and does not establish durability across power loss.

The input inventory covers the selected authored tree (excluding consumer configuration), `.github` delivery files, root output paths, competing producer markers and license/notice files at the package or its ancestors. Outside the selected tree, producer discovery reads accessible directory entries without opening unrelated files. Unreadable unrelated directories are outside this discovery scope. Other repository documents, secrets and installed consumer state are neither read into the plan nor fingerprinted. Changes to unrelated files do not invalidate a plan or rerun. In clean conversion, known consumer surfaces such as `.github/mcp.json`, `.gemini/settings.json`, `.vscode/settings.json` and `.openhands/config.toml` are excluded before file reads, fingerprinting or planning, at the checkout root, whether the authored package is at that root or nested. They remain opaque even when they contain Tessl settings or are symlinks. Adding, removing or editing only those settings cannot invalidate Apply or an inert rerun. Similarly named support files elsewhere in an authored skill remain producer input.

A fresh conversion writes a schema-4 `.acr-producer-migration.json` receipt with mode `0600`. The receipt is excluded from publication. Commit it with the converted checkout. Schemas 3 and 4 record source identity/version, normalized conversion options, relevant file digests and executable status, artifacts and distribution inventory. Only schema 4 can record a reviewed-input digest. `internal/producerconvert` is the sole reader and writer.

Matching schema-4 reruns preserve receipt bytes and mode, report `current: true` and `wrote: false`, and have no changes or upgrade note. Both preview and apply say `Already current`. Empty directories and non-executable permission differences are excluded from receipt comparison, so a normal Git commit and clone supports an inert rerun after the source manifests are gone, even if the receipt is checked out at `0644`. Relevant file additions or removals, changed bytes or executable status, changed options, malformed receipts and unknown receipt versions refuse.

A directory excluded from fresh conversion, such as `.grok`, `.env.samples` or `.VSCODE`, can still be selected if the historical converter included that exact path spelling. Use the original directory and conversion options. The receipt must show that conversion retired producer metadata at that location, and its recorded output must still match. A reappearing producer manifest blocks the rerun without being opened. Preview writes nothing, apply updates only the receipt if needed, and a matching rerun makes no changes. Verification skips other unrecorded files in excluded directories. Fresh conversion refuses to include files under excluded directories in the distribution inventory.

A receipt must be one JSON object with an integer `schemaVersion`, exact field names and no duplicate members, even when repeated values agree. A schema-4 receipt with no reviewed-input binding omits `conversionInputSha256` rather than setting it to `null` or an empty string. Invalid receipts refuse without writes. Restore the original receipt or source checkout before retrying.

After validating a matching schema-3 receipt or a deterministic schema-2 receipt, the first successful apply upgrades it directly to schema 4. Schema 2 qualifies when `options.agent` is empty, `options.acceptAgentWidening` is false, and `agentRuns` and `policyChanges` are absent, empty or null. The upgrade drops those legacy fields and preserves the original normalized options, source and output fingerprints, identities and versions, artifacts, distribution inventory and receipt mode. Both legacy versions are unbound and remain unbound after upgrade. Omit `--conversion-input` when rerunning with an unbound receipt.

Fresh conversion snapshots exclude local environment files such as `.env` and `.env.local`, but not `.env.example`. An older receipt may already fingerprint files that fresh snapshots exclude. Upgrade and subsequent unbound replay verify only those recorded legacy paths in addition to the normal output inventory. They preserve the historical fingerprints without recording file contents or fingerprinting other excluded paths.

Apply returns `current: true`, `wrote: true`, one receipt `modify` change, and a note such as `Upgraded .acr-producer-migration.json from schema 2 to 4.` A dry run proposes the same change with `current: true`, `wrote: false`, `dryRun: true`, and a `Would upgrade` note. It writes no receipt or temporary files and creates no transaction claim. Text output begins with `Updated receipt for` on apply and `Would update receipt for` on preview.

Receipts recording an agent selection, accepted agent widening, an agent run or a policy change came from the removed agent path and require restarting from the original source checkout. To perform a different conversion, also begin from the original source checkout. Preview and unsupported input create no receipt or temporary files.

### Reviewed conversion input

Use `--conversion-input PATH` when the correct replacement depends on the
package's intent, such as whether a legacy environment variable is retired or
what an installed-path assertion should check. Keep the JSON file outside the
source checkout. Relative paths to the JSON file resolve against `--project`.

```json
{
  "edits": [
    {
      "path": "README.md",
      "sha256": "<64 lowercase hex characters from shasum -a 256 README.md>",
      "replace": [
        {
          "before": "tessl install example/orbit",
          "after": "acr install github:example/orbit"
        }
      ]
    }
  ]
}
```

Use repository-relative paths within the selected authored package and the
SHA-256 of each original file. Each `before` must be nonempty and occur once
in the original file. Replacements may not overlap. An empty `after` removes
only the matched text. The input cannot edit root Git exclusion controls, workflows, consumer state
(including `.grok`), producer manifests, Markdown frontmatter, licenses,
notices, or local `.env` and `.env.*` files. `.env.example` is allowed. The
input cannot add or delete files. ACR does not execute the input or the
producer's code.

Review the input alongside the dry-run report, then use the same input bytes
for apply and idempotent reruns. For files edited by reviewed input, both
reports list the file and operation but omit the before, after, and diff
content. JSON marks these changes with `redacted: true`. Refusals identify
each blocked file and its next action. Source lines refer to the original
checkout even if a replacement added or removed lines. For operations created
by a replacement, the report names the affected `edits[i].replace[j].after`
fields instead (the JSON `inputFields` list). When the same finding cannot be
traced uniquely, the report names both the possible source lines and the
reviewed fields. A decoded rule condition points to its non-editable
frontmatter field, even when the same rule also has
editable body blockers. Input diagnostics do not print edit text. A fresh
schema-4 receipt records only the SHA-256 of the exact input bytes as
`conversionInputSha256`, not the path or contents. Replay with the same file
bytes at any valid external path. Missing input or even a whitespace-only
change to those bytes refuses without writes. If the original conversion
used no input, omit `--conversion-input` when replaying. An unbound receipt
cannot acquire a binding on replay.
ACR runs its ordinary checks on replacements, so unresolved operations still
block writes. Whether a reviewed change is behaviorally correct remains a
decision for the package owner.

#### Archive an obsolete CHANGELOG record

ACR can archive an identifiable historical record without `--conversion-input`.
This applies only to a regular, non-executable `CHANGELOG.md` at the selected
package root outside the published inventory. The record must be a one-line
top-level paragraph or simple unordered list item within a top-level stamped
release at or below the source manifest version. Supported forms are
`` Used `<reference>` in that release. `` and
`` An old release used `<reference>`. `` The reference must be a simple literal
Tessl command or an unresolved mount owned by the legacy package, and the
ordinary checks must have flagged it. Automatic archiving requires the release
body to consist only of records in these forms and blank lines. Simple path
records that the ordinary checks leave alone can share the section. Other
content in the same section, including prose that sounds retrospective, makes
its relationship to the record indeterminate. Use the usual reviewed workflow
for those records. Text in another top-level H1 or H2 section does not affect
eligibility.

The automatic archive has a visible historical label and a `~~~text` fence.
To recover the exact record from an unmodified archive, remove the fixed wrapper
and exactly one separator line ending immediately before its closing fence.
That separator uses the release heading's line ending. The payload retains its
original line ending, if any. Preview and apply report the original location
but omit the changelog's before, after and diff content. Replay verifies the
archive against the receipt without changing or executing it.

Update or remove guidance that readers should still follow. For other obsolete
records, use a digest-bound replacement to select complete original lines
within one stamped release. Do not include the release heading or cross a
top-level level-one or level-two heading, including an indented or underlined
Unreleased heading. Reviewed edits take precedence and cannot create automatic
archive eligibility. A validated reviewed archive can share a release section
with records that were already eligible and still meet the surrounding
context requirement after the edit.

For example, one entry in `replace` could be:

```json
{
  "before": "In the old release, we tested `tessl update` twice.\n",
  "after": "\nHistorical Tessl record — not current instructions\n\n```text\nIn the old release, we tested `tessl update` twice.\n```\n\n"
}
```

Keep the excerpt byte-for-byte inside the fence. Use LF or CRLF for the wrapper.
If the final original line has no line ending, add one before the closing fence.
The excerpt cannot close the fence. If the original changelog has a standalone
carriage return, ACR reports its source line and requires an ordinary reviewed
replacement instead of an archive. If a reviewed replacement introduces one,
ACR reports its `after` field so you can use LF or CRLF and retry. A label
already in the source grants no exemption. ACR checks the rest of the changelog
and reports the archived source lines without including their text.

### Custom-code limitation

This initial deterministic implementation does **not** complete issue #117's untouched-Good-OSS-Citizen acceptance. Custom operations that read/write Tessl configuration, declare or resolve dependencies, build installed paths dynamically, or change Tessl-backed review policy return `unsupported_semantic_conversion` with actionable paths before writes. The converter detects literal Tessl operations; it cannot infer arbitrary program behavior or port obfuscated/dynamically synthesized code. Historical Tessl mentions and research URLs are not by themselves executable dependencies.

Explicit `.tessl-plugin` directory components in runtime/support files, templates, tests, executable files and hook arguments require manual migration even when `plugin.json` is joined separately or paths use Windows separators. Markdown instructions receive the same check on the code a reader copies and runs: fenced code blocks, indented code blocks and inline code spans holding a command with arguments. In visible inline code, including ordinary link labels, the converter reads LF and CRLF line endings as spaces and follows literal quoted fragments and escapes in command names and arguments. Image descriptions retain their literal checks. In a shell fence the converter reads the body after Markdown removes fence and list indentation. Only an explicitly closed fence can establish an inert shell use. Diagnostics point to the original physical line. Surrounding prose, link destinations, single-name spans such as `.tessl-plugin` and recognized legal notices retain their existing literal-operation checks; a historical directory mention alone does not widen that scope. Block quotes and raw HTML are excluded from this directory-component check, but recognized literal Tessl operations there still refuse. These dependencies refuse before writes and need manual migration.

GOC's original install-gate reads its installed plugin version, writes dependency state while preserving pins, installs templates and coordinates rollback. Its preflight/commit helpers and review workflows also depend on Tessl state and policy. Substituting path strings cannot preserve those semantics. Manual migration needs a replacement review policy and positive end-to-end tests. A GOC refusal proves this boundary, not successful GOC migration.

`cmd/acr/producer_clean_test.go` runs clean migration through the shipped binary on an independent nested package, then uses the existing HTTP subprocess journey to publish its actual assets, install, realize and check all three adapters, and directly execute the materialized cross-skill helper with Tessl absent.

## Inputs and output

This section and the mapping, path-preservation and republication sections below describe default dual-distribution conversion.

The converter reads `tile.json` and `.tessl-plugin/plugin.json`. It writes exactly one file, `agent-plugin.yaml`. `--dry-run` writes nothing.

When both Tessl manifests are present, `plugin.json` is authoritative. A scalar field only one manifest declares is used; a scalar both declare differently is `ambiguous_manifest`. A `rules` or `skills` set declared on only one side is also `ambiguous_manifest`, and directory forms are expanded before comparison. `tile.json` cannot declare hooks, so silence on hooks is not disagreement. See the [manifest reader contracts](testing.md#tessl-manifest-reader-contracts) for how conversion differs from consumer inventory.

The converted document is a v1 `agent-plugin.yaml` as validated by `internal/manifest`, v3 when a hook carries `tool: shell`, or v4 when it carries `exclude`. Artifact IDs come from the tile.json key when tile.json declares that path; otherwise they are the path basename. Two hooks that share a basename at different events both become `<basename>-<event>`. Any other ID collision is `duplicate_artifact_id` from self-validation.

`source.repository` must equal `https://github.com/<name>`. An omitted Tessl `repository` is filled from `--repository`. The converter never synthesizes the URL from `name`.

Both modes resolve that destination before mapping `private: true`, then read its visibility with `GET /repos/{owner}/{repo}` through the same GitHub client and credential discovery used for install and publish. In `--acr-only` mode the destination is the explicit `--repository`. Otherwise it is the declared repository, or `--repository` when the declaration is omitted. A response that explicitly reports `private: true` with visibility `private` or `internal` maps `private: true` as a no-op: the repository's visibility already enforces it, the Tessl field is left unchanged, and `agent-plugin.yaml` gains no private field. A public repository, a 404, a missing credential, or any other response that is not explicitly private or internal is `unmapped_field` and writes nothing. The public refusal names the public repository. The unverified refusal quotes the repository and gives one fixed remedy for the failure: no credential found (`GH_TOKEN`, `GITHUB_TOKEN`, `gh auth login`, or Git HTTPS credentials), a credential GitHub rejected, a rate limit, a repository the credential cannot read, incomplete or contradictory metadata, GitHub unreachable, or a repository that is not a valid lowercase GitHub owner/repository. It never shows GitHub's response body or the credential. ACR does not guess.

## Mapping

| Tessl | agent-plugin.yaml | Notes |
| --- | --- | --- |
| `name`, `version` | `name`, `version` | Verbatim |
| `description` / tile `summary` | `description` | Verbatim |
| `repository` | `source.repository` | Must match `https://github.com/<name>` |
| `name` | `source.tesslIdentity` | Recorded so the package's own `.tessl/plugins/<identity>/...` references keep resolving |
| `homepage`, `license`, `author` | — | Lossy provenance; conversion still writes |
| `private: false` | — | No-op, not reported |
| `private: true` | — | No-op when the destination repository is verified private or internal; unmapped and blocking when it is public or its visibility cannot be read |
| `rules` / `skills` | `artifacts.rules` / `artifacts.skills` | Paths preserved; directory form expands; tile `SKILL.md` paths become skill directories |
| — | `artifacts.scripts` | Always empty; Tessl siblings stay inside the skill |
| `hooks` / `nativeHooks` | `artifacts.hooks` | Event de-spelled onto the v1 vocabulary; `${TESSL_PLUGIN_DIR}/` stripped |
| `hooks[].matcher` | `artifacts.hooks[].tool` | `Bash` on `PreToolUse` becomes `tool: shell`; any other matcher is unmapped and blocking |
| `.tesslignore` / `.tileignore` | `exclude` | Entries that remove a file from a declared skill, in file order; the rest are reported verbatim only |
| unknown keys | — | `unknown_field`, blocking |

Tessl left `.tesslignore` and `.tileignore` matches out of the package, and Git selection already leaves out files outside declared artifacts. Conversion therefore carries over only the entries that remove a file from a declared skill, so tests and caches kept beside a skill stay out of the ACR package too. The written manifest's `exclude` list shows which `.tesslignore` or `.tileignore` entries were carried. See [Excluded files](package-manifest.md#excluded-files) for pattern semantics. A clean conversion of a nested package prefixes anchored entries with the package path. `exclude` has no negation. As in Git, the last entry matching a path decides it, and a file below an ignored directory stays out. An entry is carried only if no negation re-includes a file it matches, so an entry a negation fully cancels is dropped. Conversion refuses with `unmapped_field` when a skill file Tessl ignored would otherwise ship, or when a carried entry also matches the manifest or a declared rule, script or hook. A declared `SKILL.md` always ships, so an entry that matches it is never carried. Replace the negation, or narrow the entry, so it matches only the files to leave out, and rerun. An entry with leading spaces is refused with `invalid_exclude`.

Rule activation is read from the source file frontmatter, not from the Tessl manifest. `alwaysApply: true` becomes `always`. `alwaysApply: false` plus an em-dash-separated glob half of `applyTo:` / `globs:` / `paths:` becomes `paths`. Missing frontmatter, a missing em dash, or `false` with no globs is `invalid_rule_activation`.

## Republishing a package whose references stopped resolving

A package whose files address their own helpers through `.tessl/plugins/<workspace>/<package>/...` needs `source.tesslIdentity` for those references to resolve once ACR owns the tree. Conversion records it from the Tessl name it converted. A package published before the field existed carries none, and its legacy references are preserved unrewritten rather than pointed at a tree ACR cannot prove it owns.

The following manual identity/version steps apply only to default dual-distribution conversion. Clean mode supplies both in the command above. Restoring one means publishing a new version. Two identities are involved and only one of them is derivable: `source.repository` must equal `https://github.com/` + `name`, so conversion cannot be handed the publication repository — `acr migrate tessl-plugin --repository https://github.com/<new-owner>/<new-repo>` against a plugin still named `<workspace>/<package>` exits 1 with `invalid_source`. Conversion runs under the original identity, and the producer authors the publication identity afterwards, in the manifest it has not published yet.

1. Save a backup of the existing `agent-plugin.yaml` outside the package. Keep the authored manifest in place while reviewing the conversion.
2. Preview under the **original** Tessl identity, with `.tessl-plugin/plugin.json` still naming it:

   ```shell
   acr migrate tessl-plugin --repository https://github.com/<workspace>/<package> --dry-run
   ```

3. Review the preview and merge the changes you want into your manifest. Confirm it carries `source.tesslIdentity: <workspace>/<package>`.
4. Only when the package is published from a repository whose name differs from the Tessl identity: edit exactly two fields of the written `agent-plugin.yaml`. Set `name` to the publication package identity and `source.repository` to `https://github.com/<that identity>`. Leave `source.tesslIdentity` alone — it records the identity the package's own files address, and it is independent of where the package is hosted. A package published from a repository of the same name skips this step and only this step.
5. Set `version` to the new release version. Conversion rewrites `version` from the Tessl manifest, so a republication always regenerates the version already published; leaving it puts the previous tag back in the manifest, and `git tag` then fails with `tag 'v<version>' already exists`. Every republication reaches this step.
6. Commit, tag and `acr publish`.

`TestRenamedProducerPublishRoundtrip` in `cmd/acr/producer_rename_test.go` runs both branches through the production commands against a local fake remote. The renamed publication subtest covers the `invalid_source` refusal in step 2. The same-name republication subtest publishes an old version first, then republishes over it. It verifies that the earlier tag and release survive, the new version installs, and the commands in the realized skills and rules execute.

The converter still emits `schemaVersion: 1` unless a hook needs v3 or an ignore entry needs v4. Consumers on an ACR release older than `source.tesslIdentity` reject that field as unknown. Ship the CLI release before the package.

## Path preservation

The package has one writer: `os.OpenRoot`, a `Root.OpenFile` of package-local `.agent-plugin.yaml.tmp` with `O_WRONLY|O_CREATE|O_EXCL`, then `Root.Rename` onto `agent-plugin.yaml` after a successful sync and close. A leftover temp from a crashed run is removed before the next write. Artifact source files are never created, truncated, renamed, chmodded, or removed.

Emitted paths match the Tessl paths except two reversible normalizations: a trailing `/SKILL.md` is stripped because a v1 skill is a directory, and a `${TESSL_PLUGIN_DIR}/` prefix is stripped because a v1 path is package-relative. A backslash or absolute rule or skill path is `invalid_path`; a hook command outside the closed `${TESSL_PLUGIN_DIR}/` grammar is `unmapped_field`.

## Idempotency and dual manifests

A second run that would write the same bytes exits 0 with `wrote: false`. On `manifest_conflict`, the converter writes nothing and keeps the existing manifest. The refusal lists only the lines that differ (`-` yours, `+` the conversion) and prints a command that moves your file to a free `agent-plugin.yaml.bak` name and reruns the conversion; `--dry-run` shows the same lines.

`plugin.json`, `tile.json`, `tessl-package.json`, `README.md`, and ignore files stay on disk. The published inventory includes `agent-plugin.yaml`, its declared artifacts, and matching regular root license files, so those Tessl files are not published unless they are inside a declared artifact. `manifest.Load` reads only `agent-plugin.yaml`. To retire supported Tessl producer metadata, use the explicit `--acr-only` mode described above. Default conversion never performs that cleanup.

## Report and exit codes

Both modes use exit `0` for a complete/current result, `1` for refusal and `2` for usage. `--package-version` and `--conversion-input` require clean mode, and `--acr-only` requires explicit `--repository`. Clean reports expose `changes`, `blockers`, `publishedFiles`, old/new identity and receipt path.

For default conversion, `--json` success writes one envelope to stdout. Failures write one error envelope to stderr; when conversion identifies unmapped input, its partial report is included as `result` with the populated `unmapped` entries. Text failures print the same unmapped entries after the diagnostic. Exit `0` means written or already current, `1` is a named refusal, and `2` is usage. Conversion never uses exit `3` or `4`.

Blocking refusals (`unmapped`, no write): `private: true` when the destination repository is public or its visibility cannot be read, a `matcher` other than `Bash` on `PreToolUse`, an event outside v1, a command outside the closed hook grammar, diverging `nativeHooks` bodies, `unknown_field`, and `agent_widening`.

Lossy (exit 0, written): `author`, `license`, `homepage`, rule `description:`, the `applyTo:` glob and prose halves, and a tile key that differs from its basename.

Ignore-file lines and `tessl-package.json` are informational. The report's `publishedFiles` equals the distribution inventory returned by `manifest.LoadListed(root, nil)`. A published path carrying `__pycache__`, `node_modules`, `.git`, `.DS_Store`, or a `.pyc`/`.pyo` file is `unpublishable_content`.

`nativeHooks` that omit any ACR adapter are `agent_widening`, because a converted hook would fire on agents Tessl never configured. Reconcile the entry manually into consensus `hooks` before conversion.

The converter runs `manifest.Validate` on its output before writing and surfaces #4 codes such as `invalid_source`, `required`, `no_artifacts`, `invalid_rule_activation`, `invalid_path`, and `duplicate_artifact_id` verbatim.

## Manual migration

Migration does not run AI agents or model CLIs. For readable sources that pass ordinary parsing and validation, clean conversion reports every file identified by its deterministic checks as needing manual migration before any write. The text refusal and JSON `blockers` array list repository-relative paths in sorted order, with the first manual-migration reason for each file. Completeness applies to files; the report does not enumerate every unsupported reference, workflow check, hook argument or policy finding within a file. A hook group containing independently incompatible hook files must not hide those files.

Ordinary syntax, path, I/O, distribution-inventory, manifest-validation and receipt errors retain their existing error codes and fail-fast behavior. They are not converted into manual-migration findings. The checks detect the literal operations described above; they do not infer arbitrary program behavior.

Keep the original checkout. For a reviewed substitution in an authored file,
use [conversion input](#reviewed-conversion-input) to preview and apply it in
the same transaction. If a blocker is outside that contract, resolve it in a
separate migration that preserves dependency behavior, metadata reads and
review policy. Review and test the result before rerunning conversion.

### Breaking upgrade

Remove `--agent` and `--accept-agent-widening` from producer migration scripts. Those options are no longer supported. A native hook limited to fewer than all ACR adapters refuses; reconcile its intended activation manually. The `--agent NAME` selections on `init`, `install`, `realize`, and `check` still select file-writing realization adapters.

Fresh clean conversions and [accepted legacy receipt upgrades](#transactions-and-repeat-application) write schema 4, even without reviewed input. After a rewrite, use a schema-4-capable binary. Older ACR binaries that support only schema 3 or earlier cannot replay it. Keep the receipt with the converted checkout. A schema-2 receipt recording an agent selection, accepted agent widening, an agent run or a policy change came from the removed agent path. Restart from the original source checkout and migrate the remaining files manually. Do not remove the receipt from an already converted tree and retry without its source manifests.

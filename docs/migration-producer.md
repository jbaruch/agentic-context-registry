# Producer conversion from Tessl plugin manifests

`acr migrate tessl-plugin [PATH]` offers two producer modes. The default adds `agent-plugin.yaml` for dual distribution and preserves source files. `--acr-only` plans and applies a supported clean conversion, including target identity and retirement of selected Tessl producer metadata. PATH is the plugin package root and defaults to `.`.

```text non-executable
acr migrate tessl-plugin [PATH] [--dry-run] [--json] [--repository URL] [--acr-only [--package-version SEMVER] [--conversion-input PATH]]
```

Consumer inventory (`acr migrate tessl`) is a separate command. This page covers only producer conversion.

For the default mode, follow the [dual-publishing contract](publishing.md#dual-publishing). Clean mode uses the explicit tag sequence below.

## Clean ACR-only conversion

Choose the target repository in the command. A clone URL ending in `.git` is normalized to the repository URL. Its `OWNER/REPO` becomes the ACR package identity even when the original Tessl name differs. The source version is preserved unless `--package-version` overrides it. Neither identity nor version needs a post-conversion manifest edit.

```text non-executable
acr migrate tessl-plugin plugins/example --acr-only --repository https://github.com/OWNER/REPO --package-version 1.2.3 --dry-run --json
acr migrate tessl-plugin plugins/example --acr-only --repository https://github.com/OWNER/REPO --package-version 1.2.3 --json
```

Review the dry-run's before/after file contents, diffs, removals, permission bits, identity and version, and `publishedFiles`. For files changed by [reviewed conversion input](#reviewed-conversion-input), the report omits file contents. Apply the same command without `--dry-run`. Commit the resulting repository, create and push `v1.2.3`, and run `acr publish` at the repository root, or use the translated tag workflow. The command executes no package scripts, agents, model services or publishing operations.

The enclosing Git checkout is the output boundary; outside Git, the selected directory is the boundary. The converter writes root `agent-plugin.yaml` and retains nested package files with prefixed artifact paths. Multiple authored packages, competing ACR manifests, symlinks in selected producer/workflow paths and path escapes refuse. Unrelated repository symlinks are preserved without traversal. The shared Tessl parser still validates artifact IDs, hooks, activation and manifest disagreements.

Clean conversion supports these deterministic changes:

- Rewrite complete references to files in declared skill trees into repository-relative paths, including owned `.tessl/plugins/<source-identity>/...` references and cross-skill links. An exact canonical skill root with a trailing slash is also supported. Missing files, partial legacy mounts, other directory-only references, dynamic suffixes, opaque structured contexts and other unsupported owned paths refuse. Standalone rule and hook paths have no native path contract. Literal links to declared rule files in the non-shipped package README can remain as checkout links. Hook paths use the shared closed parser; owned runtime paths in hook arguments still refuse. Foreign references and attribution stay unchanged.
- Keep the root `.gitignore` as ignore data. Scan stamped CHANGELOG sections through the source version literally, including prose, quotes and code. Leave their bytes alone unless reviewed input changes them. Exact paths that still resolve in the checkout can stay. Refuse unresolved legacy references unless reviewed input replaces them or explicitly [archives obsolete records](#archive-an-obsolete-changelog-record). Scan unreleased sections normally. Preserve existing checkout paths in the root `pyrightconfig.json` JSON `include` array without treating them as native mounts. Preserve a declared rule's activation globs in the manifest and its natural-language condition in the rule body, where native adapters can read it after removing the original frontmatter. Check the generated condition separately from the authored body.
- Retire only the selected `.tessl-plugin/plugin.json`, `tile.json`, `.tesslignore` and `.tileignore` files when present. Empty directories stay. Retired ignore entries are listed in notes with literal, directory and simple-glob matches against the publication inventory; other ignore syntax needs review against the complete `publishedFiles` list. Original name, repository, homepage, author and license metadata becomes comments in the distributed manifest. Root agent instructions, consumer `tessl.json`, install state, foreign installed content and unrelated files stay untouched.
- Preserve source permission bits, including executable status. A planned fresh regular file with mode `000` refuses as `unsupported_file_mode` before a successful plan or any writes: ACR cannot preserve verification access on the new inode. The original source stays intact. Unchanged readable `000` files in deterministic conversion and intentional deletion of readable `000` metadata remain supported. Ordinary read-only files and traversable read-only directories remain supported. Publication normalizes permissions through Git to executable `0755` and ordinary `0644`; installation and native materialization preserve those statuses. No consumer `chmod` or interpreter-prefix repair is required.
- Preserve license and notice bytes. Regular root files with one of the [twelve exact, case-sensitive names](package-manifest.md#published-files) ship automatically. Rename other spellings to a supported name or carry them inside a declared artifact. Conversion protects exact, dot-suffixed and hyphen-suffixed `LICENSE`, `LICENCE`, `COPYING`, `UNLICENSE`, `NOTICE`, `COPYRIGHT` and `AUTHORS` names (case insensitive) at every depth, including the repository and selected-package roots. A protected notice outside the published inventory still blocks clean conversion with its path.

### Recognized publication workflow

The supported form has `on.push.branches: [main]`, optional name and contents/pull-requests write permissions, and one Tessl job on `ubuntu-latest` containing only `actions/checkout@v4` with no options followed by `tesslio/patch-version-publish@v1`. Publisher inputs are `token: ${{ secrets.TESSL_TOKEN }}` and a literal `path` equal to the selected package (`.` may be omitted). Optional step/job names are accepted. YAML aliases, merges, duplicate keys, additional steps, other publisher inputs and custom workflow logic refuse.

The converter creates `.github/workflows/acr-publish.yml`, triggered by `v*` tags, calling the ACR reusable workflow at commit `d3bc96b33b42293aecd1702c04aa94513a3dab1b` with explicit `path: .` and `acr-version: v0.1.6`. Renew these pins after stable ACR releases with workflow contract verification. This deliberately changes automatic patch publication on main into explicit version tags. The old publication job is removed; independent test jobs retain their exact bytes and original trigger. A workflow containing only that publisher is retired. Dependent jobs, unknown Tessl logic, conflicting output, review gates and skill-review thresholds have no automatic translation. The converter picks a translator only from decoded `uses` values, so comments and strings that name a publisher do not affect the choice. If one workflow uses both publishers, or more than one of either, the converter refuses it. A flow-style jobs map refuses when removing the publisher job would change any other job.

### Fleet publisher callers

A job calling `jbaruch/coding-policy/.github/workflows/publish-plugin.yml` is translated in place to `jbaruch/agentic-context-registry/.github/workflows/publish-from-branch.yml`, with the workflow and its `acr-version` both pinned to ACR commit `a20ca68f30357d98a532024306889df8830ff8cf`. Only a repository-root package whose caller pins the fleet publisher at `af116ebf18a7c46a672bf176064908736bc8ac28` is translated. The caller must also have a block-style job and `with` map, push-to-branch triggers with optional plain `workflow_dispatch`, and `contents: write` plus `id-token: write` permissions. Its literal inputs are limited to `stamp-changelog`, the default `publish-mode: auto-bump`, a committed `pre-publish-script`, `python-version` and `skill-review-credit-outage`. Translation changes only the `uses` pin, the forwarded secrets and the dropped inputs, and it adds `acr-version`. Triggers, permissions and sibling jobs keep their bytes. The decoded result must match exactly, or the converter refuses.

`publish-from-branch.yml` runs `scripts/publish-from-branch.py` from the pinned ACR commit. The script refuses tag refs and superseded runs. It runs the pre-publish script without a token and refuses any tracked or unignored change it makes. It then bumps from the highest `vX.Y.Z` tag and stamps the CHANGELOG, as the fleet does. It commits the bump as `github-actions[bot]` with the run commit as parent and pushes without force. Finally it tags that exact commit and runs `acr publish`. On the first release the version is the manifest version, which `--package-version` sets. The fleet commits each published version back to the manifest, so the converter treats the manifest version and every root `CHANGELOG.md` `## X.Y.Z` heading as released by Tessl. It refuses before any write unless `--package-version` is higher than all of them, as the fleet's auto-bump would be. For frequent-flyer-advocate at 0.9.40, pass `--package-version 0.9.41`. Pick a version above the latest one Tessl published, which the converter cannot query. Tessl plugin lint and skill review are not carried over; `acr validate` runs before every release.

### Transactions and repeat application

Planning reads source manifests, maps artifacts and validates complete metadata and file inventory through the same opened root. Custom symlinks anywhere in the selected path refuse, including outside Git; ordinary macOS `/var`, `/tmp` and `/etc` anchors are recognized. This protects coherent planning and retains source revalidation, without promising safety against a hostile host.

Apply checks the conversion input inventory's exact digests and modes again before writes and checks each edited file at its write boundary. An exclusive `.acr-producer-transaction` directory holds synced before-images and staged output. Creation is exclusive; detected races refuse. A failed apply restores the original files and modes. Rollback failures explicitly name the affected paths and retain backups. An interrupted transaction blocks a new conversion until its backups have been inspected and recovery completed; the command never silently discards an interrupted claim.

An accepted schema-2 receipt upgrade changes only the receipt. Apply stages, syncs and closes the complete schema-3 receipt, revalidates the converted output and the original receipt's regular-file status, bytes and mode, then replaces the receipt with one atomic rename while preserving its mode. A process interruption leaves the complete schema-2 or schema-3 receipt, never a missing or partial receipt. The retained transaction claim still requires inspection and recovery before retrying. This uses the existing synced-file contract; it does not establish durability across power loss.

The input inventory covers the selected authored tree (excluding consumer configuration), `.github` delivery files, root output paths, competing producer markers and license/notice files at the package or its ancestors. Outside the selected tree, producer discovery reads accessible directory entries without opening unrelated files. Unreadable unrelated directories are outside this discovery scope. Other repository documents, secrets and installed consumer state are neither read into the plan nor fingerprinted. Changes to unrelated files do not invalidate a plan or rerun. In clean conversion, known consumer surfaces such as `.github/mcp.json`, `.gemini/settings.json`, `.vscode/settings.json` and `.openhands/config.toml` are excluded before file reads, fingerprinting or planning, at the checkout root, whether the authored package is at that root or nested. They remain opaque even when they contain Tessl settings or are symlinks. Adding, removing or editing only those settings cannot invalidate Apply or an inert rerun. Similarly named support files elsewhere in an authored skill remain producer input.

A fresh conversion writes a schema-4 `.acr-producer-migration.json` receipt with mode `0600`. The receipt is excluded from publication. Commit it with the converted checkout. Schemas 3 and 4 record source identity/version, normalized conversion options, relevant file digests and executable status, artifacts and distribution inventory. Only schema 4 can record a reviewed-input digest. `internal/producerconvert` is the sole reader and writer.

Matching schema-3 and schema-4 reruns preserve receipt bytes and mode, report `current: true` and `wrote: false`, and have no changes or upgrade note. Empty directories and non-executable permission differences are excluded from receipt comparison, so a normal Git commit and clone supports an inert rerun after the source manifests are gone, even if the receipt is checked out at `0644`. Relevant file additions or removals, changed bytes or executable status, changed options, malformed receipts and unknown receipt versions refuse.

A receipt must be one JSON object with an integer `schemaVersion`, exact field names and no duplicate members, even when repeated values agree. A schema-4 receipt with no reviewed-input binding omits `conversionInputSha256` rather than setting it to `null` or an empty string. Invalid receipts refuse without writes. Restore the original receipt or source checkout before retrying.

The reader still upgrades schema-2 deterministic receipts to schema 3 when `options.agent` is empty, `options.acceptAgentWidening` is false, and `agentRuns` and `policyChanges` are absent or empty. The first successful non-dry rerun preserves the original source/output fingerprints, identity, artifacts, distribution inventory and receipt mode. It returns `current: true`, `wrote: true`, one receipt `modify` change, and the note `Upgraded .acr-producer-migration.json from schema 2 to 3.` A dry run proposes the same change with `current: true`, `wrote: false`, `dryRun: true`, and the note `Would upgrade .acr-producer-migration.json from schema 2 to 3.` It writes no receipt or temporary files. Text output begins with `Updated receipt for` or `Would update receipt for`, respectively.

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
only the matched text. The input cannot edit workflows, consumer state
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

Update or remove any guidance that readers should still follow. To keep an
obsolete record verbatim, use the same digest-bound replacement, selecting
complete original lines within one stamped release. Do not include the release
heading or cross a top-level level-one or level-two heading, including an
indented or underlined Unreleased heading.
Only a non-executable `CHANGELOG.md` at the selected package root that is not
part of the published inventory supports this form.

For example, one entry in `replace` could be:

```json
{
  "before": "Used `tessl update` in that release.\n",
  "after": "\nHistorical Tessl record — not current instructions\n\n```text\nUsed `tessl update` in that release.\n```\n\n"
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

Explicit `.tessl-plugin` directory components in runtime/support files, templates, tests, executable files and hook arguments require manual migration even when `plugin.json` is joined separately or paths use Windows separators. Outside stamped CHANGELOG sections, the Markdown-specific directory check covers fenced code blocks, indented code blocks and inline spans holding a command with arguments. It does not project code from block quotes or raw HTML. Those contexts, surrounding prose, links, single-name spans such as `.tessl-plugin` and recognized legal notices still receive the ordinary literal-operation checks. These dependencies refuse before writes and need manual migration.

GOC's original install-gate reads its installed plugin version, writes dependency state while preserving pins, installs templates and coordinates rollback. Its preflight/commit helpers and review workflows also depend on Tessl state and policy. Substituting path strings cannot preserve those semantics. Manual migration needs a replacement review policy and positive end-to-end tests. A GOC refusal proves this boundary, not successful GOC migration.

`cmd/acr/producer_clean_test.go` runs clean migration through the shipped binary on an independent nested package, then uses the existing HTTP subprocess journey to publish its actual assets, install, realize and check all three adapters, and directly execute the materialized cross-skill helper with Tessl absent.

## Inputs and output

This section and the mapping, path-preservation and republication sections below describe default dual-distribution conversion.

The converter reads `tile.json` and `.tessl-plugin/plugin.json`. It writes exactly one file, `agent-plugin.yaml`. `--dry-run` writes nothing.

When both Tessl manifests are present, `plugin.json` is authoritative. A scalar field only one manifest declares is used; a scalar both declare differently is `ambiguous_manifest`. A `rules` or `skills` set declared on only one side is also `ambiguous_manifest`, and directory forms are expanded before comparison. tile.json silence on hooks is not disagreement: tile.json cannot declare hooks.

The converted document is a v1 `agent-plugin.yaml` as validated by `internal/manifest`. Artifact IDs come from the tile.json key when tile.json declares that path; otherwise they are the path basename. Two hooks that share a basename at different events both become `<basename>-<event>`. Any other ID collision is `duplicate_artifact_id` from self-validation.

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
| `hooks[].matcher` | — | Unmapped, blocking |
| `.tesslignore` / `.tileignore` | — | Reported verbatim, never interpreted or copied |
| unknown keys | — | `unknown_field`, blocking |

Rule activation is read from the source file frontmatter, not from the Tessl manifest. `alwaysApply: true` becomes `always`. `alwaysApply: false` plus an em-dash-separated glob half of `applyTo:` / `globs:` / `paths:` becomes `paths`. Missing frontmatter, a missing em dash, or `false` with no globs is `invalid_rule_activation`.

## Republishing a package whose references stopped resolving

A package whose files address their own helpers through `.tessl/plugins/<workspace>/<package>/...` needs `source.tesslIdentity` for those references to resolve once ACR owns the tree. Conversion records it from the Tessl name it converted. A package published before the field existed carries none, and its legacy references are preserved unrewritten rather than pointed at a tree ACR cannot prove it owns.

The following manual identity/version steps apply only to default dual-distribution conversion. Clean mode supplies both in the command above. Restoring one means publishing a new version. Two identities are involved and only one of them is derivable: `source.repository` must equal `https://github.com/` + `name`, so conversion cannot be handed the publication repository — `acr migrate tessl-plugin --repository https://github.com/<new-owner>/<new-repo>` against a plugin still named `<workspace>/<package>` exits 1 with `invalid_source`. Conversion runs under the original identity, and the producer authors the publication identity afterwards, in the manifest it has not published yet.

1. Delete the existing `agent-plugin.yaml`. The converter refuses to overwrite differing bytes with `manifest_conflict`.
2. Convert under the **original** Tessl identity, with `.tessl-plugin/plugin.json` still naming it:

   ```shell
   acr migrate tessl-plugin --repository https://github.com/<workspace>/<package>
   ```

3. Confirm the written manifest carries `source.tesslIdentity: <workspace>/<package>`.
4. Only when the package is published from a repository whose name differs from the Tessl identity: edit exactly two fields of the written `agent-plugin.yaml`. Set `name` to the publication package identity and `source.repository` to `https://github.com/<that identity>`. Leave `source.tesslIdentity` alone — it records the identity the package's own files address, and it is independent of where the package is hosted. A package published from a repository of the same name skips this step and only this step.
5. Set `version` to the new release version. Conversion rewrites `version` from the Tessl manifest, so a republication always regenerates the version already published; leaving it puts the previous tag back in the manifest, and `git tag` then fails with `tag 'v<version>' already exists`. Every republication reaches this step.
6. Commit, tag and `acr publish`.

`cmd/acr/producer_rename_test.go` runs both branches through the production commands against a local fake remote. `TestRenamedProducerPublishRoundtrip` covers the renamed branch, including the `invalid_source` refusal in step 2. `TestSameNameRepublishRoundtrip` publishes an old version first, then republishes over it: the earlier tag and release survive, the new version installs, and the commands the realized skills and rules instruct an agent to run all execute.

Consumers on an ACR release older than `source.tesslIdentity` reject the field, because `manifest.Load` pins `schemaVersion: 1` and refuses unknown keys. Ship the CLI release before the package.

## Path preservation

The package has one writer: `os.OpenRoot`, a `Root.OpenFile` of package-local `.agent-plugin.yaml.tmp` with `O_WRONLY|O_CREATE|O_EXCL`, then `Root.Rename` onto `agent-plugin.yaml` after a successful sync and close. A leftover temp from a crashed run is removed before the next write. Artifact source files are never created, truncated, renamed, chmodded, or removed.

Emitted paths match the Tessl paths except two reversible normalizations: a trailing `/SKILL.md` is stripped because a v1 skill is a directory, and a `${TESSL_PLUGIN_DIR}/` prefix is stripped because a v1 path is package-relative. A backslash or absolute rule or skill path is `invalid_path`; a hook command outside the closed `${TESSL_PLUGIN_DIR}/` grammar is `unmapped_field`.

## Idempotency and dual manifests

A second run that would write the same bytes exits 0 with `wrote: false`. Differing bytes are `manifest_conflict`; the tool never overwrites a hand edit. Delete `agent-plugin.yaml` and re-run to replace it.

`plugin.json`, `tile.json`, `tessl-package.json`, `README.md`, and ignore files stay on disk. The published inventory includes `agent-plugin.yaml`, its declared artifacts, and matching regular root license files, so those Tessl files are not published unless they are inside a declared artifact. `manifest.Load` reads only `agent-plugin.yaml`. To retire supported Tessl producer metadata, use the explicit `--acr-only` mode described above. Default conversion never performs that cleanup.

## Report and exit codes

Both modes use exit `0` for a complete/current result, `1` for refusal and `2` for usage. `--package-version` and `--conversion-input` require clean mode, and `--acr-only` requires explicit `--repository`. Clean reports expose `changes`, `blockers`, `publishedFiles`, old/new identity and receipt path.

For default conversion, `--json` success writes one envelope to stdout. Failures write one error envelope to stderr; when conversion identifies unmapped input, its partial report is included as `result` with the populated `unmapped` entries. Text failures print the same unmapped entries after the diagnostic. Exit `0` means written or already current, `1` is a named refusal, and `2` is usage. Conversion never uses exit `3` or `4`.

Blocking refusals (`unmapped`, no write): `private: true` when the destination repository is public or its visibility cannot be read, `matcher`, an event outside v1, a command outside the closed hook grammar, diverging `nativeHooks` bodies, `unknown_field`, and `agent_widening`.

Lossy (exit 0, written): `author`, `license`, `homepage`, rule `description:`, the `applyTo:` glob and prose halves, and a tile key that differs from its basename.

Ignore-file lines and `tessl-package.json` are informational. The report's `publishedFiles` equals the distribution inventory returned by `manifest.LoadListed(root, nil)`. A published path carrying `__pycache__`, `node_modules`, `.git`, `.DS_Store`, or a `.pyc`/`.pyo` file is `unpublishable_content`.

`nativeHooks` that omit any ACR adapter are `agent_widening`, because a converted hook would fire on agents Tessl never configured. Reconcile the entry manually into consensus `hooks` before conversion.

The converter runs `manifest.Validate` on its output before writing and surfaces #4 codes such as `invalid_source`, `required`, `no_artifacts`, `invalid_rule_activation`, `invalid_path`, and `duplicate_artifact_id` verbatim.

## Manual migration

ACR does not run AI agents or model CLIs. For readable sources that pass ordinary parsing and validation, clean conversion reports every file identified by its deterministic checks as needing manual migration before any write. The text refusal and JSON `blockers` array list repository-relative paths in sorted order, with the first manual-migration reason for each file. Completeness applies to files; the report does not enumerate every unsupported reference, workflow check, hook argument or policy finding within a file. A hook group containing independently incompatible hook files must not hide those files.

Ordinary syntax, path, I/O, distribution-inventory, manifest-validation and receipt errors retain their existing error codes and fail-fast behavior. They are not converted into manual-migration findings. The checks detect the literal operations described above; they do not infer arbitrary program behavior.

Keep the original checkout. For a reviewed substitution in an authored file,
use [conversion input](#reviewed-conversion-input) to preview and apply it in
the same transaction. If a blocker is outside that contract, resolve it in a
separate migration that preserves dependency behavior, metadata reads and
review policy. Review and test the result before rerunning conversion.

### Breaking upgrade

Remove `--agent` and `--accept-agent-widening` from producer migration scripts. Those options are no longer supported. A native hook limited to fewer than all ACR adapters refuses; reconcile its intended activation manually. The `--agent NAME` selections on `init`, `install`, `realize`, and `check` still select file-writing realization adapters.

Fresh clean conversions write schema 4, even without reviewed input. Older ACR binaries that support only schema 3 or earlier cannot replay a schema-4 receipt. Use a schema-4-capable binary and keep the receipt with the converted checkout. There is no change to the [receipt-only schema 2 to 3 upgrade](#transactions-and-repeat-application) for earlier v0.4.x deterministic receipts. Matching schema-3 and schema-4 reruns leave the receipt untouched. A schema-2 receipt recording an agent selection, accepted agent widening, an agent run or a policy change came from the removed agent path. Restart from the original source checkout and migrate the remaining files manually. Do not remove the receipt from an already converted tree and retry without its source manifests.

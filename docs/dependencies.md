# Dependency declarations and lockfile

ACR separates requested policy from immutable resolution. Project authors declare dependencies in `agents.yaml`, and ACR writes the resolved identities and verified package hashes to `.agents/registry.lock`.

## Project declarations

`agents.yaml` uses schema version 2 for ordinary GitHub dependencies. An omitted version on `acr install owner/plugin` and an explicit `@latest` both persist `requested: latest`. The shorthand applies only to CLI dependency arguments. `agents.yaml` and `.agents/registry.lock` still require the canonical `github:owner/plugin` source.

```yaml
schemaVersion: 2
dependencies:
  - source: github:owner/plugin
    requested: latest
  - source: github:owner/pinned-plugin
    requested: v1.2.3
  - source: github:owner/commit-plugin
    requested: 0123456789abcdef0123456789abcdef01234567
```

Dependencies are sorted by canonical source. For GitHub, a 7–40 character hexadecimal request is a commit pin, and every other valid fixed request is resolved as an exact GitHub Release tag. Because `@` separates the source from its version in CLI input, fixed tags containing `@` are not supported. Fixed tag and commit declarations remain pinned until the declaration changes. The machine-readable contract is [`schemas/agents.schema.json`](../schemas/agents.schema.json).

Tessl migration can add a local declaration under schema version 3:

```yaml
schemaVersion: 3
dependencies:
  - source: vendor:workspace/package
    requested: vendored
```

`vendored` is a scheme-bound constant, not a version or commit-like reference. Vendor declarations cannot carry rollback holds.

## Selecting a GitHub plugin

`acr install 'github:owner/repository#review@v1.2.3'` selects exactly
`plugins/review/agent-plugin.yaml` at the commit resolved from the repository's
`v1.2.3` release. The selector is a lowercase slug starting with a letter,
with letters, digits, and single hyphens between segments. The manifest and
its declared paths are relative to that plugin's directory. Bare
`github:owner/repository` looks only for a root manifest
(`agent-plugin.yaml`, or `plugin.json` when absent).

The full source, including `#review`, is the identity in both files and in
realized artifact ownership. Different plugins from the same repository can
coexist and be updated, held, resumed, or removed independently. They use the
same repository releases and commit history, but each lock pins and verifies
its own package content. A selected declaration requires project schema version 9.
An empty lock can stay at version 2. Older clients refuse the higher version
before interpreting the source.

## Immutable lock

`.agents/registry.lock` uses the minimum version its contents require. Ordinary GitHub resolutions use version 2, vendored packages require at least 3, local path resolutions require at least 5, and a tracked `realizationHash` requires at least 6. A selected plugin in a lock row or in the ownership ledger requires at least version 7. An npm resolution or ownership entry requires at least version 8. A skills-sh resolution or ownership entry requires version 9. A Tessl resolution or ownership entry requires version 10. ACR writes the lock deterministically.

```yaml
schemaVersion: 2
dependencies:
  - source: github:owner/plugin
    requested: latest
    kind: release
    releaseId: 123456
    tag: v2.0.0
    commit: 0123456789abcdef0123456789abcdef01234567
    packageVersion: 2.0.0
    contentHash: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

Release locks record the GitHub release database ID and exact tag. Both GitHub lock kinds record the full commit, the validated package-manifest version, and a SHA-256 digest over the sorted published package files, including their paths, modes, sizes, and file digests. Commit locks omit `releaseId` and `tag`. See [`schemas/registry-lock.schema.json`](../schemas/registry-lock.schema.json).

Realization consumes the full locked commit. It does not resolve tags or releases again. If it has to download an archive, a mismatch with the locked content hash is a hard failure.

A vendor lock records the local identity, original Tessl version, and all-file hash without GitHub metadata:

```yaml
schemaVersion: 3
dependencies:
  - source: vendor:workspace/package
    requested: vendored
    kind: vendor
    packageVersion: legacy-version
    contentHash: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

The package lives at `.agents/vendor/workspace/package`. Realization never downloads it or deletes it during cleanup; it recomputes the content hash and fails if local bytes or normalized executable modes differ.

The lockfile also carries the versioned target and entry ownership ledger used by the [transactional realization engine](realization.md). Dependency resolution preserves this ledger when it refreshes immutable locks.

## Committing the lockfile

With `track_realized: true`, commit `.agents/registry.lock` under every freshness policy. It carries the hash that `acr verify` checks in a fresh clone.

Otherwise, follow the `freshness` policy in `agents.yaml`.

| `freshness` | The lock is | Git |
| --- | --- | --- |
| `install` | Runtime state. Every session start can rewrite it. | Ignored. Do not commit it. |
| `outdated`, `none` | The reviewed pin. A fresh clone realizes the same commits. | Not ignored. Commit it with `agents.yaml`. |

ACR writes the rule as one block in `.agents/.gitignore`:

```gitignore
# BEGIN ACR LOCK POLICY
/registry.lock
# END ACR LOCK POLICY
```

Only `install` with tracking disabled writes `/registry.lock`. All other configurations write `!/registry.lock`, which is `!.agents/registry.lock` seen from inside the directory. It re-includes the lock under a rule that ignores the directory's contents, such as `.agents/*`. ACR never writes a rule that excludes the directory itself. Commit `.agents/.gitignore` so every clone gets the same rule. ACR uses this file and not `.git/info/exclude` because the exclude file is private to one checkout. A `.gitignore` beside the lock also outranks the root `.gitignore` for that path, so ACR never has to edit your rules.

ACR applies the rule on `acr init` and when `acr install`, `acr realize`, `acr uninstall` or `acr migrate tessl` stores a new freshness or tracking policy, even if a later step fails. If the first install fails to resolve its source, ACR leaves the rule untouched and reports any malformed policy block alongside the source error. Dry runs write nothing. To apply it to an existing project, or after editing `freshness` by hand, run `acr init`.

When a command writes the block, its JSON result includes `"changed": true` and `"lockPolicyPath": ".agents/.gitignore"`. An unchanged block adds no path.

ACR replaces only its own block and preserves every other byte of the file. Marker lines that do not form exactly one block are refused; remove the stray lines and run `acr init`. It never edits another ignore rule, the root `.gitignore`, or the Git index. When something else decides the lock, a [`lock_policy_conflict`](troubleshooting.md#notices) notice names it and the remedy:

- A rule that excludes the whole `.agents` directory under `outdated` or `none`, such as `.agents/`, reported as `<file>:<line>`. Git cannot re-include a file whose parent directory is excluded, so neither ACR's block nor a `!.agents/registry.lock` line of your own has any effect there. Narrow the rule to the re-includable shape: `.agents/*` followed by `!.agents/registry.lock` and `!.agents/.gitignore`.
- A rule after the block in `.agents/.gitignore` that ignores the lock under `outdated` or `none`. Remove it.
- A rule after the block that un-ignores the lock under `install`. Remove it.
- A lock that is already tracked under `install`. Run `git rm --cached -- .agents/registry.lock` and commit the removal.
- A rule that ignores `.agents/.gitignore` itself, so the block cannot reach other clones. Un-ignore that file and commit it. This is reported under every policy until the file is tracked, even when another rule ignores the lock in this checkout: ACR cannot tell whether that rule decides the lock in other clones. The shape above includes the `!.agents/.gitignore` line.

Projects outside a Git checkout get the block and no notices. The write refuses while a pending transaction owns the dependency state or may restore `.agents/.gitignore`; run `acr realize`, then `acr init`. A block that is already current is left alone and needs no claim.

## Verified package archive cache

`acr realize` and `acr migrate tessl` can reuse compressed GitHub archives for existing locks. The key is the SHA-256 digest of the NUL-separated canonical GitHub source (including any `#plugin` selector), lowercase full commit, and locked content hash. The cache neither resolves mutable tags or releases nor changes the project lock. Local, vendored, npm, skills-sh, and Tessl packages do not use it.

A hit still requires GitHub to authorize the commit-archive request with the current credentials. ACR checks the trusted redirect without fetching the archive payload. It checks the cached bytes' checksum, extracts them into temporary storage under the normal archive limits, and checks the package manifest, repository identity, locked version, and canonical content hash. A missing, unreadable, or invalid entry uses the normal download and verification path. An unexpected cache setup or I/O failure, such as a dangling `ACR_STATE_HOME` symlink, produces one `package_archive_cache_unavailable` notice without bypassing package verification. On failure, JSON output preserves the original error and any accompanying migration report. A verified hit still requires access to GitHub.

The dependency runtime owns `package-archives/v1` under `ACR_STATE_HOME`, or under `acr` in the OS user cache directory (for example `~/.cache/acr` on Linux or `~/Library/Caches/acr` on macOS). ACR excludes the opened project directory from cache locations and checks its binding before cache mutations. The cache directories are owned by the current user and have mode `0700`. ACR checks the permissions on opened directories and records, including staging files before writing. On macOS, ACR checks each opened object's volume for ownership enforcement. It bypasses objects on volumes that ignore ownership, objects with extended ACL entries, and objects whose volume status or ACL it cannot verify. When the store is ineligible, ACR uses a temporary download and verifies the package manifest and locked content hash as usual.

Each mode-`0600` record is named for its hex key and contains the `ACR package archive schema_version=1` line, the raw 32-byte key, the raw 32-byte SHA-256 checksum of the compressed bytes, and the gzip archive. Readers only interpret this version.

Like `acr realize`, automatic realization after `acr install` and `acr update` can publish verified GitHub archives, even when native files are already current. Migration coexistence apply can also publish. `acr uninstall` does not publish archives for remaining packages. If you run `acr realize` after `acr uninstall --lock-only`, that separate apply can publish them.

A nonblocking directory lock serializes cleanup and publication. ACR writes and syncs a staging file in that directory before atomically renaming it to the key. It reuses the 100 MiB compressed archive limit and bounds the version directory to 512 MiB and 128 files, including staging. To make space it removes the oldest recognized publications by modification time. It leaves unrecognized data and other versions alone and skips publishing when it cannot safely make space. Freshness install, dry-run, check, and migration finalization can read verified hits but never create, update, or clean the persistent package cache.

To recover or reclaim space, remove the `package-archives/v1` directory while ACR is idle. The next apply can rebuild it from verified downloads. There is no in-place conversion of old or unknown cache versions.

## Public npm Agent Skills

Use `acr install npm:scope/package@1.2.3` to install skills from version `1.2.3` of the public package `@scope/package`. Omitting the version or using `@latest` selects the highest published stable SemVer, regardless of the npm dist-tag. ACR accepts exact stable versions in `major.minor.patch` form. Both parts of the scoped name use lowercase letters and digits, with a single hyphen, underscore, or dot between groups.

ACR reads each direct `skills/<id>/SKILL.md` directory and its support files. Each skill needs a matching kebab-case name and a description in its frontmatter. ACR reads the tarball directly and skips npm installation and lifecycle scripts. Packages with an authored `agent-plugin.yaml` require the GitHub installation path.

The lock row records `source`, `requested`, `kind: version`, `packageVersion`, and `contentHash` under lock schema version 8. ACR verifies the compressed tarball against the registry’s advertised SHA-512 and checks the name and version in the archived `package.json`. The SHA-256 lock digest covers the archive checksum and the projected skill manifest. Realization fetches the locked version and refuses changed bytes or an unavailable publication.

For npm holds, `hold.pin` and `hold.rejected` are exact stable versions. The lock’s `hold.rejectedTag` stores the rejected version. A strictly newer version prompts a resume suggestion. Run `acr resume npm:scope/package` to move the lock forward.

## Public Tessl registry packages

Run `acr install tessl:workspace/package` (or append `@latest`) to track the highest public stable semantic version. `install` also realizes the configured agents. Both name components use lowercase letters and digits with optional hyphen-separated segments. ACR uses Tessl's paginated `GET /v1/plugins/{workspace}/{package}/versions` endpoint and excludes archived versions and prereleases. To pin a specific publication, run `acr install tessl:workspace/package@1.2.3`. Exact versions may include prerelease and build metadata. Version ranges are not supported.

ACR downloads the exact version's archive from the anonymous Tessl files API without invoking Tessl or initializing a Tessl project. It checks that the archived manifest matches the requested package and version. When `plugin.json` omits `skills` or `rules`, ACR discovers artifacts in the corresponding `skills/` or `rules/` directory. It treats plain Markdown rules as always-on and includes complete skill trees with their support files. It refuses private packages, hooks, bundled MCP servers, unsupported manifest fields or activation, and unsafe archive entries. File permissions come from the archive, not file extensions. ACR does not run package code.

ACR pins the observed paths, normalized modes, file contents, and artifact mapping with a SHA-256 digest. The registry does not supply an authenticated content digest for this download. Reinstalling the same version, `acr realize`, and `acr check` verify the exact locked version and refuse drift. `acr verify` remains offline.

`acr outdated` compares version metadata only. `acr update tessl:workspace/package` advances a `latest` lock and leaves exact pins unchanged. A lower latest version is refused, and a build-metadata-only difference does not advance a lock. If the selected archive is unavailable or unsupported, the operation fails without falling back to an older version. A targeted install, an explicit update of tracked versions, and `acr resume` can record a new observed snapshot. Bare install and session-start freshness reuse existing Tessl pins. `--if-missing` cannot establish or replace one.

Commit `agents.yaml` with the project's freshness policy.

- With `freshness: install`, follow the [lockfile rule](#committing-the-lockfile) for tracking. When a fresh clone lacks a lock, bare `acr install`, session-start install, and `acr update` resolve missing `tessl:` requests for `latest` and record the observed snapshot. Tessl content is not a reviewed pin. Clones can select different versions or observe different bytes. Bare `acr install` also resolves missing exact versions together. Session-start install still requires their pins.
- With `outdated` or `none`, commit the lock to share the reviewed pin. If it is missing, bare install refuses before contacting Tessl. Restore the lock or explicitly install the package to accept its content. If several Tessl pins are missing, the printed `--lock-only` command saves one at a time. Rerun `acr install` for the next missing pin.

Use `acr install tessl:workspace/package@1.2.3 --pin` to make a rollback permanent, or `--hold` to keep tracking `latest` behind a rollback barrier. The hold records the exact known-good version and the rejected stable version. A strictly newer stable version prompts an `acr resume` suggestion but does not clear the hold. Use `acr resume tessl:workspace/package` to explicitly retire the barrier.

## Selected skills.sh skills

`skills-sh:owner/repository#slug` identifies one skill in a public GitHub repository. Use lowercase GitHub owner and repository names and a lowercase, hyphen-separated skill slug beginning with a letter. Each sibling skill has its own declaration. Quote the source when using a shell.

Omit the suffix to track the default branch, or append `@<40 lowercase hex digits>` to request an exact commit. Explicit `@latest`, abbreviated SHAs, tags, and selector lists are invalid. ACR stores the request separately as `latest` or the full SHA. The lock contains precisely `source`, `requested`, `kind: commit`, `commit`, and `contentHash`. An exact request must equal the locked commit. The SHA-256 digest covers the selected files’ repository-relative paths, modes, and contents.

ACR reads GitHub anonymously and does not check skills.sh catalog membership. It selects one non-root directory named `slug` with a `SKILL.md` that declares the same name and a description. It includes that directory’s support files without running them. The limits are 100 MiB compressed, 256 MiB for the decompressed tar stream, 10,000 entries, and 1 MiB for `SKILL.md`.

`acr outdated` compares the tracked tip with the locked SHA. Install and update verify the selected skill at the observed commit. `acr verify` reads the tracked realization without network access. `acr realize` and `acr check` can refetch the locked archive and refuse a changed digest. To stop tracking the branch, install the full commit with `--pin`. Commits are unordered, so rollback holds are unavailable. Freshness install publishes the proposed lock and realized files together for projects using this source.

## Rollback holds

A dependency whose `latest` resolution breaks the project can be rolled back without giving up `latest`. The declaration keeps `requested: latest` and gains a `hold` recording the known-good pin and the rejected release:

```yaml
schemaVersion: 2
dependencies:
  - source: github:owner/plugin
    requested: latest
    hold:
      pin: v1.3.2
      rejected: v1.4.0
      reason: 1.4.0 breaks the review hook
```

`hold.pin` is a release tag or commit SHA; `hold.rejected` is always a release tag, because a hold can only be created from a `latest` resolution and `latest` only ever resolves to a stable Release. `reason` is optional and free text. A hold is legal only on `requested: latest`, which is the invariant that keeps it from ever presenting itself as a permanent pin. Holds carry no timestamp: a clock-derived value in a committed file would make `acr install` non-deterministic, and `git blame` already dates the hold.

The lock records the held release as an ordinary lock row plus the barrier's resolved identity, which `agents.yaml` cannot carry because it holds tag names only:

```yaml
  - source: github:owner/plugin
    requested: latest
    kind: release
    releaseId: 987
    tag: v1.3.2
    commit: 0123456789abcdef0123456789abcdef01234567
    packageVersion: 1.3.2
    contentHash: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    hold:
      rejectedTag: v1.4.0
      rejectedReleaseId: 1024
      rejectedCommit: fedcba9876543210fedcba9876543210fedcba98
```

When a hold is present, the release/commit consistency rules key off `hold.pin` rather than the request, which is what lets a held commit pin coexist with `requested: latest`.

A rollback differs from a permanent pin. A permanent pin is `requested: v1.3.2` with no hold: it never consults release metadata, never appears in `acr outdated`, and has no barrier or resume path. A hold keeps the dependency inside the `latest` freshness surface and carries an explicit, reviewable exit.

### Barrier semantics

- A candidate whose tag equals `hold.rejected` preserves the held pin silently, whatever its release ID or commit. Tag equality is tested before any ordering, so retagging and republishing can never clear a barrier.
- A stable candidate strictly newer than the barrier still preserves the held pin, and adds a `dependency_hold_resumable` notice naming `acr resume`. Nothing resumes automatically.
- Drafts and prereleases never clear a barrier. `latest` already excludes them, and the policy rejects them again.
- Ordering prefers semver on both tags. For non-semver tags it falls back to GitHub's creation-ordered release IDs when the barrier's ID is recorded, and otherwise the barrier stands. The comparison gates only the notice, never locked state.
- A second rollback advances the barrier to the release being rejected now only where that release is proven newer than the standing barrier: by semver, or by the release identities the lock already records. An unprovable pair keeps the standing barrier, so deepening a rollback never re-exposes a release an earlier rollback rejected.
- While a hold stands, `--hold` and `--pin` accept only a reference proven not to move the held resolution forward: the reference the lock already resolves, or a semver-older tag. A newer or unorderable reference is refused with guidance to review the barrier and run `acr resume`, so no flag is an alternative route past it.

Removing a hold is always explicit: `acr resume SOURCE` retires the barrier, and `acr install SOURCE@REF --pin` converts the hold into a permanent pin. See the [CLI reference](cli.md#rollback-holds) for the command surface.

## Schema versions

Both files moved from schema version 1 to 2 when holds were introduced. Version 3 adds `vendor:` sources and `kind: vendor`. Version 4 adds `agents.yaml`'s `sharedSkills` field. Version 5 adds local path declarations and locks. Project version 6 adds the `antigravity` adapter, version 7 adds `grok`, and version 8 adds the `track_realized: true` opt-in so older clients refuse rather than ignore it and write exclusions, and version 14 adds `opencode`. Separately, lockfile version 6 adds `realizationHash`. The runtime and the lock JSON Schema reject that field under versions 1 through 5. Readers accept project versions 1 through 14 and lock versions 1 through 10. Read-only commands preserve the on-disk bytes.

In an otherwise baseline project, the source and where it appears determine the stamps ACR writes.

| Source present in | `agents.yaml` | `registry.lock` | Embedded ledger |
| --- | --- | --- | --- |
| Selected GitHub declaration only | 9 | 2 | Absent |
| Selected GitHub declaration and resolution | 9 | 7 | Absent |
| Selected GitHub declaration, resolution and ownership | 9 | 7 | 3 |
| Retained selected GitHub ownership only | 2 | 7 | 3 |
| npm declaration only | 10 | 2 | Absent |
| npm declaration and resolution | 10 | 8 | Absent |
| npm declaration, resolution and ownership | 10 | 8 | 4 |
| Retained npm ownership only | 2 | 8 | 4 |
| skills-sh declaration only | 11 | 2 | Absent |
| skills-sh declaration and resolution | 11 | 9 | Absent |
| skills-sh declaration, resolution and ownership | 11 | 9 | 5 |
| Retained skills-sh ownership only | 2 | 9 | 5 |
| Tessl declaration only | 12 | 2 | Absent |
| Tessl declaration and resolution | 12 | 10 | Absent |
| Tessl declaration, resolution and ownership | 12 | 10 | 6 |
| Retained Tessl ownership only | 2 | 10 | 6 |

Each file returns to the minimum version for its remaining contents on the next write. Readers refuse a Tessl, skills-sh, npm, or selected GitHub source stored below its required version. To repair a reviewed draft, raise the affected stamps to the values above. In a tracked project, run a full `acr realize` to refresh `realizationHash` after correcting the ledger.

An `acr` predating holds refuses a version 2 file with an `unsupported schemaVersion` error rather than ignoring an unrecognized `hold` field and reinstalling the rejected release. A file that records a hold while still stamped version 1 is refused by both the runtime and the JSON Schemas: that stamp reads as understood to an older `acr`, which would then resolve `latest` straight over the barrier. Stamp `schemaVersion: 2` on such a file. `internal/dependency` owns both files and is their sole migrator.

The same rule applies to vendor state: a `vendor:` declaration or lock under schema version 1 or 2 is refused, and a version above the supported range for either file tells the operator to upgrade ACR rather than downgrade a correct file. It applies to `sharedSkills` too: a project declaring the shared skill surface under version 1, 2 or 3 is refused, so an ACR predating the surface reports a loud `unsupported schemaVersion` rather than reading the file as understood and silently dropping the declaration.

`acr init` requires at least project version 6 when it adds Antigravity, and at least version 7 when it adds Grok, whether the project is new or already configured. If `agents.yaml` already lists `antigravity` under a version from 1 through 5, ACR requires version 6 or higher in that file. If it lists `grok` under a version from 1 through 6, ACR requires version 7 or higher. `copilot` requires project version 13, and ACR refuses `copilot` under versions 1 through 12. `opencode` requires project version 14, and ACR refuses it under versions 1 through 13. Adding any of antigravity, grok, copilot or opencode leaves the lockfile version unchanged.

```yaml
schemaVersion: 4
agents:
  - claude-code
  - codex
sharedSkills: true
```

`sharedSkills` opts the project into the coordinator-owned `.agents/skills` surface described in [Realization](realization.md#shared-skill-surface). `acr migrate tessl` sets it when a Tessl consumer already had that surface. `acr init` enables it when Antigravity needs skills from locked packages.

## Resolution policy

- `latest` uses GitHub's latest stable Release endpoint, which excludes drafts and prereleases.
- Exact tags must name a non-draft, non-prerelease GitHub Release and must match the package manifest's version, allowing an optional leading `v`.
- Commit requests resolve once to a full 40-character commit and never query release metadata.
- `acr install` without a source refreshes `latest` declarations except Tessl, and reuses existing fixed locks.
- `acr outdated` checks only latest release or version metadata and GitHub's tag commit identity. It does not download archives or modify files.
- `acr update` refreshes eligible `latest` declarations; explicit pins remain fixed.
- `acr install`, `acr update`, and the session-start `install` policy respect rollback holds. For Tessl, bare install and the session-start `install` policy reuse the existing lock without selecting a new version.
- `acr resume SOURCE` is the only command that resumes `latest` for a held dependency. `acr install SOURCE@REF --pin` is the only other command that ends a hold, and it replaces `latest` rather than resuming it.
- Vendored dependencies are local and non-actionable in `acr outdated`; direct install, targeted update, and resume commands refuse them with migration guidance.
- A source that is not canonical `github:owner/repository`, `npm:scope/package`, `skills-sh:owner/repository#slug`, `tessl:workspace/package`, or `vendor:workspace/package` is a usage error and exits `2`. `acr install` of a bare name also names the `./NAME` local-directory spelling. Resolving a valid source that then fails stays an operational error and exits `1`.

Downloaded GitHub tarballs are size-limited, extracted without materializing links or special files, validated through the package-manifest contract, and hashed before state is written. Invalid archives, package identity/version mismatches, and digest mismatches fail with recovery guidance.

An ACR-published release includes `acr-package.json`. When that asset is present and uses a supported metadata version, resolution verifies its recorded commit and content hash against the tag-resolved source tree. A mismatch is a hard failure that detects a moved tag or inconsistent release evidence. Releases without the asset, unsupported future metadata versions, and temporarily unavailable metadata retain the source-tree installation path for compatibility. Commit-pinned installation never queries release metadata.

## Authentication

Public repositories work without authentication. For private repositories and higher API limits, ACR checks `GH_TOKEN`, then `GITHUB_TOKEN`, then reuses `gh auth token`, and finally Git's configured HTTPS credential helper. Tokens are sent only to `https://api.github.com` and, when publishing, `https://uploads.github.com`; they are never written to project state or diagnostics. A redirect within the API, such as for a renamed repository, keeps the token. Outside the API, archives may redirect only to `https://codeload.github.com`, and release assets only to `https://objects.githubusercontent.com` and `https://release-assets.githubusercontent.com`; those requests carry no token.

## Local path declarations

Use `acr install ./my-plugin` or `acr install file:../my-plugin` to field-test a
plugin before publishing a release. Relative paths resolve from the selected
`--project` directory. Dot (`.`), parent (`..`), absolute paths, and `file:PATH`
are accepted. `@` stays part of a local filename; `file:` and `file://` URLs
are refused. Bare names require `./` or `file:` to select path installation.
Local installs do not accept `--hold`, `--pin`, or `--if-missing`; a held
identity must first be resumed or replaced with an explicit permanent pin.

```yaml
schemaVersion: 5
dependencies:
  - source: github:example/my-plugin
    requested: local
    path: ../my-plugin
```

```yaml
schemaVersion: 5
dependencies:
  - source: github:example/my-plugin
    requested: local
    kind: local
    path: ../my-plugin
    packageVersion: 0.3.0
    contentHash: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

The source is the manifest's identity, so native names and ownership match a
released package. Local rows have no commit, tag or release ID. `local` is a
reserved request word, like `vendored`. Schema 5 is required while a local row
exists; removing it restores the lowest schema grade needed by remaining features.

Only the content closure enters a bounded temporary snapshot: the manifest,
declared rules, hooks and scripts, plus every support file beneath each declared
skill directory. Implicit root notices are excluded regardless of type, along
with undeclared READMEs and other repository content. Explicitly declared
licenses remain validated and hashed artifacts.
The snapshot normalizes executable permissions exactly as release extraction
does. ACR hashes the copied inventory, and adapters read the temporary copy
instead of the live plugin. Locked operations require the copy's manifest
identity, version, and inventory hash to match the lock. Keep declared content
unchanged while ACR copies it. The copy is not a point-in-time filesystem
snapshot, and ACR does not guarantee detection of edits made during copying.
When first-install defaults depend on package skills, the prompt, lock and
immediate realization use the same verified copy. Edits made while answering
the prompt are picked up by a subsequent explicit path install. ACR removes
the copy after each operation.
There is no persistent vendor copy or symlink, and ACR does not edit the plugin.

Explicit path installation authorizes the canonical directory for this project
and package identity in machine-local state outside the repository. Copying or
committing the declaration and lock grants no access to another user or machine.
`acr list`, `acr check` and `acr outdated` expose local sources; outdated rows
are non-actionable and make no remote lookup. Do not commit local dependency rows.

After changing a declared file, `acr realize` and `acr check` refuse with
`local_source_changed`. Refresh with `acr install file:../my-plugin`, or bare
`acr install` on an already authorized directory; `install` also realizes.
The freshness `install` policy can also refresh an authorized directory.
Implicit commands never authorize a new directory. Changing a path or replacing
its symlink target requires a new explicit path install, even with identical bytes.
An unchanged undeclared README does not affect the lock.

`acr uninstall github:example/my-plugin` works without the source or authorization
when no remaining package needs that source. `acr install github:example/my-plugin`
switches the same identity to its published release and retires local authorization.
`acr update` leaves local locks unchanged; it does not refresh local content.
Reusing the same canonical project and source paths retains existing authorization.
Installing `.` is supported; declaring generated native output as package content
can make the next refresh drift, so keep generated outputs outside the inventory.

Local snapshots enforce a 256 MiB byte limit before manifest decoding and during
copying, and a 10,000-entry limit during inventory traversal, including
directories. Release file selection and hash normalization are unchanged.
Explicit path reinstall recovers an interrupted project journal before checking
whether the local dependency is already current.

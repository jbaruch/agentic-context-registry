# ACR CLI reference

## acr init

```text
Usage:
  acr init [--agent NAME] [--freshness POLICY] [--track] [--non-interactive] [--dry-run]

Initialize project agent configuration.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  --track             Opt into committing realized files; never stage files automatically
  --non-interactive   Never prompt for input
  --agent NAME        Select antigravity, claude-code, codex, cursor, grok, or copilot
                      Repeat for multiple agents.
                      Pass all alone for every detected agent
  --freshness POLICY  Use install, outdated, or none (default install)
  -h, --help          Show command help
```

## acr install

```text
Usage:
  acr install [SOURCE[@VERSION] | PATH] [--hold | --pin | --if-missing] [--agent NAME] [--freshness POLICY] [--non-interactive] [--lock-only] [--dry-run]

Install a package or reconcile declared dependencies.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  --lock-only         Skip native output changes. Run 'acr realize' later.
                      Local installs still authorize the source directory.
  --non-interactive   Never prompt for input
  --agent NAME        Select antigravity, claude-code, codex, cursor, grok, or copilot
                      Repeat for multiple agents.
                      Pass all alone for every detected agent
  --freshness POLICY  Use install, outdated, or none (default install)
  --if-missing        Preserve an existing request/hold and lock; resolve missing state only
  --hold              Roll back a latest dependency temporarily behind a resume barrier
  --pin               Replace latest with a permanent pin
  -h, --help          Show command help
```

## acr realize

```text
Usage:
  acr realize [--agent NAME | --track] [--dry-run]

Realize locked packages into native agent layouts.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  --track             Opt into committing realized files; never stage files automatically
  --agent NAME        Select antigravity, claude-code, codex, cursor, grok, or copilot
                      Repeat for multiple agents.
                      Pass all alone for every detected agent
  -h, --help          Show command help
```

## acr verify

```text
Usage:
  acr verify

Verify tracked realization files offline.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  -h, --help          Show command help
```

## acr list

```text
Usage:
  acr list

List declared and resolved dependencies.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  -h, --help          Show command help
```

## acr outdated

```text
Usage:
  acr outdated

Check dependencies tracking 'latest' for newer stable releases.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  -h, --help          Show command help
```

## acr freshness run

```text
Usage:
  acr freshness run [--policy POLICY]

Run the throttled session-start freshness policy.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --policy POLICY     Override agents.yaml with outdated, install, or none
  -h, --help          Show command help
```

## acr update

```text
Usage:
  acr update [SOURCE] [--lock-only] [--dry-run]

Update one dependency or all eligible dependencies.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  --lock-only         Skip native output changes. Run 'acr realize' later.
  -h, --help          Show command help
```

## acr resume

```text
Usage:
  acr resume SOURCE [--dry-run]

Clear a rollback hold and resume latest.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  -h, --help          Show command help
```

## acr uninstall

```text
Usage:
  acr uninstall SOURCE [--lock-only] [--dry-run]

Remove a dependency and its owned artifacts.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  --lock-only         Skip native output changes. Run 'acr realize' later.
                      Still revoke local authorization or delete the vendor tree.
  -h, --help          Show command help
```

## acr check

```text
Usage:
  acr check [--agent NAME]

Check project state without applying changes.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --agent NAME        Select antigravity, claude-code, codex, cursor, grok, or copilot
                      Repeat for multiple agents.
                      Pass all alone for every detected agent
  -h, --help          Show command help
```

## acr validate

```text
Usage:
  acr validate [PATH]

Validate an authored package and its distribution files.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  -h, --help          Show command help
```

## acr skill show

```text
Usage:
  acr skill show [reference]
  acr skill setup [--agent NAME]... [--project] [--dry-run] [--force] [--json]
  acr skill status [--agent NAME]... [--project] [--json]
  acr skill remove [--agent NAME]... [--project] [--dry-run] [--json]

Print or manage the bundled ACR agent skill.

Options:
  --agent NAME        Select an agent (repeatable; default: detected agents or project selection)
  --project           Use the current project instead of the user account
  --dry-run           Preview setup or removal without writing
  --force             Let setup replace a foreign skill directory named acr
  --json              Emit machine-readable lifecycle results
  -h, --help          Show command help
```

## acr skill setup

```text
Usage:
  acr skill show [reference]
  acr skill setup [--agent NAME]... [--project] [--dry-run] [--force] [--json]
  acr skill status [--agent NAME]... [--project] [--json]
  acr skill remove [--agent NAME]... [--project] [--dry-run] [--json]

Print or manage the bundled ACR agent skill.

Options:
  --agent NAME        Select an agent (repeatable; default: detected agents or project selection)
  --project           Use the current project instead of the user account
  --dry-run           Preview setup or removal without writing
  --force             Let setup replace a foreign skill directory named acr
  --json              Emit machine-readable lifecycle results
  -h, --help          Show command help
```

## acr skill status

```text
Usage:
  acr skill show [reference]
  acr skill setup [--agent NAME]... [--project] [--dry-run] [--force] [--json]
  acr skill status [--agent NAME]... [--project] [--json]
  acr skill remove [--agent NAME]... [--project] [--dry-run] [--json]

Print or manage the bundled ACR agent skill.

Options:
  --agent NAME        Select an agent (repeatable; default: detected agents or project selection)
  --project           Use the current project instead of the user account
  --dry-run           Preview setup or removal without writing
  --force             Let setup replace a foreign skill directory named acr
  --json              Emit machine-readable lifecycle results
  -h, --help          Show command help
```

## acr skill remove

```text
Usage:
  acr skill show [reference]
  acr skill setup [--agent NAME]... [--project] [--dry-run] [--force] [--json]
  acr skill status [--agent NAME]... [--project] [--json]
  acr skill remove [--agent NAME]... [--project] [--dry-run] [--json]

Print or manage the bundled ACR agent skill.

Options:
  --agent NAME        Select an agent (repeatable; default: detected agents or project selection)
  --project           Use the current project instead of the user account
  --dry-run           Preview setup or removal without writing
  --force             Let setup replace a foreign skill directory named acr
  --json              Emit machine-readable lifecycle results
  -h, --help          Show command help
```

## acr lint

```text
Usage:
  acr lint [PATH] [--root PATH] [--max-lines N] [--json]

Check project skills or one skill's frontmatter and local references offline.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  PATH                Check one SKILL.md or skill directory (default: all project skills)
  --root PATH         Inspect relative references within this package root
  --max-lines N       Flag skills longer than N lines
  -h, --help          Show command help
```

## acr review

```text
Usage:
  acr review [PATH] [--runner claude] [--json]

List available review runners or score project skills with an explicitly selected runner.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  PATH                Review one SKILL.md or skill directory (default: all project skills)
  --runner claude      Use the native Claude Code CLI (omit to list detected runners without running them)
  -h, --help          Show command help
```

## acr publish

```text
Usage:
  acr publish [PATH] [--dry-run]

Validate and publish an immutable package release.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  -h, --help          Show command help
```

## acr migrate tessl

```text
Usage:
  acr migrate tessl [--freshness install] [--mapping-file PATH] [--map FROM=SOURCE[@REQUESTED]] [--vendor-unmapped] [--finalize] [--accept-reviewed-changes TOKEN] [--non-interactive] [--dry-run]
  acr migrate tessl-plugin [PATH] [--dry-run] [--repository URL] [--acr-only [--package-version SEMVER] [--conversion-input PATH]]

Migrate a Tessl consumer project or plugin package.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  --non-interactive   Never prompt for input
  --freshness install  Resolve migrated Tessl versions as latest (consumer only)
  --repository URL    Target identity in --acr-only mode; otherwise fill omitted source.repository
  --acr-only          Plan a clean producer conversion; requires explicit --repository
  --package-version SEMVER  Override source version in --acr-only mode
  --conversion-input PATH   Apply reviewed, source-bound replacements in --acr-only mode
  --mapping-file PATH Load Tessl-to-GitHub mappings from YAML
  --map FROM=SOURCE   Map one Tessl package; repeat for multiple packages
  --vendor-unmapped   Copy unmapped packages into .agents/vendor
  --finalize          Remove Tessl-owned output after safety checks
  --accept-reviewed-changes TOKEN  Finalize the reviewed differences a --finalize --dry-run preview listed under that token
  -h, --help          Show command help
```

## acr migrate tessl-plugin

```text
Usage:
  acr migrate tessl [--freshness install] [--mapping-file PATH] [--map FROM=SOURCE[@REQUESTED]] [--vendor-unmapped] [--finalize] [--accept-reviewed-changes TOKEN] [--non-interactive] [--dry-run]
  acr migrate tessl-plugin [PATH] [--dry-run] [--repository URL] [--acr-only [--package-version SEMVER] [--conversion-input PATH]]

Migrate a Tessl consumer project or plugin package.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  --dry-run           Plan without applying changes
  --non-interactive   Never prompt for input
  --freshness install  Resolve migrated Tessl versions as latest (consumer only)
  --repository URL    Target identity in --acr-only mode; otherwise fill omitted source.repository
  --acr-only          Plan a clean producer conversion; requires explicit --repository
  --package-version SEMVER  Override source version in --acr-only mode
  --conversion-input PATH   Apply reviewed, source-bound replacements in --acr-only mode
  --mapping-file PATH Load Tessl-to-GitHub mappings from YAML
  --map FROM=SOURCE   Map one Tessl package; repeat for multiple packages
  --vendor-unmapped   Copy unmapped packages into .agents/vendor
  --finalize          Remove Tessl-owned output after safety checks
  --accept-reviewed-changes TOKEN  Finalize the reviewed differences a --finalize --dry-run preview listed under that token
  -h, --help          Show command help
```

## acr prepare-exclusion

```text
Usage:
  acr prepare-exclusion

Roll back the owning linked worktree's pending transaction before Git removal.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  -h, --help          Show command help
```

## acr reconcile-exclusion

```text
Usage:
  acr reconcile-exclusion FENCE_DIGEST

Retire the exact fence after a prepared linked worktree is removed.

Options:
  --json              Emit machine-readable JSON
  --project PATH      Use PATH as the project directory (default .)
  -h, --help          Show command help
```

## acr version

```text
Usage:
  acr version [--json]
```

## acr help

```text
Usage:
  acr help [COMMAND]

Show root or command-specific help.
```

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Success |
| 1 | Operational failure |
| 2 | Invalid command, option, argument, or dependency source |
| 3 | Check found drift or verify could not confirm the recorded realization |
| 4 | Refusal, such as a realization conflict or a foreign skill during setup |

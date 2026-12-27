# Testing

This page describes how the project proves the CLI works, what each lane can
and cannot establish, and where the remaining boundaries are.

## Gates

Follow the [development workflow](../CONTRIBUTING.md#development-workflow) for
local prerequisites and gate commands. CI runs formatting, Go vet, and Pyright
on Ubuntu before the test and build jobs on Ubuntu and macOS. CI also checks that
Pyright rejects a deliberate type error.

A CLI test compares the [troubleshooting tables](troubleshooting.md) with the
refusal and notice registries. It reports missing and extra codes in each table.

The repository's [checks workflow](../.github/workflows/checks.yml) runs on
pull requests and pushes to `main`. Its final `verify` job runs with
`if: always()` and requires every other job to succeed. Failed, skipped and
cancelled jobs fail `verify`; its log names the first unsuccessful job. Inspect
that job's logs, fix the cause and rerun the failed checks. After this workflow
lands, the repository owner must require the `verify` status check from GitHub
Actions (app ID `15368`) in classic branch protection on `main` to enable factory
integration.

The acceptance journeys run inside the ordinary `go test -race ./...` gate. No
journey reaches an external service, uses an operator credential, or sleeps.

No journey asserts anything about wall-clock time. Where elapsed time is the
subject — the freshness throttle window — the journey injects its own clock
through `freshnessapp.WithClock` and moves it on purpose, so the window is
crossed because the journey crossed it. Everywhere else the composed stack
reads `time.Now` exactly as the shipped binary does, and no assertion depends
on what it returns. Git fixtures commit at fixed author and committer dates.

## Native Go on Mini

From any ACR checkout on Mini, use the repository entrypoint for full native
test suites and the standalone CLI build. Run the race gate wherever required.

```sh
./scripts/mini-go.py test ./...
./scripts/mini-go.py test -race ./...
./scripts/mini-go.py build ./cmd/acr
```

The entrypoint uses the existing `/usr/local/libexec/mini-job run` lease for
per-run `TMPDIR`, `GOTMPDIR` and `MINI_SCRATCH`. Tests and builds share two
slots across ACR foremen and linked worktrees running under the Mini account.
A third job waits for either slot. Each admitted command gets `-p 4`. Pass
the original package patterns and flags, but do not pass another `-p`. Hosted
CI and the required test scope stay unchanged.

The Go process holds its kernel lock until it exits, even if the launcher
exits first. On normal completion the wrapper returns Go's exit status,
including a nonzero failure. Mini's job helper reports signal deaths as
`128 + signal` when it observes them. No stale slot needs reclaiming.

For agent callers, put `--json` before the Go subcommand:

```sh
./scripts/mini-go.py --json test -race ./...
./scripts/mini-go.py --json build ./cmd/acr
```

Each invocation runs one gate. On completion, stdout contains one JSON object
with integer `exit_code` (the process exit status) and string fields `stdout`
and `stderr` (the captured command streams, decoded as UTF-8 with replacement).
A failed run also emits a diagnostic on stderr, even if Go wrote its details
only to stdout. Usage, capture setup, and abrupt termination can leave no
result and do not pass the gate. JSON mode forwards HUP, INT, and TERM to the
Mini job group and reports a signal death as `128 + signal`. Omit `--json` for
the original live output.

ACR owns the Mini account's `~/.local/state/acr-mini-go` directory. Its two
empty slot files are permanent lock targets. Do not remove or replace them,
even if a job only appears to be waiting. The same directory contains the
shared warm `go-build` cache, which Go keys by toolchain and build inputs.
To reclaim space, remove only that cache directory after all ACR Mini jobs
have drained. Mini's normal sweep manages the leased scratch and cold caches,
not the warm cache. For a new per-run cache, use `--cold-cache` before the
subcommand.

```sh
./scripts/mini-go.py --cold-cache test -race ./...
```

To check admission and cache routing without starting Go, run
`python3 -B scripts/test_mini_go.py`.

## Catalog search pages

The catalog package tests replay the committed search-page corpus. To explore
additional inputs on Mini, run one worker for 1,000 executions with the target's
fixed mutation seed. Go selects corpus entries based on elapsed time and its
fuzz cache, so the generated sequence can vary. Replay an individual failure
with the command Go prints for its saved input.

```sh
/usr/local/libexec/mini-job run -- go test -p 2 -timeout 40m \
  -run '^$' -fuzz '^FuzzSearchPage$' -fuzztime 1000x -parallel 1 ./internal/catalog
```

## Lanes

Each lane proves a different thing, and one never stands in for another.

| Lane | What runs | What it establishes |
| --- | --- | --- |
| Component | A package's own tests | Combinatorial edge cases, error shapes, parsers, and the transaction and rollback faults the journeys do not re-run |
| Composed, in process | `cmd/acr`'s `runWith` with the production `GitHubClient` over a fixture transport | The real parser, composition, resolver, adapters and transactional engine, end to end |
| Composed subprocess | The same `runWith` in a separate process, from a test entry point | Real file descriptors, argv, exit status and stream separation |
| Shipped binary | The compiled `cmd/acr` executable | What a user's shell gets, for local and offline behavior |

The composed-subprocess lane is **not** shipped-binary coverage. Routing the
shipped executable at a local fixture would need a test-only switch in
production code, so the binary's successful network path is left to the live
conformance work described under [Boundaries](#boundaries).

## The GitHub fixture

`cmd/acr/journey_github_test.go` implements the GitHub REST boundary as a
stateful server: releases, commits, tag refs, source tarballs, asset uploads
and asset downloads, each answering from one store that every later request
observes. Requests keep their production hostnames — `api.github.com`,
`uploads.github.com`, `codeload.github.com`,
`objects.githubusercontent.com` — and a transport routes those names to the
fixture, so the client still builds, authenticates, validates and
redirect-checks exactly the requests it builds against GitHub itself. An
endpoint the fixture does not implement fails the test rather than passing
quietly.

Source tarballs carry what GitHub actually serves: a leading
`pax_global_header` entry holding the commit, one real root directory, and
group permissions (`0664` / `0775`) that no publisher records. Package fixtures
are generated from text during setup; no binary archive is committed.

Where that shape came from, which parts were observed from a real GitHub
tarball and which were written from the API contract, which hash means what, and
how to refresh any of it are in
[`cmd/acr/fixture-provenance.md`](../cmd/acr/fixture-provenance.md).

State advances by running commands. A publish journey creates the release its
consumer then installs — nothing seeds the outcome it is supposed to prove.

## Command journey map

`TestCLIJourneyInventory` in `cmd/acr` runs one table of journeys and then
holds the result against `cli.Leaves()`, which enumerates the dispatch registry
`commandFor` accepts rather than the display order, so a command registered
without one is a leaf the gate demands a journey for. Root help enumerates the
same registry. Every executable leaf needs both a successful
outcome and a refusal, and a journey registers coverage only after asserting a
positive result — a locked dependency, a written artifact, an applied update, a
removed target, a converted package. A command name alone, a help-only test, or
an empty result registers nothing.

| Leaf | Journey | Proves |
| --- | --- | --- |
| `init` | `detection-override-repeat`, `pty-selection-and-reprompt` | Persisted selection, detection, dry run, repeat, real terminal answers |
| `install` | `latest-tag-and-commit`, `reconcile-and-repeat`, `subprocess-streams-and-exits` | Immutable locks for every policy, moved latest, preserved pins, exits 0–4 |
| `realize` | `native-layouts-and-subset` | Claude, Codex and Cursor outputs, companions, modes, hook registration, subset scoping |
| `list` | `mixed-dependencies` | Latest, pinned and held rows in both formats, with no network |
| `outdated` | `current-newer-and-pinned` | Checked-current versus genuinely newer, no lookup for a pin |
| `freshness run` | `policies-and-throttle` | Each policy's effect, the generated wrapper, and an injected clock crossing Window-1s and Window |
| `update` | `target-all-and-dry-run` | Predicted then applied moves, scoped to eligible rows |
| `resume` | `barrier-lifecycle` | A hold surviving reconcile and update, and the one command that ends it |
| `uninstall` | `sibling-last-and-repeat` | Pruned outputs, surviving sibling and operator files, offline last removal |
| `check` | `current-drift-and-repair` | Current, drifted and repaired, with the affected path named |
| `publish` | `consumer-roundtrip` | Real tagged Git to draft, upload, readback, publication, then a fresh consumer install |
| `migrate tessl` | `mapped-vendor-and-finalize` | Mapping, vendoring, coexistence, then finalization |
| `migrate tessl-plugin` | `convert-publish-consume` | Conversion without repository metadata, then publish and consume |
| `help` | `aliases-and-commands` | Every leaf reachable and documented, aliases identical, nothing written |
| `version` | `aliases-and-json` | A supplied identity reported in text and one JSON envelope |

`TestCLIJourneyInventory` runs the journeys and checks their outcomes against
the production command inventory. Each registered leaf must prove both a
successful outcome and a refusal. The test also checks for duplicate journey
names and journeys that reference unregistered commands.

## Boundaries

These are the things the deterministic suite does **not** establish. They are
recorded here rather than implied to be covered.

- **Live GitHub conformance.** Every remote journey answers from a fixture, and
  a fixture can agree with a mistaken model of the API. The shipped binary's
  successful network path is not exercised by any gate.
  [`manual-conformance.md`](manual-conformance.md) check 1 is the read-only
  procedure that covers it, run by hand on a stated cadence. Automating it as a
  scheduled workflow, and adding an opt-in publisher smoke against an owner
  sandbox repository, remain future scope; the publisher smoke writes, so it
  stays out until separately authorized.
- **Real agent behavior.** The journeys assert the bytes, modes and native
  configuration entries each adapter writes. They do not establish that Claude
  Code, Codex or Cursor loads a realized rule, discovers a skill, honors trust
  settings, or dispatches the session-start hook — a registered hook is not an
  executed one. [`manual-conformance.md`](manual-conformance.md) check 2 is the
  canary that observes it, per agent build: it installs the local
  [`canary-package/`](canary-package/) with no network and no publication, and
  `cmd/acr/canary_test.go` runs every phase of that recipe except starting the
  agents, so the manual half is the observation and not the setup.
- **Fixture provenance.** Response bodies were written from the API contract,
  not captured from a recorded exchange, so no deterministic test can notice a
  fixture that agrees with a mistaken model.
  [`cmd/acr/fixture-provenance.md`](../cmd/acr/fixture-provenance.md) separates
  the observed archive facts from the synthetic ones, names the fields that were
  not captured, and carries the refresh cadence and procedure.
- **Filesystem permission failures.** Refusals are proven for unreachable
  sources, tampered archives, edited outputs and malformed state. A
  non-writable destination as an unprivileged user is not yet a journey; the
  injected `os.ErrPermission` tests prove error propagation, not denial by the
  filesystem.

## Producer conversion boundary

`cmd/acr/producer_clean_test.go` checks exact shipped-binary output for removed agent options and for a refusal listing every unsupported file with its reason, in dry-run and apply mode. Text and JSON refusals leave the complete source tree unchanged. The deterministic publication/install/realization journey remains in the same suite. These tests execute no model CLI; manual migration runs outside ACR in the user's own sandbox.

### Tessl manifest reader contracts

Keep the consumer inventory and producer conversion readers separate. Inventory
needs to recognize installed evidence without requiring a publishable package.
Conversion must stop rather than silently drop an unknown field when
generating an ACR manifest for publication. This is the documented decision for
[#46](https://github.com/jbaruch/agentic-context-registry/issues/46).

- **Consumer inventory (`acr migrate tessl`).**
  [`migrate.LoadInstalls`](../internal/migrate/tessl.go) reads
  `.tessl-plugin/plugin.json` and `tile.json` under
  `.tessl/plugins/<workspace>/<package>/` through an `adapter.Snapshot` with
  directory support. It skips packages with neither manifest and reads project
  `tessl.json` for dependency identities and declared versions. The CLI uses a
  [project-confined `RootSnapshot`](../internal/migrateapp/service.go).
  JSON fields it does not model are ignored, but malformed JSON and
  incompatible types in decoded fields can fail inventory. Plugin `rules`
  and `skills` take a string or a list of paths. Tile declarations use named
  maps. If both manifests exist, inventory retains one-sided declarations and
  marks differing paths for the same artifact ID ambiguous, keeping the plugin
  path. See the [consumer fixtures](../internal/migrate/tessl_test.go).
- **Producer conversion (`acr migrate tessl-plugin`).**
  [`tesslplugin.ReadRoot`](../internal/tesslplugin/read.go) reads the same two
  filenames relative to one package `os.Root`. It keeps the decoded manifests
  separate, requires at least one, and rejects unknown fields, including in
  nested hook commands, with `unknown_field`. Both manifests accept strings,
  lists of paths, or named maps for rules and skills at decode time.
  [Conversion](../internal/tesslplugin/convert.go) rejects conflicting declared
  scalars or different expanded rule or skill path sets with
  `ambiguous_manifest` when both manifests exist. A stale tile missing a
  plugin rule can therefore pass consumer inventory and block producer
  conversion. See the [reader fixtures](../internal/tesslplugin/read_test.go)
  and [conversion fixtures](../internal/tesslplugin/convert_test.go).

Consumer inventory, producer conversion, and vendor synthesis accept flat
`{ "command": "..." }` entries only under `nativeHooks.cursor`, which requires that form. Consensus hooks
and Claude Code and Codex native hooks require a nested `hooks` array. An entry
combining the two forms fails on every surface.

### Check both readers when the Tessl schema changes

1. Review the changed field or value shape against both models above. Decide
   what inventory must use or may ignore, and what conversion must map or
   refuse. If artifact declarations change, also check
   [vendor manifest synthesis](../internal/tesslplugin/vendor.go), which reads
   installed packages separately from producer conversion.
2. Add or update cases in both suites in the same change. Use the same
   representative Tessl input and assert each reader's intended outcome,
   including the diagnostic when it refuses. For example, an unrecognized
   top-level metadata field such as `"mystery": true` is ignored by inventory
   and refused by conversion with `unknown_field`. Record any intentional
   difference in the tests or change description.
3. Run both suites from the repository root.

   ```shell
   go test ./internal/migrate ./internal/tesslplugin
   ```

### Historical migration test build gaps

Keep [`f8a7366`](https://github.com/jbaruch/agentic-context-registry/commit/f8a7366320829b67b3e7f1e510b869421a22dbad)
and [`e8884ae`](https://github.com/jbaruch/agentic-context-registry/commit/e8884aeeec984b08076f64f75f5479e00362d7fc)
as historical snapshots without rewriting history. At those commits,
`go test ./internal/migrateapp` fails to compile because
`reverify_cli_test.go` calls `NewApplication(nil)` without the required
version argument. Treat those revisions as untestable with that command
during a bisect. [`da941b0`](https://github.com/jbaruch/agentic-context-registry/commit/da941b0d47576524ad75df5029779fd55389b213)
supplied the missing argument, which the
[current tests](../internal/migrateapp/reverify_cli_test.go) still pass to
`NewApplication`.

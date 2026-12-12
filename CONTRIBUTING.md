# Contributing

Thank you for helping build Agentic Context Registry. The project welcomes careful human and AI-assisted contributions.

## Before you start

1. Search the [open issues](https://github.com/jbaruch/agentic-context-registry/issues) for existing work and dependencies.
2. For a substantial change without an issue, open one before implementing it.
3. If an issue is already assigned or has an active pull request, coordinate before starting competing work.
4. Right after cloning, and before starting an agent session, realize the generated agent files; `install` resolves the lock and realizes in one step:

   ```shell
   go run ./cmd/acr install
   ```

   `.agents/registry.lock` and the generated agent files are not committed; install and realize maintain them, so never restore, prune or commit them as cleanup. This repository ignores the lock on purpose, because `freshness: install` rewrites it at every session start; the [migration guide](docs/migration-guide.md)'s advice that consumers commit their lock still stands.

   A checkout realized while these files were still tracked must carry them across the pull once. Git deletes them otherwise, and realize then refuses the leftover generated files:

   ```shell
   state="$(mktemp "${TMPDIR:-/tmp}/acr-state.XXXXXX")"
   tar -cf "$state" .agents/registry.lock .claude/settings.json .codex/config.toml .cursor/hooks.json
   git restore -- .agents/registry.lock .claude/settings.json .codex/config.toml .cursor/hooks.json
   git pull --autostash
   tar -xf "$state"
   go run ./cmd/acr realize
   ```

5. Read `AGENTS.md` and the realized rules before editing.

## Use the contributor skills

After setup, run this command from the root of a dedicated contributor
checkout to make the [ACR contributor skills](README.md#contributor-skills)
available to that checkout's configured agents:

```shell
go run ./cmd/acr install file:.
```

`install` realizes the configured agents after it updates `agents.yaml` and the lock. Add `--lock-only` to stop before that and run `go run ./cmd/acr realize` yourself.

Repeat the command after editing a skill to refresh its lock and native
copies. Start a new agent session in this checkout to discover the skills.
They read the project's guidance from the checkout and do not replace
`AGENTS.md`, `CLAUDE.md`, or the required contribution policy. Do not commit
the local install's dependency or realization changes. To remove the local
package through ACR, run
`go run ./cmd/acr uninstall github:jbaruch/agentic-context-registry`.

## Development workflow

1. Fork the repository and create a focused branch named `<type>/<description>`, such as `feat/add-manifest-parser`.
2. Keep one logical change per commit. Use an imperative commit subject no longer than 72 characters.
3. Add outcome-based, deterministic tests for every shipped Go module.
4. Install Git and ensure `git` is on `PATH`; realization integration tests require it and never skip.
5. Install `jq` and ensure it is on `PATH`; the release workflow tests execute the workflow's own jq programs and never skip.
6. Ensure `python3` ≥ 3.9 is on `PATH` for hook translator execution tests; these tests never skip. Install Python 3.11 or later and the pinned development diagnostics in an isolated environment:

   ```shell
   ACR_DIAGNOSTICS_ENV="$(mktemp -d)"
   python3 -m venv "$ACR_DIAGNOSTICS_ENV"
   . "$ACR_DIAGNOSTICS_ENV/bin/activate"
   python3 -m pip install -r requirements-dev.txt
   ```

   Review the pins in `requirements-dev.txt` monthly and before each CLI release. Upgrade them in a focused change and rerun Pyright and the hook translator tests.
7. Install the pinned SBOM generator and ensure the directory `go install` writes to (`GOBIN`, otherwise `$(go env GOPATH)/bin`) is on `PATH`; the SBOM generation test consumes it from `PATH` instead of downloading it, refuses any other build of it, and never skips:

   ```shell
   go install github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0
   ```

8. Run the local diagnostics on every host. CI also requires them to pass before its test jobs.

   ```shell
   test -z "$(gofmt -l .)"
   go vet ./...
   pyright --project pyrightconfig.json --warnings
   ```

   On Mini, use the [shared capacity entrypoint](docs/testing.md#native-go-on-mini)
   for the full native race suite and CLI build:

   ```shell
   ./scripts/mini-go.py test -race ./...
   ./scripts/mini-go.py build ./cmd/acr
   ```

   On other hosts, run the race suite and CLI build directly:

   ```shell
   go test -race ./...
   go build ./cmd/acr
   ```

9. Update user-facing documentation when behavior changes.
10. Open a focused pull request and complete its contribution declaration.

Do not skip failing checks, disable tests, or mix unrelated formatting and functional changes.

## Pull requests

Pull request titles use this format:

```text
<type>(<scope>): <imperative summary>
```

Examples:

```text
feat(resolver): add immutable release pins
fix(realizer): preserve custom agent instructions
docs(contributing): clarify local checks
```

The pull request body must explain the motivation, summarize the change, describe verification, and disclose whether AI assistance was used. The human contributor owns the final review and submission.

## Security

Do not open a public issue for a suspected vulnerability. Use GitHub's private vulnerability reporting for this repository when available.

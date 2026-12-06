---
name: run-contribution-gates
description: Run the Agentic Context Registry local contribution gates before proposing a PR or when asked to verify a change.
---

# Run ACR Contribution Gates

Process steps in order. Do not skip ahead.

## Step 1 — Read the local gate contract

Use the Agentic Context Registry checkout root. Read **Development workflow** in `CONTRIBUTING.md` for prerequisites and exact commands. If this is not an ACR checkout, finish here. Otherwise proceed immediately to Step 2.

## Step 2 — Run the gates

Run the documented commands one at a time in their listed order: Go formatting, Go vet, Pyright, race tests, then CLI build. Inspect each result before running the next. For formatting, `gofmt -l .` must exit successfully and print no paths.

On Mini, run the race and build gates once each through `./scripts/mini-go.py --json test -race ./...` and `./scripts/mini-go.py --json build ./cmd/acr`. Keep `--json` on the timeout retry. Use the process status and the [JSON result](../../docs/testing.md#native-go-on-mini) from the same invocation. Read diagnostics from its `stderr` and `stdout` fields without parsing those strings for gate status. A missing result does not pass the gate. If no result was emitted, report the process failure and relay its stderr diagnostic as written.

If the race suite hits Go's default timeout, rerun the full suite once with the full Ubuntu test job's timeout from `.github/workflows/checks.yml`. Report both results. Do not advance past a failing gate. If a fix is authorized and in scope, apply it and restart at Step 2. Otherwise proceed to Step 3. If all gates pass, proceed immediately to Step 3.

## Step 3 — Report verification

Name the commands that passed. If a gate failed, name it, show the actionable diagnostic, and identify the gates not run. Do not propose the change as ready with any gate failing or unrun. Finish here.

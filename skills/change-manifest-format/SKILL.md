---
name: change-manifest-format
description: Update the ACR package manifest format when changing agent-plugin.yaml fields, validation semantics, or schema evolution in the ACR source repository.
---

# Change the ACR Package Manifest Format

Process steps in order. Do not skip ahead.

## Step 1 — Identify the affected contract

In the ACR checkout, read **Schema Evolution** in `docs/package-manifest.md`, `schemas/agent-plugin.schema.json`, and the affected loader and tests in `internal/manifest/`. Adding, removing, or changing a contract field increments `schemaVersion`. Preserve older schemas for actionable diagnostics. The package's semantic `version` is independent. Proceed immediately to Step 2.

## Step 2 — Update the contract surfaces

- Keep runtime acceptance and the JSON Schema aligned. Add tests for accepted input and for fail-closed diagnostics on unsupported versions or fields.
- Check `examples/minimal/agent-plugin.yaml` and `examples/complete/agent-plugin.yaml` against the new contract. Keep the minimal example minimal. Demonstrate the changed surface in the complete example when it can be represented there.
- Keep the root `agent-plugin.yaml` installable under the supported reader.
- Update `docs/package-manifest.md`. For a breaking change, add a migration note that identifies affected manifests, expected diagnostics, and the steps to move to a supported format.

Proceed immediately to Step 3.

## Step 3 — Verify contract agreement

Run `go test ./internal/manifest`. Use `go run ./cmd/acr validate` on the root and each example package directory. Report any disagreement between the schema, loader, examples, and docs. Finish here.

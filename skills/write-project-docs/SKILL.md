---
name: write-project-docs
description: Write or revise the Agentic Context Registry README, CLI examples, or project docs in the repository's voice.
---

# Write ACR Project Docs

Process steps in order. Do not skip ahead.

## Step 1 — Find the source of truth

From the ACR checkout root, follow the README's **Read more** links to the page that owns the behavior. Use `docs/cli.md` for command forms and output, `docs/package-manifest.md` for package fields, or `docs/realization.md` for disk writes and ownership. Check the relevant implementation or tests when behavior changes. Proceed immediately to Step 2.

## Step 2 — Match the project voice

- Lead with the user's goal and what `acr` does. Use short, active sentences and name the command, path, or state affected.
- Distinguish what a command plans from what it writes. For a refusal, give the trigger, exit or diagnostic when established, and the next action.
- Keep the README an entry point. Link to the owning reference instead of copying its contract.
- For a tested CLI transcript, match adjoining `console` examples with a fixture, exit status, and observed stdout. Use `shell non-executable` for an illustrative ACR command with placeholders.

Proceed immediately to Step 3.

## Step 3 — Check documentation evidence

Run `go test ./cmd/acr -run TestDocumentedCommands` for changed CLI examples. Run `go test ./internal/release -run TestDocumentationRelativeLinksAndAnchorsResolve` for links in the README and `docs/`. Check links outside that harness directly. Report the checks run. Finish here.

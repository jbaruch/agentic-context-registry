# Agent Contribution Requirements

Right after cloning, and before starting an agent session, install the dependencies and realize the generated agent files from the repository root (`acr install` does both; `acr realize` alone only rebuilds from an existing lock):

```shell
go run ./cmd/acr install
```

If you do not own this repository, read and follow `CONTRIBUTING.md` before making a substantive change, and preserve existing project and agent instructions when realizing generated context. `.agents/registry.lock` and the generated agent files, including `AGENTS.md` and `CLAUDE.md`, are not committed; install and realize maintain them, so never restore, prune or commit them as cleanup. Edit project instructions in `AGENTS.source.md`.

## Agent parity

- Every ACR feature, fix, and diagnostic works on every adapter under
  `internal/adapter/`: Claude Code, Codex, Cursor, Antigravity, Grok, and
  Copilot.
- Refuse an agent only when its current official docs or source show it cannot
  express the feature, and cite that evidence in the PR. "No current consumer
  selects it" is not a reason, and adapter parity is not YAGNI.
- Tests and docs cover each adapter the change touches.
- Reviewers treat a missing adapter as a blocker.

## Author or audit an ACR plugin

When asked to create an ACR plugin from an existing repository, or assess whether
that repository is compliant, read [Plugin authoring](docs/plugin-authoring.md).
Use the [manifest contract](docs/package-manifest.md),
[schema](schemas/agent-plugin.schema.json), and
[examples](examples/complete/agent-plugin.yaml) as the source requirements.

- Audit read-only by default; create or edit files only when requested. Preserve
  existing instructions, source content, and application structure.
- Identify the package root and check `agent-plugin.yaml`, identity, version,
  declared paths, artifact shapes, activation policies, and hook events. Folder
  names such as `rules/` and `skills/` are conventions, not validity requirements.
- Check complete skill support files, references, and distribution inventory.
  Separate authored package content from consumer `agents.yaml`, lockfiles, and
  generated native output.
- Distinguish local validity, GitHub publish/install readiness, and adapter/runtime
  verification. A nested manifest alone does not enable subdirectory installation.
  Check CLI availability before using `acr validate`.
- Return the guide's [compliance report](docs/plugin-authoring.md#compliance-report)
  with passed, failed, and not-checked criteria. Every failure needs a concrete
  path or manifest field, the reason, and the smallest suggested fix.

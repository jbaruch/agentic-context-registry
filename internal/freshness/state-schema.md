# Freshness state schema

`internal/freshness` owns and writes the per-machine throttle record. The session-start freshness runner reads and rewrites it; `ReadState` is the read-only status-display seam and never migrates it.

Schema version 2 is one JSON object with fields in this order:

- `schemaVersion`: integer `2`.
- `project`: `sha256:` plus the canonical project identity digest.
- `lastCheckedAt`: an RFC 3339 UTC timestamp.
- `lastPolicy`: `outdated` or `install`.
- `lastOutcome`: `ok`, `offline`, `auth`, `failed`, or `conflict`.
- `configurationFailed`: true when local configuration prevented execution, omitted otherwise.

Version 1 lacks the local-failure indicator. The runner honors its timestamp and retries an ambiguous `failed` once when configuration parses. The next attempt writes version 2. Missing, corrupt, invalid and unsupported records supply no prior state.

The session hook owns one transient result at `freshness/delivery-v4/<key>/notice`. The key hashes the canonical project path and policy arguments separated by NUL. The worker locks the regular file `worker.lock` for its lifetime. The check inherits neither the lock nor the private pipe that signals worker exit.

The worker atomically replaces `notice` with a JSON object containing `schema_version: 4` and a nonempty string `message`. Silent checks and standalone busy notices write nothing. The hook ignores other delivery directories, malformed records and unknown versions.

The hook holds `notice.lock` while it prints a result, flushes stdout and removes the file. The worker holds the same lock while it replaces the file. If output fails or the host kills the hook, the file stays for the next session. A worker that cannot use its state writes one byte to the private pipe, and the waiting hook reports it. Results found at startup are labelled as earlier checks.

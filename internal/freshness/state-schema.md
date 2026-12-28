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

The session hook owns `freshness/delivery-v1/<key>/notice`. The UTF-8 JSON object contains integer `schema_version: 1` and a nonempty `message` string. The hook wraps that message in the native session-start response on delivery. It discards malformed and unsupported records and checks again. The key hashes the canonical project path and policy arguments separated by NUL. The hook locks the private directory during execution and delivery. A completed notice that misses the deadline is replaced atomically and consumed on the next invocation with the same key. Healthy checks leave no notice.

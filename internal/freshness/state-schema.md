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

The session hook owns one transient JSON record at `freshness/delivery-v2/<key>/notice`. The key hashes the canonical project path and policy arguments separated by NUL. Version 2 uses a separate directory because a version 1 worker could hold its directory lock indefinitely.

- An active check writes `schema_version: 2`, its supervisor's `pid`, and its monotonic `start` time in nanoseconds. A short directory lock serializes claims and publication. A dead holder or a claim at least 60 seconds old can be replaced. Only the current holder may publish or remove its record.
- A completed check removes its claim. If the session has already started, the hook atomically replaces the claim with a nonempty `message` for the next session. A failure or a read-only outdated notice also includes `inputs`, an ordered pair for `agents.yaml` and `.agents/registry.lock`. Each entry contains the device, inode, mode, size, nanosecond modification time and nanosecond change time of the directory entry itself, or its `lstat` error number if unavailable.
- The next session consumes a valid notice once. Changed inputs, malformed data and unknown schemas cause a fresh check. Successful change notices survive the install's own writes. Healthy checks leave no record.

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

- An active check writes `schema_version: 2`, its supervisor's `pid`, and its monotonic `start` time in nanoseconds. A short directory lock serializes claims and publication. A dead holder can be replaced immediately. A live claim expires when both the file modification time and the recorded start are at least 60 seconds old on their respective wall and uptime clocks. If uptime has gone backwards since the claim was written, the wall-time deadline alone applies because the recorded PID can belong to a new process after reboot. A future modification time keeps a live claim active. The uptime clock pauses during system sleep, so waking a laptop cannot expire an ongoing check. Only the current holder may publish or remove its record.
- A completed check removes its claim if its result was silent or delivered to the host. Otherwise it atomically replaces the claim with a `schema_version: 3` notice containing the nonempty `message`.
- The next worker delivers a saved message from version 2 or 3 as an earlier check’s result. After a successful write it replaces the notice with its claim, runs the current check, and saves any new message. A closed pipe during replay leaves the earlier notice available for retry. A standalone busy notice, malformed record or unknown version does not prevent a new check.

Version 2 worker claims keep their original format. Current writers read `start` from the kernel uptime clock (`CLOCK_UPTIME_RAW` on macOS and `CLOCK_MONOTONIC` on Linux). An older Apple Python 3.9 writer could have recorded process-relative uptime. Its file modification time still protects a recent claim. The stored `pid` and `start` identify the publishing worker in either case.

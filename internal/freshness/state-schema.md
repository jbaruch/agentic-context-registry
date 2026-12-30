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
- A completed check removes its claim. If the session has already started, the hook atomically replaces the claim with a `schema_version: 3` notice and a nonempty `message` for the next session. A failure or a read-only outdated notice also includes `inputs`, an ordered list for `agents.yaml`, the `.agents` directory mode, and `.agents/registry.lock`. An unavailable directory is represented by its error number. A missing or refused directory has a null lock entry. Each file entry contains the device, inode, mode, size, nanosecond modification time and nanosecond change time of the directory entry itself, or its `lstat` error number if unavailable.
- A cancelled install fingerprints the state it leaves behind so a lock update made during the install preserves its recovery advice. The next session consumes a valid notice once. Changed inputs, malformed data and unknown schemas cause a fresh invocation subject to the normal throttle. When inputs changed after an outdated or resumable-hold finding, the hook passes `ACR_FRESHNESS_STALE_UPDATE=1` to the runner for this invocation. A throttled successful outcome offers one project-scoped `acr outdated` command. A new check returns its own findings. Contention leaves the deferred finding available for the next session. Successful change notices survive the install's own writes. Healthy checks and successful invocations that report only lock contention leave no record. An older pending busy notice causes a new check.

Version 2 worker claims keep their original format. Current writers read `start` from the kernel uptime clock (`CLOCK_UPTIME_RAW` on macOS and `CLOCK_MONOTONIC` on Linux). An older Apple Python 3.9 writer could have recorded process-relative uptime. Its file modification time still protects a recent claim. The stored `pid` and `start` identify the publishing worker in either case. Version 2 completed failures have only size and modification time, and older successful outdated notices lack fingerprints. The hook runs the check again because those records cannot detect a permissions or symlink repair. A completed successful install still describes actions already taken and can be delivered from either notice version.

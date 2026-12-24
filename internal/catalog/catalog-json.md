# Catalog snapshot (catalog.json, schema 1)

Owner: `internal/catalog`, run by `cmd/acr-catalog` (added later in this
stack). The crawler is the only writer and the only migrator. Readers are the
next crawl and the website search. Install, update, verification, freshness
and realization never read this file or contact its host.

The snapshot is one UTF-8 JSON document of at most 500,000 bytes, including
the trailing newline. There is no other state: no leads, consumer graph,
cursors, archive cache or history.

It is written in one canonical form: compact JSON with fields in the order
below, no HTML or other optional escaping, and exactly one trailing newline.
Readers accept only that form, so a case-variant or duplicate key, an extra
array element, or a `null` or missing field is corrupt.

| Field | Contract |
| --- | --- |
| `schema_version` | Integer `1`. Any other value is unsupported. |
| `generated_at` | Whole-second UTC RFC 3339 time of the pass, such as `2026-12-24T03:17:00Z`. |
| `partial` | Required boolean. True when the pass skipped work, deferred an inconclusive read, read truncated or incomplete search results, or omitted rows to fit the size limit. |
| `plugins` | Array of plugin rows sorted by `source`, unique. May be empty. |

Each plugin row is one fully verified latest stable GitHub Release. The
document `schema_version` fixes the shape of every row. An artifact ID is
lowercase ASCII letters and digits in hyphen-separated words, starting with a
letter.

| Field | Contract |
| --- | --- |
| `source` | Canonical `github:owner/repo` or `github:owner/repo#slug`. |
| `repository_id` | GitHub repository ID as a decimal string of 1 to 19 digits with no leading zero. Detects moves and name reuse. |
| `version` | SemVer 2.0 from the verified `agent-plugin.yaml`. |
| `tag` | Release tag naming `version`, with at most one leading `v`. |
| `commit` | 40 lowercase hex characters the tag resolved to. |
| `checked_at` | Whole-second UTC RFC 3339 time ending in `Z` of the last successful full verification, not after `generated_at`. Light checks never advance it. |
| `description` | Optional non-empty plain text, at most 512 characters, whitespace collapsed. Omitted when it holds control or format characters, a suspected credential or a local path. |
| `os` | Optional sorted non-empty list of unique `darwin`, `linux`, `windows`. Absent means unrestricted. |
| `skills`, `rules`, `scripts` | Required sorted lists of unique artifact IDs. Empty means none. |
| `hooks` | Required list of unique `[id, event]` pairs of exactly two strings, sorted by ID then event. The ID is an artifact ID; the event is one of `post-tool-use`, `pre-tool-use`, `session-end`, `session-start`, `stop`, `user-prompt-submit`. Empty means none. |

Unknown fields are invalid. Every read and write validates types, bounds,
dates, ordering, uniqueness, source grammar, SemVer and the tag–version match.
A missing, corrupt or unsupported snapshot is unavailable: the crawler stops
without writing, the live site stays published, and only an explicit
`acr-catalog -bootstrap` (added with the command) rebuilds from empty within
the normal pass limits.

Lifecycle per pass:

- A row is fully verified on first listing, when its tag or commit changes,
  and when `checked_at` is five days old. Otherwise a light check confirms
  identity, the default-branch manifest, the latest release and its tag.
- Confirmed nonpublic, missing (two 404s), moved or reused repositories,
  withdrawn manifest paths, absent releases or tags and definitive
  validation failures remove the row. Inconclusive reads keep it unchanged.
- Rows reach expiry seven days after `checked_at` and are not published.
- Packing keeps surviving rows first, then new rows, each in source order, and
  skips whole rows that do not fit. Omitted rows return only by rediscovery.

To change the shape, bump `schema_version`, ship readers of both versions
first, migrate through the crawler, then retire the old reader.

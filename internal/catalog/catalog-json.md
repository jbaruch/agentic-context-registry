# Catalog snapshot (catalog.json, schema 1)

Owner: `internal/catalog`, run by `cmd/acr-catalog`. The crawler is the only
writer and the only migrator, and its next pass reads the file back. A display
reader, such as the website's search (`website/catalog.js`), may read it under
the lighter checks below. Install, update, verification, freshness and
realization never read this file or contact its host.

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
| `partial` | Required boolean. True when the pass skipped work, deferred an inconclusive read, read truncated or incomplete search results, or omitted rows to fit the size limit. Each pass reports only its own work. Previously omitted rows stay unlisted until rediscovered and verified. |
| `plugins` | Array of plugin rows sorted by `source`, unique. May be empty. |

Each plugin row is one fully verified latest stable GitHub Release. An
artifact ID is lowercase ASCII letters and digits in hyphen-separated words,
starting with a letter.

| Field | Contract |
| --- | --- |
| `schema_version` | Integer `1`, equal to the document version. |
| `source` | Canonical `github:owner/repo` or `github:owner/repo#slug`, with a repository name of at most 100 characters. |
| `repository_id` | GitHub repository ID as a decimal string of 1 to 19 digits with no leading zero. Detects moves and name reuse. |
| `stars` | Required integer from 0 through 9,007,199,254,740,991 (the largest safe integer in JavaScript). All plugins in a repository share its GitHub star count. |
| `version` | SemVer 2.0 from the verified `agent-plugin.yaml`. |
| `tag` | Release tag naming `version`, with at most one leading `v`. |
| `commit` | 40 lowercase hex characters the tag resolved to. |
| `checked_at` | Whole-second UTC RFC 3339 time ending in `Z` of the last successful full verification, not after `generated_at`. Light checks never advance it. |
| `description` | Optional non-empty plain text, at most 512 characters, whitespace collapsed. Omitted when it holds control or format characters, a suspected credential or a local path. |
| `os` | Optional sorted non-empty list of unique `darwin`, `linux`, `windows`. Absent means unrestricted. |
| `skills`, `rules`, `scripts` | Required sorted lists of unique artifact IDs. Empty means none. |
| `hooks` | Required list of unique `[id, event]` pairs of exactly two strings, sorted by ID then event. The ID is an artifact ID; the event is one of `post-tool-use`, `pre-tool-use`, `session-end`, `session-start`, `stop`, `user-prompt-submit`. Empty means none. |

Unknown fields are invalid. Every Go read and write validates types, bounds,
dates, ordering, uniqueness, source grammar, SemVer and the tag–version match.
A missing, corrupt or unsupported snapshot is unavailable: the crawler stops
without writing, the live site stays published, and the operator repairs or
restores the file. Only an explicit `acr-catalog -bootstrap` rebuilds from
empty within the normal pass limits.

A display reader is exempt from that full validation, because only the
crawler publishes the file and it validates before writing. The display reader
must still:

- treat a document that is not JSON, or whose document or any row
  `schema_version` is not `1`, as unavailable;
- reject the document if any row lacks a non-negative safe integer `stars`;
- check `source` and `commit` against the grammar above before putting them in
  a link or command, and leave out a row that fails;
- render descriptions and every other string as untrusted text, never as HTML.
  The filter above is defence in depth, not sanitization.

Set `ACR_CATALOG_TOKEN` to a read-only token for a GitHub App
installation or a fine-grained token with read access to public repositories.
A personal token shares quota with other tools on the same account. When using
an installation token in Actions, bind `GITHUB_TOKEN` to `${{ github.token }}` so
the crawler can reject the job token.

The pass uses GitHub's latest remaining count above the reserve, subject to the
opening allowance, the 400-call cap and the 11-minute deadline. It spreads the
remaining count over the time to the reset, so it slows down while other tools
spend the quota. A run-out estimate raises an alert. It includes other tools'
activity, can overstate usage after a burst and never stops a pass.

The pass report's `core.used` includes account-wide usage in the current
quota window. `requests.core` counts attempts, including transport failures.
After a core request without valid quota headers, the report omits usage and
projection counts and prints `core.run_out=unavailable` until GitHub confirms
usage again. The same report includes the independent minute-long code-search
window under `code_search.*`. Its projection uses the last confirmed search
reading and includes other usage by the same account.
The first page in each window establishes a baseline. Later pages measure
calls per second since that observation. Before two page observations, the
estimate uses the window average if GitHub reports multiple calls.
After the search window expires, one probe can refresh the core quota and the
search allowance. The probe reports core usage from its headers. Search usage
and projections require search response headers from the current window. Until
then, the report prints `code_search.run_out=unavailable`.

## First publication

The Website workflow passes the snapshot from `https://context.supply/catalog.json`
as `-prior`. Only an HTTP 404 selects `-bootstrap`. A failed fetch, invalid
prior or failed crawl stops the scheduled deployment. An empty result replaces
the prior. An inconclusive check keeps its row and `checked_at`, so the row still
expires seven days after it was verified. Site-only deployments run
`acr-catalog -check FILE` before carrying forward the published bytes. See the
[publishing instructions](../../website/development.md#publishing).

## Lifecycle per pass

- Listed sources are checked, due full checks oldest first, then the rest in
  a daily rotation, as many as the pass allows. A light check confirms public
  identity, the same repository ID, the default-branch manifest, and the
  latest release and its tag. Each pass applies the latest valid public
  repository `stargazers_count` to every row with that repository ID, even
  when the pass skips or defers a plugin check. A missing or invalid count
  defers the check and preserves the prior count until a valid read.
  Light checks never advance `checked_at`.
- While verification capacity remains, code search for producer manifests
  and consumer `agents.yaml` dependencies supplies new sources. A new source
  is listed only after full verification.
- A row is fully verified when its tag or commit changes and when
  `checked_at` is five days old: the release archive at the tag's commit
  must pass the same verification as an install.
- Confirmed nonpublic, missing (two 404s), moved or reused repositories,
  withdrawn manifest paths, absent releases or tags and definitive
  validation failures remove the row. A changed repository ID ends the check for that
  source. Its replacement can enter only through later discovery and full
  verification as a new source. Inconclusive reads of the listed repository
  preserve its release data and verification time.
- Rows reach expiry seven days after `checked_at` and are not published.
- Packing keeps surviving rows first, then new rows, each in source order,
  and skips whole rows that do not fit.
- A pass that leaves a listed row unchecked, skips discovery, defers an
  inconclusive read, reads truncated or incomplete search results or omits
  rows is partial.

To change the shape, bump `schema_version`, ship readers of both versions
first, migrate through the crawler, then retire the old reader.

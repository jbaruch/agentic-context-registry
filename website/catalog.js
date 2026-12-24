// Reader for catalog.json schema 1 (internal/catalog/catalog-json.md). The
// crawler writes the document; this file applies the same checks and accepts
// only its canonical bytes, so a corrupt or unsupported snapshot is unavailable.

export const maxBytes = 500_000
export const staleAfterMs = 48 * 3_600_000
export const expiredAfterMs = 7 * 24 * 3_600_000
export const types = ['skills', 'rules', 'scripts', 'hooks']

/**
 * @typedef {{
 *   schema_version: 1, source: string, repository_id: string, version: string, tag: string,
 *   commit: string, checked_at: string, description?: string, os?: string[],
 *   skills: string[], rules: string[], scripts: string[], hooks: [string, string][],
 * }} Plugin
 * @typedef {{ schema_version: 1, generated_at: string, partial: boolean, plugins: Plugin[] }} Catalog
 */

const events = ['post-tool-use', 'pre-tool-use', 'session-end', 'session-start', 'stop', 'user-prompt-submit']
const systems = ['darwin', 'linux', 'windows']
const time = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/
const id = /^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$/
// internal/packageref/source.go: GitHubRepositoryPattern and GitHubPluginSlugPattern.
const source = /^github:[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?\/[a-z0-9](?:[a-z0-9._-]*[a-z0-9])?(?:#[a-z][a-z0-9]*(?:-[a-z0-9]+)*)?$/
const semver = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$/
// Go's unicode.IsSpace, which strings.Fields and strings.TrimSpace use.
const space = '[\\t\\n\\v\\f\\r \\u0085\\u00a0\\u1680\\u2000-\\u200a\\u2028\\u2029\\u202f\\u205f\\u3000]'
// Go's unsafeDescription in internal/catalog. RE2's (?i) folds ASCII letters
// by Unicode simple folding, which adds ſ to s and the Kelvin sign to k, while
// its \b and \s stay ASCII. JavaScript's i and u flags fold differently, so the
// letters are spelled out and the pattern runs without flags.
/** @param {string} letters */
const fold = letters => [...letters].map(c => c + c.toUpperCase() + ({ k: '\\u212a', s: '\\u017f' }[c] ?? '')).join('')
/** @param {string} word */
const any = word => [...word].map(c => /[a-z]/.test(c) ? `[${fold(c)}]` : c).join('')
const letter = fold('abcdefghijklmnopqrstuvwxyz')
const unsafe = new RegExp([
  `${any('gh')}[${fold('opsur')}]_[0-9${letter}]{20,}`, any('github_pat_'), `${any('xox')}[${fold('abprs')}]-`,
  `\\b${any('akia')}[0-9${letter}]{12,}`, `-----${any('begin')}`, `\\b${any('sk')}-[0-9${letter}_-]{16,}`,
  `(?:^|[\\t\\n\\f\\r "'(=])(?:/${any('users')}/|/${any('home')}/|/${any('root')}/|~/|[${letter}]:\\\\)`,
].join('|'))

/** @param {unknown} value @returns {value is Record<string, unknown>} */
function isObject(value) {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

/** @param {unknown} value */
function parseTime(value) {
  if (typeof value !== 'string' || !time.test(value)) return NaN
  const ms = Date.parse(value)
  return Number.isNaN(ms) || new Date(ms).toISOString().slice(0, 19) + 'Z' !== value ? NaN : ms
}

/** @param {unknown} value @param {(item: string) => boolean} valid */
function sortedUnique(value, valid) {
  return Array.isArray(value) && value.every((item, i) =>
    typeof item === 'string' && valid(item) && (i === 0 || value[i - 1] < item))
}

/** @param {unknown} value */
function isHooks(value) {
  if (!Array.isArray(value)) return false
  return value.every((pair, i) => {
    if (!Array.isArray(pair) || pair.length !== 2 || typeof pair[0] !== 'string' || !id.test(pair[0]) || !events.includes(pair[1])) return false
    if (i === 0) return true
    const [before, event] = value[i - 1]
    return before < pair[0] || (before === pair[0] && event < pair[1])
  })
}

/**
 * Mirrors SafeDescription in internal/catalog: whitespace collapsed, at most
 * 512 code points, and empty when it holds controls, format characters,
 * replacement or unpaired surrogate characters, credentials or local paths.
 * @param {string} text
 */
export function safeDescription(text) {
  text = text.split(new RegExp(space + '+', 'u')).filter(Boolean).join(' ')
  if (unsafe.test(text) || /[\p{Cc}\p{Cf}\p{Cs}\ufffd]/u.test(text)) return ''
  const points = [...text]
  if (points.length > 512) text = points.slice(0, 512).join('').replace(new RegExp(`^${space}+|${space}+$`, 'gu'), '')
  return text
}

/** @param {unknown} row @param {number} generated */
function validPlugin(row, generated) {
  if (!isObject(row) || row.schema_version !== 1) return false
  const { repository_id: repo, version, tag, commit, description, os } = row
  return typeof row.source === 'string' && source.test(row.source) &&
    typeof repo === 'string' && /^[1-9][0-9]{0,18}$/.test(repo) &&
    typeof version === 'string' && semver.test(version) &&
    (tag === version || tag === 'v' + version) &&
    typeof commit === 'string' && /^[0-9a-f]{40}$/.test(commit) &&
    parseTime(row.checked_at) <= generated &&
    (description === undefined || (typeof description === 'string' && safeDescription(description) === description)) &&
    (os === undefined || sortedUnique(os, item => systems.includes(item))) &&
    sortedUnique(row.skills, item => id.test(item)) && sortedUnique(row.rules, item => id.test(item)) &&
    sortedUnique(row.scripts, item => id.test(item)) && isHooks(row.hooks)
}

/**
 * The bytes internal/catalog Encode writes: compact JSON in struct field
 * order, description and os omitted when empty, U+2028 and U+2029 escaped,
 * no HTML escaping and one trailing newline.
 * @param {Catalog} catalog validated
 */
function encode(catalog) {
  const plugins = catalog.plugins.map(row => ({
    schema_version: row.schema_version, source: row.source, repository_id: row.repository_id, version: row.version, tag: row.tag,
    commit: row.commit, checked_at: row.checked_at,
    ...(row.description ? { description: row.description } : {}),
    ...(row.os?.length ? { os: row.os } : {}),
    skills: row.skills, rules: row.rules, scripts: row.scripts, hooks: row.hooks,
  }))
  const document = { schema_version: catalog.schema_version, generated_at: catalog.generated_at, partial: catalog.partial, plugins }
  return JSON.stringify(document).replace(/[\u2028\u2029]/g, c => '\\u' + c.charCodeAt(0).toString(16)) + '\n'
}

/**
 * Returns the catalog, or null when the bytes are missing, corrupt,
 * unsupported or not in the canonical form the crawler writes.
 * @param {Uint8Array} bytes
 * @returns {Catalog | null}
 */
export function parseCatalog(bytes) {
  if (bytes.length > maxBytes) return null
  /** @type {string} */
  let text
  /** @type {unknown} */
  let data
  try {
    text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(bytes)
  } catch (error) {
    if (error instanceof TypeError) return null // malformed UTF-8
    throw error
  }
  try {
    data = JSON.parse(text)
  } catch (error) {
    if (error instanceof SyntaxError) return null
    throw error
  }
  if (!isObject(data)) return null
  const { schema_version: version, partial, plugins } = data
  const generated = parseTime(data.generated_at)
  if (version !== 1 || Number.isNaN(generated) || typeof partial !== 'boolean' || !Array.isArray(plugins)) return null
  if (!plugins.every((row, i) => validPlugin(row, generated) && (i === 0 || plugins[i - 1].source < row.source))) return null
  const catalog = /** @type {Catalog} */ (data)
  return encode(catalog) === text ? catalog : null
}

/**
 * Splits a source into owner, repository and selector.
 * @param {string} source validated canonical source
 */
export function parts(source) {
  const [path, slug] = source.slice('github:'.length).split('#')
  const [org, repo] = path.split('/')
  return { owner: org, repo, slug }
}

/** @param {Plugin} plugin */
export function treeURL(plugin) {
  const { owner: org, repo, slug } = parts(plugin.source)
  return `https://github.com/${org}/${repo}/tree/${plugin.commit}` + (slug ? `/plugins/${slug}` : '')
}

/** @param {Plugin} plugin */
export function installCommand(plugin) {
  return `acr install '${plugin.source}@${plugin.commit}'`
}

/**
 * Rows fully checked less than seven days ago, and how many were hidden.
 * @param {Catalog} catalog
 * @param {number} now
 */
export function visibleRows(catalog, now) {
  const rows = catalog.plugins.filter(row => now - Date.parse(row.checked_at) < expiredAfterMs)
  return { rows, hidden: catalog.plugins.length - rows.length }
}

/** @param {Catalog} catalog @param {number} now */
export function isStale(catalog, now) {
  return now - Date.parse(catalog.generated_at) > staleAfterMs
}

/**
 * @param {Plugin[]} rows
 * @param {string} query
 * @param {string} type one of `types`, or empty for any
 */
export function search(rows, query, type) {
  const terms = query.toLowerCase().split(/\s+/).filter(Boolean)
  return rows.filter(row => {
    if (type && !(/** @type {Record<string, unknown[]>} */ (/** @type {unknown} */ (row))[type]).length) return false
    const { owner: org, repo, slug } = parts(row.source)
    const text = [org, repo, org + '/' + repo, slug ?? '', row.description ?? ''].join('\n').toLowerCase()
    return terms.every(term => text.includes(term))
  })
}

/**
 * Whole hours or days since a timestamp, in words.
 * @param {string} iso
 * @param {number} now
 */
export function age(iso, now) {
  const hours = Math.max(0, Math.floor((now - Date.parse(iso)) / 3_600_000))
  if (hours < 1) return 'less than an hour ago'
  if (hours < 48) return hours + (hours === 1 ? ' hour ago' : ' hours ago')
  const days = Math.floor(hours / 24)
  return days + ' days ago'
}

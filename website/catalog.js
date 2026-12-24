// Reader for catalog.json schema 1. The crawler writes the document; this file
// applies the same checks so a corrupt or unsupported snapshot is unavailable.

export const maxBytes = 500_000
export const staleAfterMs = 48 * 3_600_000
export const expiredAfterMs = 7 * 24 * 3_600_000
export const types = ['skills', 'rules', 'scripts', 'hooks']

/**
 * @typedef {{
 *   source: string, repository_id: string, version: string, tag: string,
 *   commit: string, checked_at: string, description?: string, os?: string[],
 *   skills: string[], rules: string[], scripts: string[], hooks: [string, string][],
 * }} Plugin
 * @typedef {{ schema_version: 1, generated_at: string, partial: boolean, plugins: Plugin[] }} Catalog
 */

const documentKeys = ['schema_version', 'generated_at', 'partial', 'plugins']
const required = ['source', 'repository_id', 'version', 'tag', 'commit', 'checked_at', 'skills', 'rules', 'scripts', 'hooks']
const optional = ['description', 'os']
const events = ['post-tool-use', 'pre-tool-use', 'session-end', 'session-start', 'stop', 'user-prompt-submit']
const systems = ['darwin', 'linux', 'windows']
const time = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/
const id = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/
const owner = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$/
const name = /^[A-Za-z0-9._-]{1,100}$/
const semver = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$/

/** @param {unknown} value @returns {value is Record<string, unknown>} */
function isObject(value) {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

/** @param {string} value */
function parseTime(value) {
  if (!time.test(value)) return NaN
  const ms = Date.parse(value)
  return Number.isNaN(ms) || new Date(ms).toISOString().slice(0, 19) + 'Z' !== value ? NaN : ms
}

/** @param {unknown} value */
function isStrings(value) {
  return Array.isArray(value) && value.every(item => typeof item === 'string')
}

/** @param {string[]} list */
function sortedUnique(list) {
  return list.every((item, i) => i === 0 || list[i - 1] < item)
}

/** @param {unknown} value */
function isIds(value) {
  return isStrings(value) && sortedUnique(/** @type {string[]} */ (value)) &&
    /** @type {string[]} */ (value).every(item => id.test(item))
}

/** @param {unknown} value */
function isHooks(value) {
  if (!Array.isArray(value)) return false
  return value.every((pair, i) => {
    if (!isStrings(pair) || pair.length !== 2 || !id.test(pair[0]) || !events.includes(pair[1])) return false
    if (i === 0) return true
    const [before, event] = value[i - 1]
    return before < pair[0] || (before === pair[0] && event < pair[1])
  })
}

/** @param {string} source */
function validSource(source) {
  const match = /^github:([^/#]+)\/([^/#]+)(?:#([^/#]+))?$/.exec(source)
  if (!match) return false
  const [, org, repo, slug] = match
  const dots = (/** @type {string} */ part) => part === '.' || part === '..'
  return owner.test(org) && name.test(repo) && !dots(repo) &&
    (slug === undefined || (name.test(slug) && !dots(slug)))
}

/** @param {unknown} row @param {number} generated */
function validPlugin(row, generated) {
  if (!isObject(row)) return false
  const keys = Object.keys(row)
  if (!required.every(key => keys.includes(key)) || !keys.every(key => required.includes(key) || optional.includes(key))) return false
  const { source, repository_id: repo, version, tag, commit, checked_at: checked, description, os, hooks } = row
  if (typeof source !== 'string' || !validSource(source)) return false
  if (typeof repo !== 'string' || !/^[1-9]\d{0,18}$/.test(repo)) return false
  if (typeof version !== 'string' || !semver.test(version)) return false
  if (typeof tag !== 'string' || (tag !== version && tag !== 'v' + version)) return false
  if (typeof commit !== 'string' || !/^[0-9a-f]{40}$/.test(commit)) return false
  if (typeof checked !== 'string' || !(parseTime(checked) <= generated)) return false
  if (description !== undefined) {
    if (typeof description !== 'string' || description === '' || [...description].length > 512) return false
    if (/[\p{C}\p{Z}]/u.test(description.replaceAll(' ', '')) || /^ | $|  /.test(description)) return false
  }
  if (os !== undefined && !(isStrings(os) && os.length > 0 && sortedUnique(os) && os.every(item => systems.includes(item)))) return false
  return isIds(row.skills) && isIds(row.rules) && isIds(row.scripts) && isHooks(hooks)
}

/**
 * Returns the catalog, or null when the text is missing, corrupt or unsupported.
 * @param {string} text
 * @returns {Catalog | null}
 */
export function parseCatalog(text) {
  if (new Blob([text]).size > maxBytes) return null
  /** @type {unknown} */
  let data
  try {
    data = JSON.parse(text)
  } catch {
    return null
  }
  if (!isObject(data)) return null
  const keys = Object.keys(data)
  if (keys.length !== documentKeys.length || !documentKeys.every(key => keys.includes(key))) return null
  const { schema_version: version, generated_at: generatedAt, partial, plugins } = data
  if (version !== 1 || typeof generatedAt !== 'string' || typeof partial !== 'boolean' || !Array.isArray(plugins)) return null
  const generated = parseTime(generatedAt)
  if (Number.isNaN(generated)) return null
  let previous = ''
  for (const row of plugins) {
    if (!validPlugin(row, generated)) return null
    if (!(previous < row.source)) return null
    previous = row.source
  }
  return /** @type {Catalog} */ (data)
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
 * Rows fully checked within seven days, and how many were hidden.
 * @param {Catalog} catalog
 * @param {number} now
 */
export function visibleRows(catalog, now) {
  const rows = catalog.plugins.filter(row => now - Date.parse(row.checked_at) <= expiredAfterMs)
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

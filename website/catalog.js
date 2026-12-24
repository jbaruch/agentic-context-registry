// Light reader for catalog.json schema 1 (internal/catalog/catalog-json.md).
// The crawler validates the document before it publishes it. This page checks
// only what it needs to stay safe: the JSON parses, the document and row
// versions are 1, and a source or commit it puts in a link or command is
// well formed. React renders every other field as text.

export const staleAfterMs = 48 * 3_600_000
export const types = ['skills', 'rules', 'scripts', 'hooks']

/**
 * @typedef {{
 *   schema_version: 1, source: string, commit: string, version: string, tag: string,
 *   checked_at: string, description?: string, os?: string[],
 *   skills: string[], rules: string[], scripts: string[], hooks: [string, string][],
 * }} Plugin
 * @typedef {{ schema_version: 1, generated_at: string, partial: boolean, plugins: Plugin[] }} Catalog
 */

// internal/packageref/source.go: GitHubRepositoryPattern and GitHubPluginSlugPattern.
const source = /^github:[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?\/[a-z0-9](?:[a-z0-9._-]*[a-z0-9])?(?:#[a-z][a-z0-9]*(?:-[a-z0-9]+)*)?$/
const commit = /^[0-9a-f]{40}$/

/** @param {unknown} value @returns {value is Record<string, unknown>} */
function isObject(value) {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

/**
 * Returns the catalog, or null when the text is not JSON or is not schema 1.
 * @param {string} text
 * @returns {Catalog | null}
 */
export function parseCatalog(text) {
  /** @type {unknown} */
  let data
  try {
    data = JSON.parse(text)
  } catch (error) {
    if (error instanceof SyntaxError) return null
    throw error
  }
  if (!isObject(data) || data.schema_version !== 1 || !Array.isArray(data.plugins)) return null
  if (!data.plugins.every(row => isObject(row) && row.schema_version === 1)) return null
  return /** @type {Catalog} */ (data)
}

/**
 * Whether a row's source and commit may go in a link or command.
 * @param {Plugin} plugin
 */
export function isInstallable(plugin) {
  return typeof plugin.source === 'string' && source.test(plugin.source) &&
    typeof plugin.commit === 'string' && commit.test(plugin.commit)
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
  return `acr install ${plugin.source}`
}

/** @param {Catalog} catalog @param {number} now */
export function isStale(catalog, now) {
  return !(now - Date.parse(catalog.generated_at) <= staleAfterMs)
}

/**
 * @param {Plugin[]} rows
 * @param {string} query
 * @param {string} type one of `types`, or empty for any
 */
export function search(rows, query, type) {
  const terms = query.toLowerCase().split(/\s+/).filter(Boolean)
  return rows.filter(row => {
    const list = /** @type {Record<string, unknown>} */ (/** @type {unknown} */ (row))[type]
    if (type && !(Array.isArray(list) && list.length)) return false
    const fields = [String(row.source).replace(/^github:/, ''), row.description]
    for (const artifacts of [row.skills, row.rules, row.scripts, row.hooks]) {
      if (!Array.isArray(artifacts)) continue
      for (const artifact of artifacts) fields.push(Array.isArray(artifact) ? artifact[0] : artifact)
    }
    const text = fields.join('\n').toLowerCase()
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
  if (Number.isNaN(hours)) return 'at an unknown time'
  if (hours < 1) return 'less than an hour ago'
  if (hours < 48) return hours + (hours === 1 ? ' hour ago' : ' hours ago')
  const days = Math.floor(hours / 24)
  return days + ' days ago'
}

// Light reader for catalog.json schema 1 (internal/catalog/catalog-json.md).
// The crawler validates the document before it publishes it. This page checks
// the schema version, numeric star counts and the source and commit used
// in links and commands. React renders other fields as text.

const staleAfterMs = 48 * 3_600_000

/**
 * @typedef {{
 *   schema_version: 1, source: string, commit: string, version: string, tag: string,
 *   checked_at: string, stars?: number, description?: string, os?: string[],
 *   skills: string[], rules: string[], scripts: string[], hooks: [string, string][],
 * }} Plugin
 * @typedef {{ schema_version: 1, generated_at: string, partial: boolean, plugins: Plugin[] }} Catalog
 */

// internal/packageref/source.go: GitHubRepositoryPattern and GitHubPluginSlugPattern.
const source = /^github:[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?\/[a-z0-9](?:[a-z0-9._-]{0,98}[a-z0-9])?(?:#[a-z][a-z0-9]*(?:-[a-z0-9]+)*)?$/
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
  if (!data.plugins.every(row => isObject(row) && row.schema_version === 1 &&
    (row.stars === undefined || (typeof row.stars === 'number' && Number.isSafeInteger(row.stars) && row.stars >= 0)))) return null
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

/** @param {Plugin} plugin */
export function treeURL(plugin) {
  const [path, slug] = plugin.source.slice('github:'.length).split('#')
  const [owner, repo] = path.split('/')
  return `https://github.com/${owner}/${repo}/tree/${plugin.commit}` + (slug ? `/plugins/${slug}` : '')
}

/** @param {Plugin} plugin */
export function installCommand(plugin) {
  return `acr install '${plugin.source}@${plugin.commit}'`
}

/** @param {Catalog} catalog @param {number} now */
export function isStale(catalog, now) {
  return !(now - Date.parse(catalog.generated_at) <= staleAfterMs)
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

export const typeLabels = { skills: 'Skills', rules: 'Rules', scripts: 'Scripts', hooks: 'Hooks' }
const types = /** @type {(keyof typeof typeLabels)[]} */ (Object.keys(typeLabels))

/** @type {Record<string, string>} */
export const systems = { darwin: 'macOS', linux: 'Linux', windows: 'Windows' }

/** @param {Plugin} plugin */
function indexPlugin(plugin) {
  const name = plugin.source.slice('github:'.length)
  const owner = name.split('/')[0]
  const os = Array.isArray(plugin.os) ? plugin.os.map(String) : []
  /** @type {Record<string, string[]>} */
  const ids = {}
  let count = 0
  const fields = [name, String(plugin.description ?? '')]
  for (const type of types) {
    const list = plugin[type]
    ids[type] = Array.isArray(list) ? [...new Set(list.map(item => String(Array.isArray(item) ? item[0] : item)))] : []
    count += ids[type].length
    fields.push(...ids[type])
  }
  const checked = Date.parse(plugin.checked_at)
  return { plugin, owner, name, os, ids, count, checked: Number.isFinite(checked) ? checked : -Infinity,
    text: fields.join('\n').toLowerCase() }
}

/** @typedef {ReturnType<typeof indexPlugin>} Entry */

/** @param {string} text */
export function snapshot(text) {
  const catalog = parseCatalog(text)
  if (!catalog) return null
  const entries = catalog.plugins.filter(isInstallable).map(indexPlugin)
  if (catalog.plugins.length && !entries.length) return null
  const owners = [...new Set(entries.map(entry => entry.owner))].sort()
  return { catalog, entries, owners }
}

export const starOptions = [['10', '10+'], ['100', '100+'], ['1000', '1,000+']]

export function readView() {
  const params = new URLSearchParams(location.search)
  /** @param {string} key @param {string[]} choices */
  function choice(key, choices) {
    const value = params.get(key)
    return value && choices.includes(value) ? value : ''
  }
  const owner = params.get('owner') ?? ''
  const page = Number(params.get('page'))
  return {
    q: params.get('q') ?? '',
    type: choice('type', types),
    hooks: choice('hooks', ['has', 'none']),
    os: choice('os', Object.keys(systems)),
    owner: /^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?$/.test(owner) ? owner : '',
    stars: choice('stars', starOptions.map(([value]) => value)),
    sort: choice('sort', ['name', 'checked', 'artifacts']) || 'stars',
    page: Number.isSafeInteger(page) && page > 0 ? page : 1,
  }
}

/** @typedef {ReturnType<typeof readView>} View */

/** @param {View} view @param {boolean} push */
export function writeView(view, push) {
  const params = new URLSearchParams()
  for (const [key, value] of Object.entries(view)) {
    if (!value || (key === 'sort' && value === 'stars') || (key === 'page' && value === 1)) continue
    params.set(key, String(value))
  }
  const url = location.pathname + (params.size ? '?' + params : '') + location.hash
  if (url !== location.pathname + location.search + location.hash) {
    if (push) history.pushState(null, '', url)
    else history.replaceState(null, '', url)
  }
}

/** @param {Entry[]} entries @param {View} view */
export function results(entries, view) {
  const query = view.q.trim().toLowerCase().replace(/^acr\s+install\s+/, '').replace(/^(['"])(.+)\1$/, '$2')
  const pin = /^(?:github:)?([^\s@]+\/[^\s@]+)@([a-f0-9]{40})$/.exec(query)
  const terms = (pin ? pin[1] : query).split(/\s+/).map(term => term.replace(/^github:/, '')).filter(Boolean)
  const minimum = Number(view.stars)
  const matches = entries.filter(({ plugin, owner, os, ids, text, name }) =>
    (!minimum || (plugin.stars ?? 0) >= minimum) &&
    (!view.owner || owner === view.owner) &&
    (!view.type || ids[view.type].length) &&
    (!view.hooks || (view.hooks === 'has') === Boolean(ids.hooks.length)) &&
    (!view.os || !os.length || os.includes(view.os)) &&
    (!pin || (name === pin[1] && plugin.commit === pin[2])) &&
    terms.every(term => text.includes(term)))
  matches.sort((a, b) => {
    if (view.sort === 'stars' && a.plugin.stars !== b.plugin.stars) return (b.plugin.stars ?? -1) - (a.plugin.stars ?? -1)
    if (view.sort === 'checked' && a.checked !== b.checked) return b.checked - a.checked
    if (view.sort === 'artifacts' && a.count !== b.count) return b.count - a.count
    return a.name < b.name ? -1 : a.name > b.name ? 1 : 0
  })
  const pages = Math.max(1, Math.ceil(matches.length / 50))
  const page = Math.min(view.page, pages)
  const start = (page - 1) * 50
  return { terms, total: matches.length, pages, page, start, rows: matches.slice(start, start + 50) }
}

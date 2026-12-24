import { useRef, useState } from 'react'
import { age, installCommand, isInstallable, isStale, parseCatalog, search, treeURL, types } from './catalog.js'

/** @typedef {import('./catalog.js').Catalog} Catalog */
/** @typedef {import('./catalog.js').Plugin} Plugin */

const typeLabels = { skills: 'Skills', rules: 'Rules', scripts: 'Scripts', hooks: 'Hooks' }

/** @param {{ plugin: Plugin, now: number }} props */
function Row({ plugin, now }) {
  const [copy, setCopy] = useState('')
  const command = installCommand(plugin)
  async function copyCommand() {
    try {
      await navigator.clipboard.writeText(command)
      setCopy('Copied')
    } catch {
      setCopy('Copy failed. Select the command instead.')
    }
  }
  // Fields are not validated here, so show anything unexpected as text.
  /** @param {unknown} value */
  const list = value => Array.isArray(value) ? value.map(item => Array.isArray(item) ? item[0] + ' (' + item[1] + ')' : String(item)) : []
  const installable = isInstallable(plugin)
  /** @type {Record<string, string[]>} */
  const lists = { skills: list(plugin.skills), rules: list(plugin.rules), scripts: list(plugin.scripts), hooks: list(plugin.hooks) }
  return <li className="plugin">
    <h3>{installable ? <a href={treeURL(plugin)}>{String(plugin.source)}</a> : String(plugin.source)}</h3>
    {plugin.description && <p>{String(plugin.description)}</p>}
    <dl>
      <div><dt>Version</dt><dd>{String(plugin.version)}</dd></div>
      <div><dt>Tag</dt><dd>{String(plugin.tag)}</dd></div>
      <div><dt>Commit</dt><dd><code>{String(plugin.commit)}</code></dd></div>
      <div><dt>Last full check</dt><dd><time dateTime={String(plugin.checked_at)}>{String(plugin.checked_at)}</time> ({age(plugin.checked_at, now)})</dd></div>
      <div><dt>OS</dt><dd>{Array.isArray(plugin.os) ? 'Only ' + plugin.os.join(', ') : 'No restriction'}</dd></div>
      {types.map(type => <div key={type}>
        <dt>{typeLabels[/** @type {keyof typeof typeLabels} */ (type)]}</dt>
        <dd>{lists[type].length ? lists[type].join(', ') : 'None'}</dd>
      </div>)}
    </dl>
    {installable && <div className="install">
      <code>{command}</code>
      <button type="button" onClick={copyCommand} aria-label={'Copy install command for ' + plugin.source}>Copy</button>
      <span role="status">{copy}</span>
    </div>}
  </li>
}

export function Catalog() {
  /** @type {React.RefObject<Promise<void> | null>} */
  const started = useRef(null)
  const [catalog, setCatalog] = useState(/** @type {Catalog | 'unavailable' | null} */ (null))
  const [loading, setLoading] = useState(false)
  const [query, setQuery] = useState('')
  const [type, setType] = useState('')
  const now = Date.now()

  // Download the snapshot once, the first time the visitor uses the form.
  function load() {
    if (started.current) return
    setLoading(true)
    started.current = (async () => {
      let result = /** @type {Catalog | 'unavailable'} */ ('unavailable')
      try {
        const response = await fetch('catalog.json', { redirect: 'error' })
        if (response.ok) result = parseCatalog(await response.text()) ?? 'unavailable'
      } catch (error) {
        // fetch and body reads reject with TypeError on network failure or a redirect.
        if (!(error instanceof TypeError)) throw error
      } finally {
        setCatalog(result)
      }
    })()
  }

  /** @type {React.ReactNode} */
  let body = null
  if (catalog === 'unavailable') {
    body = <p className="state" role="alert"><b>The catalog is unavailable.</b> Installing by reference does not depend on it: run <code>acr install owner/repo</code> with the repository from its README.</p>
  } else if (catalog) {
    const rows = catalog.plugins
    const matches = search(rows, query, type)
    let status = 'The catalog lists no plugins right now.'
    if (matches.length) status = `Showing ${matches.length} ${matches.length === 1 ? 'plugin' : 'plugins'}.`
    else if (rows.length) status = 'No plugins match your search.'
    body = <>
      {isStale(catalog, now) && <p className="state warn"><b>This snapshot is stale.</b> It was generated {age(catalog.generated_at, now)}. Listings may be out of date or withdrawn.</p>}
      {catalog.partial && <p className="state warn"><b>This snapshot is partial.</b> Some plugins may be missing or out of date.</p>}
      <p className="state" role="status">{status}</p>
      {matches.length > 0 && <ul className="plugins">{matches.map(plugin => <Row key={rows.indexOf(plugin)} plugin={plugin} now={now} />)}</ul>}
    </>
  } else if (loading) {
    body = <p className="state" role="status">Loading the catalog…</p>
  }

  return <>
    <form role="search" onFocus={load} onSubmit={event => { event.preventDefault(); load() }}>
      <label>Search plugins
        <input type="search" value={query} placeholder="Owner, repo, selector, description or artifact ID"
          onChange={event => { setQuery(event.target.value); load() }} />
      </label>
      <label>Artifact type
        <select value={type} onChange={event => { setType(event.target.value); load() }}>
          <option value="">Any</option>
          {types.map(item => <option key={item} value={item}>{typeLabels[/** @type {keyof typeof typeLabels} */ (item)]}</option>)}
        </select>
      </label>
      <button type="submit">Search</button>
    </form>
    {body}
  </>
}

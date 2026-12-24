import { useEffect, useReducer, useRef, useState } from 'react'
import { age, installCommand, isStale, parseCatalog, search, treeURL, types, visibleRows } from './catalog.js'

/** @typedef {import('./catalog.js').Catalog} Catalog */
/** @typedef {import('./catalog.js').Plugin} Plugin */

const pageSize = 50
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
  /** @type {Record<string, string[]>} */
  const lists = {
    skills: plugin.skills, rules: plugin.rules, scripts: plugin.scripts,
    hooks: plugin.hooks.map(([/** @type {string} */ hook, /** @type {string} */ event]) => hook + ' (' + event + ')'),
  }
  return <li className="plugin">
    <h3><a href={treeURL(plugin)}>{plugin.source}</a></h3>
    {plugin.description && <p>{plugin.description}</p>}
    <dl>
      <div><dt>Version</dt><dd>{plugin.version}</dd></div>
      <div><dt>Tag</dt><dd>{plugin.tag}</dd></div>
      <div><dt>Commit</dt><dd><code>{plugin.commit}</code></dd></div>
      <div><dt>Last full check</dt><dd><time dateTime={plugin.checked_at}>{plugin.checked_at}</time> ({age(plugin.checked_at, now)})</dd></div>
      <div><dt>OS</dt><dd>{plugin.os ? 'Only ' + plugin.os.join(', ') : 'No restriction'}</dd></div>
      {types.map(type => <div key={type}>
        <dt>{typeLabels[/** @type {keyof typeof typeLabels} */ (type)]}</dt>
        <dd>{lists[type].length ? lists[type].join(', ') : 'None'}</dd>
      </div>)}
    </dl>
    <div className="install">
      <code>{command}</code>
      <button type="button" onClick={copyCommand} aria-label={'Copy install command for ' + plugin.source}>Copy</button>
      <span role="status">{copy}</span>
    </div>
  </li>
}

export function Catalog() {
  /** @type {React.RefObject<Promise<void> | null>} */
  const started = useRef(null)
  const [catalog, setCatalog] = useState(/** @type {Catalog | 'unavailable' | null} */ (null))
  const [loading, setLoading] = useState(false)
  const [query, setQuery] = useState('')
  const [type, setType] = useState('')
  const [shown, setShown] = useState(pageSize)
  const [, refresh] = useReducer(count => count + 1, 0)

  // Ages and expiry follow the clock: each render reads it, and a visible tab
  // re-renders the snapshot already downloaded every minute and on return.
  useEffect(() => {
    function resume() {
      if (document.visibilityState === 'visible') refresh()
    }
    const timer = setInterval(resume, 60_000)
    document.addEventListener('visibilitychange', resume)
    return () => {
      clearInterval(timer)
      document.removeEventListener('visibilitychange', resume)
    }
  }, [])
  const now = Date.now()

  // Download the snapshot once, the first time the visitor uses the form.
  function load() {
    if (started.current) return
    setLoading(true)
    started.current = (async () => {
      let result = /** @type {Catalog | 'unavailable'} */ ('unavailable')
      try {
        const response = await fetch('catalog.json', { redirect: 'error' })
        if (response.ok) result = parseCatalog(new Uint8Array(await response.arrayBuffer())) ?? 'unavailable'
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
    const { rows, hidden } = visibleRows(catalog, now)
    const matches = search(rows, query, type)
    body = <>
      {isStale(catalog, now) && <p className="state warn"><b>This snapshot is stale.</b> It was generated {age(catalog.generated_at, now)}. Listings may be out of date or withdrawn.</p>}
      {catalog.partial && <p className="state warn"><b>This snapshot is partial.</b> Some plugins may be missing or out of date.</p>}
      {hidden > 0 && <p className="state warn">{hidden} {hidden === 1 ? 'listing is' : 'listings are'} hidden because the last full check was more than 7 days ago.</p>}
      {matches.length === 0 && <p className="state">{rows.length === 0 ? 'The catalog lists no plugins right now.' : 'No plugins match your search.'}</p>}
      {matches.length > 0 && <>
        <p className="state" role="status">Showing {Math.min(shown, matches.length)} of {matches.length} {matches.length === 1 ? 'plugin' : 'plugins'}.</p>
        <ul className="plugins">{matches.slice(0, shown).map(plugin =>
          <Row key={plugin.source} plugin={plugin} now={now} />)}</ul>
        {matches.length > shown && <button type="button" className="more-results" onClick={() => setShown(shown + pageSize)}>Show more</button>}
      </>}
    </>
  } else if (loading) {
    body = <p className="state" role="status">Loading the catalog…</p>
  }

  return <>
    <form role="search" onFocus={load} onSubmit={event => { event.preventDefault(); load() }}>
      <label>Search plugins
        <input type="search" value={query} placeholder="Owner, repository, selector or description"
          onChange={event => { setQuery(event.target.value); setShown(pageSize); load() }} />
      </label>
      <label>Artifact type
        <select value={type} onChange={event => { setType(event.target.value); setShown(pageSize); load() }}>
          <option value="">Any</option>
          {types.map(item => <option key={item} value={item}>{typeLabels[/** @type {keyof typeof typeLabels} */ (item)]}</option>)}
        </select>
      </label>
      <button type="submit">Search</button>
    </form>
    {body}
  </>
}

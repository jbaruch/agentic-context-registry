/// <reference lib="es2023.intl" />

import { memo, useEffect, useMemo, useRef, useState } from 'react'
import { createRoot } from 'react-dom/client'
import {
  age, installCommand, isStale, readView, results, snapshot, starOptions, systems, treeURL, typeLabels, writeView,
} from './catalog.js'

/** @typedef {import('./catalog.js').Entry} Entry */
/** @typedef {import('./catalog.js').View} View */
/** @typedef {NonNullable<ReturnType<typeof snapshot>>} Snapshot */

const artifacts = Object.entries(typeLabels)
const stars = new Intl.NumberFormat()
const compactStars = new Intl.NumberFormat(undefined, {
  notation: 'compact', maximumFractionDigits: 1, roundingMode: 'trunc',
})
const formatter = new Intl.DateTimeFormat('en-GB', {
  day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', timeZone: 'UTC',
})

/** @param {string} iso */
function timestamp(iso) {
  const time = Date.parse(iso)
  return Number.isFinite(time) ? formatter.format(time) + ' UTC' : 'Unknown'
}

/** @param {string} value @param {string[]} terms */
function highlight(value, terms) {
  const lower = value.toLowerCase()
  const parts = []
  let offset = 0
  while (offset < value.length) {
    let start = value.length
    let end = start
    for (const term of terms) {
      const index = lower.indexOf(term, offset)
      if (index >= 0 && index < start) {
        start = index
        end = index + term.length
      }
    }
    if (start >= value.length) break
    parts.push(value.slice(offset, start), <mark key={start}>{value.slice(start, end)}</mark>)
    offset = end
  }
  parts.push(value.slice(offset))
  return parts
}

/** @param {string[]} os @param {boolean} [full] */
function scope(os, full = false) {
  if (!os.length) return 'No OS restriction'
  return os.map(id => {
    if (!Object.hasOwn(systems, id)) return id
    return full && systems[id].toLowerCase() !== id ? `${systems[id]} (${id})` : systems[id]
  }).join(', ') + ' only'
}

/** @param {{ entry: Entry, terms: string[] }} props */
function Inventory({ entry: { plugin, ids, os }, terms }) {
  return <dl>
    <div><dt>Source</dt><dd>{plugin.source}</dd></div>
    <div><dt>Version</dt><dd>{String(plugin.version)}</dd></div>
    <div><dt>Release tag</dt><dd>{String(plugin.tag)}</dd></div>
    <div><dt>Commit</dt><dd><code>{plugin.commit}</code></dd></div>
    <div><dt>Last full check</dt><dd>{timestamp(plugin.checked_at)} ({age(plugin.checked_at, Date.now())})</dd></div>
    <div><dt>OS</dt><dd>{scope(os, true)}</dd></div>
    {artifacts.map(([type, label]) => <div key={type}>
      <dt>{label}</dt>
      <dd>{!ids[type].length ? 'None' : ids[type].map(id => <div key={id}>
        {highlight(id, terms)}
        {type === 'hooks' && Array.isArray(plugin.hooks) && '  ' + plugin.hooks
          .filter(hook => Array.isArray(hook) && String(hook[0]) === id)
          .map(hook => String(hook[1])).join(', ')}
      </div>)}</dd>
    </div>)}
  </dl>
}

/** @param {{ entry: Entry, terms: string[] }} props */
function Row({ entry, terms }) {
  const { plugin, name, ids, os } = entry
  const [open, setOpen] = useState(false)
  const [feedback, setFeedback] = useState('')
  // Keep the field mounted while native copy reads its selection after the copy event.
  const [manual, setManual] = useState(false)
  const commandText = useRef(/** @type {HTMLInputElement | null} */ (null))
  const command = installCommand(plugin)
  useEffect(() => {
    if (!feedback) return
    const clear = () => setFeedback('')
    const timeout = feedback === 'Copied' ? window.setTimeout(clear, 3000) : undefined
    document.addEventListener('copy', clear)
    document.addEventListener('cut', clear)
    document.addEventListener('catalog-copy', clear)
    return () => {
      clearTimeout(timeout)
      document.removeEventListener('copy', clear)
      document.removeEventListener('cut', clear)
      document.removeEventListener('catalog-copy', clear)
    }
  }, [feedback])
  async function copyCommand() {
    setFeedback('')
    let message = 'Copied'
    try {
      await navigator.clipboard.writeText(command)
    } catch (error) {
      if (!(error instanceof DOMException || error instanceof TypeError)) throw error
      setManual(true)
      message = 'Copy failed. Copy this command manually:'
      commandText.current?.focus()
    }
    document.dispatchEvent(new Event('catalog-copy'))
    setFeedback(message)
  }
  const counts = []
  let match = ''
  for (const [type, label] of artifacts) {
    const count = ids[type].length
    if (!count) continue
    const singular = label.toLowerCase().slice(0, -1)
    counts.push(count + ' ' + (count === 1 ? singular : label.toLowerCase()))
    const id = ids[type].find(id => terms.some(term => id.toLowerCase().includes(term)))
    if (id && !match) match = `Matched ${singular}: ${id}`
  }
  const risk = [ids.hooks.length && 'Hooks', ids.scripts.length && 'scripts'].filter(Boolean).join(' and ')
  return <li className="plugin">
    <div className="identity">
      <h3>{highlight(name, terms)}</h3><code>{String(plugin.version)}</code>
      <span className="stars" role="img" aria-label={plugin.stars === undefined
        ? 'GitHub stars unknown' : stars.format(plugin.stars) + (plugin.stars === 1 ? ' GitHub star' : ' GitHub stars')}>
        ★ {plugin.stars === undefined ? '—' : <>
          <span className="full">{stars.format(plugin.stars)}</span>
          <span className="compact">{compactStars.format(plugin.stars)}</span>
        </>}
      </span>
    </div>
    {Boolean(plugin.description) && <p className="description">{highlight(String(plugin.description), terms)}</p>}
    <div className="facts">
      <span>{scope(os)}</span>
      <span>{counts.join(' / ') || 'No declared artifacts'}</span>
      <span>Last checked {timestamp(plugin.checked_at).split(',')[0]}</span>
    </div>
    {match && <p className="matched">{match}</p>}
    <a href={treeURL(plugin)} aria-label={'Inspect source for ' + name}>Inspect source</a>
    <details onToggle={event => setOpen(event.currentTarget.open)}>
      <summary>Release and artifacts</summary>
      {open && <Inventory entry={entry} terms={terms} />}
    </details>
    {risk && <p className="hook-note"><b>{risk === 'scripts' ? 'Scripts' : risk} can run code.</b> Inspect the source before installing.</p>}
    <div className="install">
      <span role="status" className={feedback ? (manual ? 'manual-copy' : undefined) : 'sr-only'}>{feedback}</span>
      {manual
        ? <input ref={commandText} readOnly autoFocus value={command} aria-label={'Pinned command for ' + name}
          onFocus={event => event.currentTarget.select()} />
        : <code tabIndex={0} onFocus={event => window.getSelection()?.selectAllChildren(event.currentTarget)}>{command}</code>}
      <button type="button" onClick={copyCommand} aria-label={'Copy pinned command for ' + name}>Copy pinned command</button>
    </div>
  </li>
}

const List = memo(function List(/** @type {{ rows: Entry[], terms: string[] }} */ { rows, terms }) {
  return <ul className="plugins" role="list">{rows.map(entry =>
    <Row key={entry.plugin.source} entry={entry} terms={terms} />)}</ul>
})

/** @param {{ data: Snapshot }} props */
function Notice({ data: { catalog } }) {
  const now = Date.now()
  const generated = timestamp(catalog.generated_at)
  const stale = isStale(catalog, now)
  return <div className={stale || catalog.partial ? 'state warn' : 'snapshot'}>
    {generated === 'Unknown' ? <p>Snapshot age unknown. Listings may be out of date.</p>
      : stale ? <p>Snapshot may be out of date. Generated {generated} ({age(catalog.generated_at, now)}). Listings may have changed or been withdrawn.</p>
        : <p>Snapshot generated {generated}</p>}
    {catalog.partial && <p>Partial snapshot. Some plugins may be missing or out of date.</p>}
  </div>
}

async function load() {
  try {
    const response = await fetch('../catalog.json', { redirect: 'error' })
    return response.ok ? snapshot(await response.text()) : null
  } catch (error) {
    if (error instanceof TypeError || error instanceof DOMException) return null
    throw error
  }
}

function Catalog() {
  const [data, setData] = useState(/** @type {Snapshot | null | undefined} */ (undefined))
  const [view, setView] = useState(readView)
  const [input, setInput] = useState(view.q)
  const [expanded, setExpanded] = useState(false)
  const timer = useRef(0)
  const search = useRef(/** @type {HTMLInputElement | null} */ (null))
  const heading = useRef(/** @type {HTMLHeadingElement | null} */ (null))
  const paging = useRef(false)

  useEffect(() => {
    void load().then(setData)
    function restore() {
      clearTimeout(timer.current)
      const next = readView()
      setInput(next.q)
      setView(next)
    }
    window.addEventListener('popstate', restore)
    return () => {
      clearTimeout(timer.current)
      window.removeEventListener('popstate', restore)
    }
  }, [])

  const result = useMemo(() => results(data?.entries ?? [], view), [data, view])
  const { rows, total, page, pages, start, terms } = result
  useEffect(() => {
    if (data) writeView({ ...view, page }, false)
    if (paging.current) {
      heading.current?.focus()
      paging.current = false
    }
  }, [data, view, page])

  /** @param {Partial<View>} change @param {boolean} [push] */
  function update(change, push = true) {
    clearTimeout(timer.current)
    if (change.page) paging.current = true
    if (push && input !== view.q) writeView({ ...view, q: input, page: 1 }, false)
    const next = { ...view, q: input, page: 1, ...change }
    writeView(next, push)
    setInput(next.q)
    setView(next)
  }

  const ownerOptions = useMemo(() => {
    const owners = data?.owners ?? []
    const choices = view.owner && !owners.includes(view.owner) ? [...owners, view.owner].sort() : owners
    return choices.map(owner => [owner, owner])
  }, [data, view.owner])
  const facets = [
    { key: 'type', label: 'Artifact type', options: artifacts },
    { key: 'hooks', label: 'Hooks', options: [['has', 'Has hooks'], ['none', 'No hooks']] },
    { key: 'os', label: 'OS', options: Object.entries(systems) },
    { key: 'owner', label: 'Owner', options: ownerOptions },
    { key: 'stars', label: 'Minimum stars', options: starOptions },
  ]
  const active = facets.flatMap(({ key, label, options }) => {
    const value = options.find(([id]) => id === view[/** @type {keyof View} */ (key)])
    return value ? [label + ': ' + value[1]] : []
  })
  const filtered = Boolean(active.length || view.q)
  const size = data?.entries.length ?? 0
  let count = ''
  if (data === undefined) count = 'Loading the catalog…'
  else if (data && !size) count = 'This snapshot lists no plugins.'
  else if (data) {
    if (!total) count = 'No plugins match your search and filters.'
    else if (pages > 1) count = `Showing ${start + 1}–${start + rows.length} of ${total} matches`
    else if (filtered) count = `${total} of ${size} ${size === 1 ? 'plugin' : 'plugins'} ${total === 1 ? 'matches' : 'match'}`
    else count = size === 1 ? '1 plugin' : size + ' plugins'
    if (data.catalog.partial && total) count += ' in this snapshot'
  }

  return <>
    {data && <Notice data={data} />}
    <form role="search" aria-label="Plugin catalog" onSubmit={event => { event.preventDefault(); update({}, false) }}>
      <label htmlFor="query">Search plugins</label>
      <input ref={search} id="query" type="search" value={input} aria-describedby="hint" onChange={event => {
        const q = event.target.value
        setInput(q)
        clearTimeout(timer.current)
        timer.current = window.setTimeout(() => update({ q }, false), 150)
      }} />
      <p id="hint">Owner, repository, #selector, description or artifact ID</p>
      <button className="toggle" type="button" aria-controls="facets" aria-expanded={expanded}
        onClick={() => setExpanded(!expanded)}>Filters ({active.length} active)</button>
      <div id="facets" className={expanded ? 'expanded' : ''}>
        {facets.map(({ key, label, options }) => <label key={key}>{label}
          <select aria-label={label} value={view[/** @type {keyof View} */ (key)]}
            onChange={event => update({ [key]: event.target.value })}>
            <option value="">Any</option>
            {options.map(([value, name]) => <option key={value} value={value}>{name}</option>)}
          </select>
        </label>)}
      </div>
      {active.length > 0 && <p className="constraints">{active.join(' · ')}</p>}
    </form>
    {data === null && <div className="state warn">
      <p role="alert">The catalog is unavailable.</p>
      <p>If you know the repository, use <code>acr install owner/repo</code> from its README.</p>
      <button onClick={() => {
        setData(undefined)
        heading.current?.focus()
        void load().then(setData)
      }}>Retry</button>
    </div>}
    <div className="result-bar">
      <h2 ref={heading} tabIndex={-1}>
        <span className={data === null ? undefined : 'sr-only'}>Results </span>
        <span role="status">{count}</span>
      </h2>
      {filtered && size > 0 && <button className="clear" onClick={() => {
        update({ q: '', type: '', hooks: '', os: '', owner: '', stars: '' })
        search.current?.focus()
      }}>Clear search and filters</button>}
      <label>Sort
        <select aria-describedby="discovery" value={view.sort} onChange={event => update({ sort: event.target.value })}>
          <option value="stars">Most stars</option>
          <option value="name">Name</option>
          <option value="checked">Recently checked</option>
          <option value="artifacts">Most artifacts</option>
        </select>
      </label>
      <p id="discovery">Discovery only. No security review</p>
    </div>
    <div aria-busy={data === undefined} role="region" aria-label="Matching plugins">
      {data && !size && <p>If you know the repository, use the install reference in its README.</p>}
      {rows.length > 0 && <List rows={rows} terms={terms} />}
      {pages > 1 && <nav aria-label="Result pages">
        <button disabled={page === 1} onClick={() => update({ page: page - 1 })}>Previous</button>
        Page {page} of {pages}
        <button disabled={page === pages} onClick={() => update({ page: page + 1 })}>Next</button>
      </nav>}
    </div>
  </>
}

const mount = document.getElementById('catalog-app')
if (mount) createRoot(mount).render(<Catalog />)

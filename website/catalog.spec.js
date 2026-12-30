import { readFileSync } from 'node:fs'
import { test, expect } from '@playwright/test'
import { age, isInstallable, parseCatalog, snapshot } from './catalog.js'

// The catalog is only ever served from this fixture; no test reads the network.
const fixture = readFileSync(new URL('./tests/fixtures/catalog.json', import.meta.url), 'utf8')
const now = new Date('2026-12-24T12:00:00Z')
/**
 * Serves catalog.json and records the URLs requested for it.
 * @param {import('@playwright/test').Page} page
 * @param {(catalog: any) => any} [change]
 * @param {{ status?: number, body?: string | Buffer, controlledTimers?: boolean }} [override]
 */
async function serveCatalog(page, change = catalog => catalog, override = {}) {
  /** @type {string[]} */
  const urls = []
  if (!override.controlledTimers) await page.clock.setFixedTime(now)
  await page.route('**/catalog.json', route => {
    urls.push(route.request().url())
    const body = override.body ?? JSON.stringify(change(JSON.parse(fixture))) + '\n'
    return route.fulfill({ status: override.status ?? 200, contentType: 'application/json', body })
  })
  return urls
}

const row = { schema_version: 1, source: 'github:acme/tools#review', commit: 'b'.repeat(40), stars: 0 }
const doc = { schema_version: 1, generated_at: '2026-12-24T03:17:00Z', partial: false, plugins: [row] }

for (const [label, text] of /** @type {[string, string][]} */ ([
  ...[undefined, -1, 0.5, '10', null].map(stars => [`invalid stars ${stars}`, JSON.stringify({ ...doc, plugins: [{ ...row, stars }] })]),
  ['a JSON null', 'null'],
  ['an unsupported document version', JSON.stringify({ ...doc, schema_version: 2 })],
  ['plugins that are not a list', JSON.stringify({ ...doc, plugins: {} })],
  ['a row that is not an object', JSON.stringify({ ...doc, plugins: [null] })],
  ['a row without its version', JSON.stringify({ ...doc, plugins: [{ source: row.source }] })],
  ['an unsupported row version', JSON.stringify({ ...doc, plugins: [{ ...row, schema_version: 2 }] })],
])) {
  test(`parseCatalog rejects ${label}`, () => {
    expect(parseCatalog(text)).toBeNull()
  })
}

test('only a well-formed source and commit are installable', () => {
  expect(isInstallable(/** @type {any} */ (row))).toBe(true)
  for (const source of ['npm:left-pad', 'github:Acme/tools', 'github:acme/tools#BAD_NAME', "github:acme/x'; rm -rf ~; '", 'github:acme/tools.', 7]) {
    expect(isInstallable(/** @type {any} */ ({ ...row, source }))).toBe(false)
  }
  expect(isInstallable(/** @type {any} */ ({ ...row, source: 'github:acme/' + 'a'.repeat(100) }))).toBe(true)
  expect(isInstallable(/** @type {any} */ ({ ...row, source: 'github:acme/' + 'a'.repeat(101) }))).toBe(false)
  for (const commit of ['abc123', 'A'.repeat(40), '../../evil', undefined]) {
    expect(isInstallable(/** @type {any} */ ({ ...row, commit }))).toBe(false)
  }
})

test('unexpected fields do not add artifacts or links', () => {
  const data = snapshot(JSON.stringify({ ...doc, plugins: [row, { ...row, source: 7 }, { ...row, source: 'github:a/b', skills: 'x' }] }))
  expect(data?.entries.map(entry => [entry.name, entry.count])).toEqual([['acme/tools#review', 0], ['a/b', 0]])
  expect(age('not a time', now.getTime())).toBe('at an unknown time')
})

/** @typedef {import('@playwright/test').Page} Page */
const [kit, tools, network, notes] = JSON.parse(fixture).plugins
const names = [kit, tools, network, notes].map(plugin => plugin.source.slice(7))

/** @param {Page} page */
function controls(page) {
  return {
    query: page.getByRole('searchbox', { name: 'Search plugins' }),
    rows: page.locator('.plugins > li'),
    titles: page.locator('.plugin h3'),
    status: page.locator('h2 [role=status]'),
    sort: page.getByRole('combobox', { name: 'Sort' }),
    clear: page.getByRole('button', { name: 'Clear search and filters' }),
  }
}

/** @param {Page} page */
async function openFilters(page) {
  const toggle = page.locator('.toggle')
  await expect(page.locator('#facets')).toBeAttached()
  if (await toggle.isVisible()) {
    await toggle.focus()
    await page.keyboard.press('Space')
    await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  }
}

/** @param {Page} page */
async function fits(page) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBe(0)
}

test('visitors can open the catalog without loading its snapshot on the landing page', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 900 })
  const requests = await serveCatalog(page)
  await page.goto('/')
  const link = page.getByRole('navigation').getByRole('link', { name: 'Catalog' })
  await expect(link).toBeVisible()
  expect(requests).toEqual([])
  await link.click()
  await expect(page).toHaveURL(/\/catalog\/$/)
  await expect(controls(page).titles).toHaveText(names)
})

test('the catalog fragment opens the catalog page', async ({ page }) => {
  await serveCatalog(page)
  await page.goto('/#catalog')
  await expect(page).toHaveURL(/\/catalog\/$/)
  await expect(controls(page).titles).toHaveText(names)
})

test('compact stars stay below the threshold until the row qualifies', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 900 })
  await serveCatalog(page, data => {
    data.plugins[0].stars = 1950
    data.plugins[1].stars = 999
    return data
  })
  await page.goto('/catalog/')
  const { rows, titles } = controls(page)
  await expect(rows.first().getByRole('img', { name: '1,950 GitHub stars' })).toHaveJSProperty('innerText', '★ 1.9K')
  await expect(rows.nth(1).getByRole('img', { name: '999 GitHub stars' })).toHaveJSProperty('innerText', '★ 999')
  await openFilters(page)
  await page.getByRole('combobox', { name: 'Minimum stars' }).selectOption('1000')
  await expect(titles).toHaveText([names[0]])
  await fits(page)
})

test('filtering out a denied card discards its manual copy instruction', async ({ page }) => {
  await serveCatalog(page)
  await page.goto('/catalog/')
  const { rows, query } = controls(page)
  const item = rows.filter({ has: page.getByRole('heading', { name: names[0], exact: true }) })
  await page.evaluate(() => {
    navigator.clipboard.writeText = async () => { throw new DOMException('Denied', 'NotAllowedError') }
  })
  await item.getByRole('button').click()
  await expect(item.getByRole('status')).toContainText('manually')
  await query.fill('#review')
  await expect(item).toHaveCount(0)
  await page.getByRole('button', { name: 'Clear search and filters' }).click()
  await expect(item.getByRole('status', { includeHidden: true })).toBeEmpty()
})

test('manual copy stays with the matching plugin after search and clear', async ({ page }) => {
  await serveCatalog(page, data => {
    data.plugins[2].stars = 2000
    return data
  })
  await page.goto('/catalog/')
  const { rows, query, clear } = controls(page)
  const item = rows.filter({ has: page.getByRole('heading', { name: names[0], exact: true }) })
  await page.evaluate(() => {
    navigator.clipboard.writeText = async () => { throw new DOMException('Denied', 'NotAllowedError') }
  })
  await item.getByRole('button').click()
  await expect(item.getByRole('textbox')).toBeFocused()
  await query.fill('acme')
  await expect(rows).toHaveCount(2)
  await expect(rows.first().getByRole('textbox')).toHaveValue("acr install '" + kit.source + '@' + kit.commit + "'")
  await clear.click()
  await expect(query).toBeFocused()
  await expect(rows.first().getByRole('textbox')).toHaveCount(0)
  await expect(item.getByRole('status')).toHaveText('Copy failed. Copy this command manually:')
  await expect(item.getByRole('textbox')).toHaveValue("acr install '" + kit.source + '@' + kit.commit + "'")
})

test('clipboard denial selects the entire command for keyboard copying', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await page.setViewportSize({ width: 768, height: 900 })
  await serveWithPausedClock(page)
  await page.goto('/catalog/?q=hooks-kit')
  const item = controls(page).rows
  await page.evaluate(() => {
    navigator.clipboard.writeText = async () => { throw new DOMException('Denied', 'NotAllowedError') }
  })
  const copy = item.getByRole('button')
  const command = item.getByRole('textbox')
  await copy.press('Enter')
  await expect(command).toBeFocused()
  await expect(item.getByRole('status')).toContainText('manually')
  const expected = "acr install '" + kit.source + '@' + kit.commit + "'"
  await expect(command).toHaveValue(expected)
  await expect(command).toHaveJSProperty('selectionStart', 0)
  await expect(command).toHaveJSProperty('selectionEnd', expected.length)
  await command.press('ArrowRight')
  await page.keyboard.press('Tab')
  await expect(copy).toBeFocused()
  await page.keyboard.press('Shift+Tab')
  await expect(command).toBeFocused()
  await expect(command).toHaveJSProperty('selectionStart', 0)
  await expect(command).toHaveJSProperty('selectionEnd', expected.length)
  await command.press('ArrowRight')
  await page.keyboard.press('Tab')
  await page.keyboard.press('Enter')
  await expect(command).toBeFocused()
  await expect(command).toHaveJSProperty('selectionStart', 0)
  await expect(command).toHaveJSProperty('selectionEnd', expected.length)
  await page.clock.fastForward(3001)
  await expect(item.getByRole('status')).toContainText('manually')
  await page.keyboard.press('ControlOrMeta+c')
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(expected)
  await expect(item.getByRole('status', { includeHidden: true })).toBeEmpty()
})

/** @param {import('@playwright/test').Page} page */
async function serveWithPausedClock(page) {
  await page.clock.install({ time: now })
  await page.clock.pauseAt(new Date(now.getTime() + 10000))
  await serveCatalog(page, undefined, { controlledTimers: true })
}

for (const outcome of ['success', 'denial']) {
  test(`copy status is accessible before the first clipboard ${outcome}`, async ({ page, context }) => {
    await context.grantPermissions(['clipboard-write'])
    await serveWithPausedClock(page)
    await page.goto('/catalog/')
    const item = controls(page).rows.first()
    const status = item.getByRole('status')
    await expect(status).toMatchAriaSnapshot('- status')
    await expect(status).toBeEmpty()
    const original = await status.elementHandle()
    if (outcome === 'denial') {
      await page.evaluate(() => {
        navigator.clipboard.writeText = async () => { throw new DOMException('Denied', 'NotAllowedError') }
      })
    }
    await item.getByRole('button').click()
    await expect(status).toHaveText(outcome === 'success' ? 'Copied' : 'Copy failed. Copy this command manually:')
    expect(await status.evaluate((node, first) => node === first, original)).toBe(true)
  })
}

test('cutting search text clears the copied confirmation', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await serveWithPausedClock(page)
  await page.goto('/catalog/?q=acme')
  const { rows, query } = controls(page)
  const item = rows.first()
  await item.getByRole('button').click()
  await expect(item.getByRole('status')).toHaveText('Copied')
  await query.selectText()
  await query.press('ControlOrMeta+x')
  await expect(query).toHaveValue('')
  await expect(item.getByRole('status', { includeHidden: true })).toBeEmpty()
})

test('only the last copied row confirms the clipboard contents', async ({ page, context }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await serveWithPausedClock(page)
  await page.goto('/catalog/')
  const { rows } = controls(page)
  for (const index of [0, 1]) {
    const item = rows.nth(index)
    await item.getByRole('button').click()
    await expect(item.getByRole('status')).toHaveText('Copied')
    await expect(page.getByText('Copied', { exact: true })).toHaveCount(1)
  }
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe("acr install '" + tools.source + '@' + tools.commit + "'")
  const copied = page.getByText('Copied', { exact: true })
  await rows.first().locator('.install code').focus()
  await page.keyboard.press('ControlOrMeta+c')
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe("acr install '" + kit.source + '@' + kit.commit + "'")
  await expect(copied).toHaveCount(0)
  await rows.first().getByRole('button').click()
  await expect(copied).toHaveCount(1)
  await page.clock.fastForward(3000)
  await expect(copied).toHaveCount(0)
})

for (const failure of ['missing clipboard', 'TypeError']) {
  test(`${failure} selects the command for manual copying`, async ({ page }) => {
    await serveCatalog(page)
    await page.goto('/catalog/?q=hooks-kit')
    await page.evaluate(mode => {
      if (mode === 'missing clipboard') Object.defineProperty(navigator, 'clipboard', { value: undefined })
      else navigator.clipboard.writeText = async () => { throw new TypeError('Unavailable') }
    }, failure)
    const item = controls(page).rows
    await item.getByRole('button').click()
    await expect(item.getByRole('status')).toContainText('manually')
    await expect(item.getByRole('textbox')).toBeFocused()
    await expect(item.getByRole('textbox')).toHaveValue("acr install '" + kit.source + '@' + kit.commit + "'")
  })
}

for (const width of [1440, 320]) {
  test.describe(width + 'px', () => {
    test.use({ viewport: { width, height: 900 } })

    test('entry lists once, displays literal text and discloses every binding', async ({ page }) => {
      const urls = await serveCatalog(page)
      await page.goto('/catalog/')
      await expect(page).toHaveTitle('Plugin catalog · ACR')
      await expect(page.getByRole('link', { name: 'Catalog', exact: true })).toBeVisible()
      const { titles, rows, status } = controls(page)
      await expect(titles).toHaveText(names)
      await expect(status).toHaveText('4 plugins')
      expect(urls).toEqual([new URL('../catalog.json', page.url()).href])
      const first = rows.first()
      await expect(first).toContainText(kit.description)
      await expect(first.locator('.description img, .description b')).toHaveCount(0)
      expect(await page.evaluate(() => Reflect.get(window, 'injected'))).toBeUndefined()
      await expect(first).toContainText('macOS, Linux only')
      await expect(first).toContainText('1 rule / 1 script / 2 hooks')
      await expect(first).toContainText('Hooks and scripts can run code')
      await expect(rows.last().locator('.description')).toHaveCount(0)
      await expect(rows.last()).toContainText('No OS restriction')
      await first.locator('summary').focus()
      await page.keyboard.press('Enter')
      const inventory = first.locator('dl')
      for (const text of [kit.source, kit.commit, kit.tag, 'macOS (darwin)', 'None', ...kit.rules, ...kit.scripts, ...kit.hooks.flat()]) {
        await expect(inventory).toContainText(text)
      }
      await fits(page)
    })

    test('AND search, literal marks, artifact feedback and exact pasted pins', async ({ page }) => {
      await serveCatalog(page)
      await page.goto('/catalog/')
      const { query, titles, rows, status } = controls(page)
      for (const [q, index] of /** @type {[string, number][]} */ ([
        ['ACME shell', 0], ['github:acme/tools#review', 1], ['acr install github:acme/hooks-kit', 0],
        ['unifi network', 2], [tools.skills[0], 1], [kit.scripts[0], 0], ['#review', 1],
      ])) {
        await query.fill(q)
        await expect(titles).toHaveText([names[index]])
        await expect(query).toBeFocused()
      }
      await expect(page).toHaveURL(/q=%23review$/)
      await expect(titles.locator('mark')).toHaveText('#review')
      await query.fill(kit.hooks[0][0].toUpperCase())
      await expect(rows.locator('.matched')).toHaveText('Matched hook: ' + kit.hooks[0][0])
      await expect(titles).toHaveText([names[0]])
      await query.fill('"')
      await expect(rows.locator('.description mark')).toHaveText(['"', '"'])
      await expect(titles).toHaveText([names[0]])
      await query.fill('<img')
      await expect(rows.locator('.description mark')).toHaveText(['<img'])
      await query.fill('safe-shell')
      await expect(status).toHaveText('1 of 4 plugins matches')
      await expect(rows.getByText('Matched rule: safe-shell')).toBeVisible()
      await rows.locator('summary').click()
      await expect(rows.locator('dd mark')).toHaveText('safe-shell')
      await query.fill("acr install '" + tools.source + '@' + tools.commit + "'")
      await query.press('Enter')
      await expect(titles).toHaveText([names[1]])
      await query.fill("acr install '" + tools.source + '@' + kit.commit + "'")
      await expect(status).toHaveText('No plugins match your search and filters.')
      await expect(rows).toHaveCount(0)
    })

    test('clearing pending typing, Enter and Back never restore a stale timer', async ({ page }) => {
      await serveWithPausedClock(page)
      await page.goto('/catalog/')
      const { query, titles, sort } = controls(page)
      await expect(titles).toHaveText(names)
      await query.fill('#review')
      await page.clock.fastForward(149)
      await expect(titles).toHaveText(names)
      await page.clock.fastForward(1)
      await expect(titles).toHaveText([names[1]])
      await query.fill('safe-shell')
      await query.press('Enter')
      await expect(titles).toHaveText([names[0]])
      await sort.selectOption('checked')
      await query.fill('pending')
      await page.goBack()
      await page.clock.fastForward(151)
      await expect(query).toHaveValue('safe-shell')
      await expect(titles).toHaveText([names[0]])
    })

    test('facets intersect and clear independently of ordering', async ({ page }) => {
      await serveCatalog(page, data => {
        data.plugins[3].os = ['windows']
        data.plugins[3].scripts = ['format']
        return data
      })
      await page.goto('/catalog/')
      const { titles, query, status, clear } = controls(page)
      await expect(titles).toHaveCount(4)
      await openFilters(page)
      const type = page.getByRole('combobox', { name: 'Artifact type' })
      const hooks = page.getByRole('combobox', { name: 'Hooks' })
      const os = page.getByRole('combobox', { name: 'OS' })
      const owner = page.getByRole('combobox', { name: 'Owner' })
      await expect(owner.locator('option')).toHaveText(['Any', 'acme', names[2].split('/')[0], 'sample'])
      await query.fill('acme')
      await type.selectOption('rules')
      await expect(titles).toHaveText(names.slice(0, 2))
      await expect(status).toContainText('2 of 4')
      await expect(owner.locator('option')).toHaveCount(4)
      await query.fill('')
      await type.selectOption('skills')
      await expect(titles).toHaveText(names.slice(1))
      await type.selectOption('scripts')
      await expect(titles).toHaveText([names[0], names[3]])
      await hooks.selectOption('none')
      await expect(titles).toHaveText([names[3]])
      await type.focus()
      await type.selectOption('hooks')
      await expect(titles).toHaveCount(0)
      await expect(hooks).toHaveValue('none')
      await expect(type).toBeFocused()
      await hooks.selectOption('has')
      await expect(titles).toHaveText([names[0]])
      await clear.press('Enter')
      await expect(query).toBeFocused()
      await expect(query).toHaveCSS('outline-style', 'solid')
      await os.selectOption('windows')
      await expect(titles).toHaveText(names.slice(1))
      for (const system of ['darwin', 'linux']) {
        await os.selectOption(system)
        await expect(titles).toHaveText(names.slice(0, 3))
      }
      await owner.selectOption('acme')
      await expect(titles).toHaveText(names.slice(0, 2))
      if (width === 320) {
        await page.getByRole('button', { name: 'Filters (2 active)' }).click()
        await expect(owner).toBeHidden()
        await expect(page.locator('.constraints').filter({ hasText: /OS: Linux.*Owner: acme/ })).toBeVisible()
      }
      await fits(page)
    })

    test('most stars by default, ties by name including zero', async ({ page }) => {
      await serveCatalog(page, data => ({ ...data, plugins: [
        notes, network, tools, kit, { ...notes, source: 'github:zero/stars', stars: 0 },
      ] }))
      await page.goto('/catalog/')
      const { titles, sort, rows } = controls(page)
      await expect(sort).toHaveValue('stars')
      await expect(sort).toHaveAccessibleDescription('Discovery only. No security review')
      await expect(page.locator('#discovery')).toBeVisible()
      await expect(titles).toHaveText([...names, 'zero/stars'])
      const popular = rows.first().getByRole('img', { name: '1,234 GitHub stars' })
      await expect(popular).toHaveJSProperty('innerText', width === 320 ? '★ 1.2K' : '★ 1,234')
      await expect(rows.nth(3).getByRole('img')).toHaveAccessibleName('0 GitHub stars')
      await fits(page)
    })

    test('minimum stars includes each threshold and survives navigation', async ({ page }) => {
      const requests = await serveCatalog(page, data => {
        data.plugins[0].stars = 1000
        data.plugins[1].stars = 100
        return data
      })
      await page.goto('/catalog/')
      const { titles, clear, sort } = controls(page)
      await openFilters(page)
      const minimum = page.getByRole('combobox', { name: 'Minimum stars' })
      await expect(minimum.locator('option')).toHaveText(['Any', '10+', '100+', '1,000+'])
      for (const [index, value] of ['10', '100', '1000'].entries()) {
        await minimum.selectOption(value)
        await expect(titles).toHaveText(names.slice(0, 3 - index))
        await expect(page).toHaveURL(new RegExp('/catalog/\\?stars=' + value + '$'))
      }
      await expect(page.locator('.constraints')).toHaveText('Minimum stars: 1,000+')
      await page.goBack()
      await expect(minimum).toHaveValue('100')
      await expect(titles).toHaveText(names.slice(0, 2))
      await sort.selectOption('name')
      await expect(page).toHaveURL(/stars=100&sort=name$/)
      expect(requests).toHaveLength(1)
      await page.reload()
      await expect(titles).toHaveText(names.slice(0, 2))
      await expect(sort).toHaveValue('name')
      await openFilters(page)
      await expect(minimum).toHaveValue('100')
      await clear.click()
      await expect(minimum).toHaveValue('')
      await expect(titles).toHaveText(names)
      await sort.selectOption('stars')
      await expect(page).toHaveURL(/\/catalog\/$/)
      await fits(page)
    })

    test('sort ties, deep links, reload, back and forward', async ({ page }) => {
      const requests = await serveCatalog(page, data => {
        delete data.plugins[3].checked_at
        return data
      })
      const url = '/catalog/?q=safe-shell&type=rules&hooks=has&os=linux&owner=acme&sort=checked'
      await page.goto(url)
      const { query, titles, clear, sort } = controls(page)
      await expect(titles).toHaveText([names[0]])
      await expect(query).toHaveValue('safe-shell')
      await expect(sort).toHaveValue('checked')
      await clear.click()
      await expect(page).toHaveURL(/\/catalog\/\?sort=checked$/)
      await expect(titles).toHaveText([names[1], names[0], names[2], names[3]])
      await sort.selectOption('artifacts')
      await expect(titles).toHaveText([names[0], names[2], names[1], names[3]])
      await sort.selectOption('name')
      await expect(titles).toHaveText(names)
      await page.goBack()
      await expect(sort).toHaveValue('artifacts')
      await page.goBack()
      await page.goBack()
      await expect(page).toHaveURL(new URL(url, page.url()).href)
      await expect(titles).toHaveText([names[0]])
      await page.goForward()
      await expect(titles.first()).toHaveText(names[1])
      expect(requests).toHaveLength(1)
      await page.goBack()
      await page.reload()
      await expect(titles).toHaveText([names[0]])
      await openFilters(page)
      for (const [label, value] of [['Artifact type', 'rules'], ['Hooks', 'has'], ['OS', 'linux'], ['Owner', 'acme']]) {
        await expect(page.getByRole('combobox', { name: label, exact: true })).toHaveValue(value)
      }
    })

    test('unknown owner stays active, invalid enums are ignored', async ({ page }) => {
      await serveCatalog(page)
      await page.goto('/catalog/?owner=gone&type=bad&os=x&sort=age&hooks=false&stars=50')
      const { status, clear, titles, sort } = controls(page)
      await expect(status).toContainText('No plugins match')
      await expect(page.locator('.constraints')).toHaveText('Owner: gone')
      await expect(sort).toHaveValue('stars')
      await clear.click()
      await expect(titles).toHaveText(names)
    })

    test('pagination searches the whole snapshot and restores focus and page', async ({ page }) => {
      const urls = await serveCatalog(page, data => ({
        ...data, plugins: Array.from({ length: 51 }, (_, i) => ({
          ...notes, source: 'github:sample/' + String(i).padStart(3, '0') + 'x'.repeat(96),
        })),
      }))
      await page.goto('/catalog/')
      const { query, rows, status, titles, sort } = controls(page)
      await expect(rows).toHaveCount(50)
      await expect(status).toContainText('1–50 of 51')
      await page.getByRole('button', { name: 'Next' }).click()
      await expect(status).toContainText('51–51 of 51')
      await expect(page.getByRole('heading', { level: 2 })).toBeFocused()
      await expect(titles).toHaveText([/^sample\/050/])
      await expect(page).toHaveURL(/page=2$/)
      await fits(page)
      await sort.selectOption('checked')
      await expect(rows).toHaveCount(50)
      await page.goBack()
      await expect(rows).toHaveCount(1)
      await query.fill('050')
      await expect(page).toHaveURL(/\/catalog\/\?q=050$/)
      await expect(titles).toHaveText([/^sample\/050/])
      await expect(page.getByRole('navigation', { name: 'Result pages' })).toHaveCount(0)
      expect(urls).toHaveLength(1)
      await page.goto('/catalog/?page=99')
      await expect(page).toHaveURL(/page=2$/)
      await page.getByRole('button', { name: 'Previous' }).click()
      await expect(page).toHaveURL(/\/catalog\/$/)
    })

    test('copy uses the exact inspected tree for root and selector', async ({ page, context }) => {
      await context.grantPermissions(['clipboard-read', 'clipboard-write'])
      await serveCatalog(page)
      await page.goto('/catalog/')
      const { rows, query } = controls(page)
      for (const [i, plugin] of [kit, tools].entries()) {
        const item = rows.first()
        const command = "acr install '" + plugin.source + '@' + plugin.commit + "'"
        const link = item.getByRole('link', { name: 'Inspect source for ' + names[i] })
        await expect(link).toHaveAttribute('href', 'https://github.com/acme/' +
          (i ? 'tools' : 'hooks-kit') + '/tree/' + plugin.commit + (i ? '/plugins/review' : ''))
        await expect(item.locator('.install code')).toHaveText(command)
        await expect(item.getByText('Copied', { exact: true })).toHaveCount(0)
        const copy = item.getByRole('button', { name: 'Copy pinned command for ' + names[i] })
        await copy.focus()
        await page.keyboard.press('Enter')
        await expect(copy).toBeFocused()
        await expect(item.getByRole('status')).toHaveText('Copied')
        expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(command)
        await query.fill('#review')
        await expect(rows).toHaveCount(1)
      }
    })

    test('clipboard denial leaves a selectable command and unexpected errors propagate', async ({ page }) => {
      await serveCatalog(page)
      await page.goto('/catalog/?q=hooks-kit')
      const item = controls(page).rows
      await expect(item).toHaveCount(1)
      await page.evaluate(() => {
        navigator.clipboard.writeText = async () => { throw new DOMException('Denied', 'NotAllowedError') }
      })
      await item.getByRole('button').click()
      await expect(item.getByRole('status')).toContainText('manually')
      await expect(item.getByRole('textbox')).toHaveJSProperty('readOnly', true)
      await page.evaluate(() => {
        navigator.clipboard.writeText = async () => { throw new Error('Unexpected copy error') }
      })
      const error = page.waitForEvent('pageerror')
      await item.getByRole('button').click()
      expect((await error).message).toBe('Unexpected copy error')
    })

    test('pending search, HTTP error and retry keep selection and status node', async ({ page }) => {
      const requests = await serveCatalog(page)
      /** @type {() => void} */
      let release = () => { throw new Error("Missing route gate") }
      const gate = new Promise(resolve => { release = () => resolve(undefined) })
      await page.route('**/catalog.json', async route => {
        await gate
        await route.fulfill({ status: 503, body: fixture })
      }, { times: 1 })
      await page.goto('/catalog/')
      const { query, status, sort, titles } = controls(page)
      await expect(status).toHaveText('Loading the catalog…')
      const original = await status.elementHandle()
      await expect(page.locator('#catalog [aria-busy]')).toHaveAttribute('aria-busy', 'true')
      await query.fill('acme')
      await sort.selectOption('checked')
      release()
      await expect(page.getByRole('alert')).toHaveText('The catalog is unavailable.')
      await expect(page.locator('.warn code')).toBeVisible()
      await page.getByRole('button', { name: 'Retry' }).click()
      await expect(titles).toHaveText([names[1], names[0]])
      await expect(query).toHaveValue('acme')
      await expect(sort).toHaveValue('checked')
      expect(await status.evaluate((node, first) => node === first, original)).toBe(true)
      expect(requests).toHaveLength(1)
    })

    test('empty snapshot keeps the generation time and README route', async ({ page }) => {
      await serveCatalog(page, data => ({ ...data, plugins: [] }))
      await page.goto('/catalog/?q=x&page=2')
      await expect(controls(page).status).toHaveText('This snapshot lists no plugins.')
      await expect(page.locator('.snapshot')).toBeVisible()
      await expect(page.getByText(/install reference in its README/)).toBeVisible()
      await expect(page.getByRole('navigation', { name: 'Result pages' })).toHaveCount(0)
      await fits(page)
    })

    test('unusable rows are omitted from counts, owners and actions', async ({ page }) => {
      await serveCatalog(page, data => ({ ...data, plugins: [
        { ...kit, source: 'github:x/y" onclick="bad' }, { ...tools, commit: '../bad' }, notes,
      ] }))
      await page.goto('/catalog/')
      await expect(controls(page).titles).toHaveText([names[3]])
      await expect(controls(page).status).toHaveText('1 plugin')
      await expect(page.locator('.install code')).toHaveText("acr install '" + notes.source + '@' + notes.commit + "'")
      await openFilters(page)
      await expect(page.getByRole('combobox', { name: 'Owner' }).locator('option')).toHaveText(['Any', 'sample'])
    })

    for (const [label, body] of [
      ['HTML', '<html>'],
      ['unsupported schema', JSON.stringify({ ...doc, schema_version: 2 })],
      ['unsupported row', JSON.stringify({ ...doc, plugins: [{ ...row, schema_version: 9 }] })],
      ['no installable rows', JSON.stringify({ ...doc, plugins: [{ ...row, commit: 'bad' }] })],
    ]) {
      test(label + ' triggers recovery', async ({ page }) => {
        await serveCatalog(page, undefined, { body })
        await page.goto('/catalog/')
        await expect(page.getByRole('alert')).toContainText('unavailable')
        await expect(page.getByRole('button', { name: 'Retry' })).toBeVisible()
        await expect(controls(page).rows).toHaveCount(0)
      })
    }

    test('redirect is refused and an aborted retry can recover', async ({ page }) => {
      const urls = await serveCatalog(page)
      await page.route('**/catalog.json', route => route.abort(), { times: 1 })
      await page.route('**/catalog.json', route => route.fulfill({ status: 302, headers: { location: '/mirror/catalog.json' } }), { times: 1 })
      await page.goto('/catalog/')
      await expect(page.getByRole('alert')).toContainText('unavailable')
      expect(urls).toEqual([])
      await page.getByText('Retry').press('Enter')
      await expect(page.getByRole('alert')).toContainText('unavailable')
      const heading = page.getByRole('heading', { name: /^Results/ })
      await expect(heading).toBeVisible()
      await expect(heading).toBeFocused()
      await expect(heading).toHaveCSS('outline-style', 'solid')
      await page.getByText('Retry').press('Enter')
      await expect(controls(page).titles).toHaveText(names)
      await expect(heading).toBeFocused()
    })

    test('age boundary, partial counts and combined warnings survive filtering', async ({ page }) => {
      for (const [iso, partial, warning] of /** @type {[string, boolean, string][]} */ ([
        ['2026-12-22T12:00:00Z', false, 'Snapshot generated'],
        ['2026-12-22T11:59:59Z', false, 'Snapshot may be out of date.'],
        ['unreadable', false, 'Snapshot age unknown.'],
        [doc.generated_at, true, 'Snapshot generated'],
        ['2026-12-21T12:00:00Z', true, 'Snapshot may be out of date.'],
      ])) {
        await serveCatalog(page, data => ({ ...data, generated_at: iso, partial }))
        await page.goto('/catalog/')
        const { status, query, rows } = controls(page)
        await expect(rows).toHaveCount(4)
        await expect(status).toHaveText(partial ? '4 plugins in this snapshot' : '4 plugins')
        await expect(page.locator('#catalog-app p').filter({ hasText: warning })).toBeVisible()
        await expect(page.getByText(/Partial snapshot/)).toHaveCount(partial ? 1 : 0)
        if (partial) {
          await query.fill('absent')
          await expect(rows).toHaveCount(0)
          await expect(page.getByText(/Partial snapshot/)).toBeVisible()
          await expect(page.locator('#catalog-app p').filter({ hasText: warning })).toBeVisible()
        }
        await fits(page)
        await page.unroute('**/catalog.json')
      }
    })

    test('static guidance survives disabled scripts', async ({ browser }) => {
      const page = await browser.newPage({ javaScriptEnabled: false, viewport: { width, height: 900 } })
      await page.goto('/catalog/')
      const main = page.getByRole('main')
      for (const text of ['Listings have no security review', 'Search needs scripts', 'acr install owner/repo',
        "acr install 'github:owner/repo@COMMIT'", 'full SHA']) await expect(main).toContainText(text)
      await expect(main.locator('a[href*="dependencies.md#"]')).toBeVisible()
      await expect(main.locator('a[href*="plugin-authoring.md#"]')).toBeVisible()
      await fits(page)
      await page.close()
    })
  })
}

import { readFileSync } from 'node:fs'
import { test, expect } from '@playwright/test'

// The catalog is only ever served from this fixture; no test reads the network.
const fixture = readFileSync(new URL('./tests/fixtures/catalog.json', import.meta.url), 'utf8')
const now = new Date('2026-12-24T12:00:00Z')
const unifi = 'github:jbaruch/agentic-unifi'
const unifiCommit = '1590a815d68ce21dc79f9c0a008ef0b664f324f1'

/**
 * Serves catalog.json and counts requests for it.
 * @param {import('@playwright/test').Page} page
 * @param {(catalog: any) => any} [change]
 * @param {{ status?: number, body?: string }} [override]
 */
async function serveCatalog(page, change = catalog => catalog, override = {}) {
  const requests = { count: 0 }
  await page.clock.setFixedTime(now)
  await page.route('**/catalog.json', route => {
    requests.count++
    const body = override.body ?? JSON.stringify(change(JSON.parse(fixture))) + '\n'
    return route.fulfill({ status: override.status ?? 200, contentType: 'application/json', body })
  })
  return requests
}

/**
 * Opens the page with the staged catalog section revealed, as launch will.
 * @param {import('@playwright/test').Page} page
 * @param {string} [path]
 */
async function visit(page, path = '/') {
  await page.goto(path)
  await page.evaluate(() => document.getElementById('catalog')?.removeAttribute('hidden'))
}

/** @param {import('@playwright/test').Page} page */
function catalogSection(page) {
  return page.locator('#catalog')
}

test('the catalog is staged: hidden and not linked until launch', async ({ page }) => {
  await page.goto('/')
  await expect(page.locator('#catalog')).toBeHidden()
  await expect(page.locator('a[href="#catalog"]')).toHaveCount(0)
})

test('the catalog downloads once, on first use', async ({ page }) => {
  const requests = await serveCatalog(page)
  await visit(page, '/#catalog')
  expect(requests.count).toBe(0)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(catalog.getByRole('listitem')).toHaveCount(1)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('acme')
  await catalog.getByLabel('Artifact type').selectOption('hooks')
  await expect(catalog.getByRole('listitem')).toHaveCount(1)
  expect(requests.count).toBe(1)
})

test('search matches owner, repository, selector and description with an artifact filter', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  const search = catalog.getByRole('searchbox', { name: 'Search plugins' })
  const items = catalog.getByRole('listitem')
  await search.fill('')
  await expect(items.getByRole('heading')).toHaveText([
    'github:acme/hooks-kit', 'github:acme/tools#review', unifi,
  ])
  for (const [query, expected] of [
    ['ACME', ['github:acme/hooks-kit', 'github:acme/tools#review']],
    ['AGENTIC-UNIFI', [unifi]],
    ['review', ['github:acme/tools#review']],
    ['unifi network', [unifi]],
    ['shell', ['github:acme/hooks-kit']],
  ]) {
    await search.fill(String(query))
    await expect(items.getByRole('heading')).toHaveText(/** @type {string[]} */ (expected))
  }
  await search.fill('acme')
  for (const [type, expected] of [
    ['skills', ['github:acme/tools#review']],
    ['rules', ['github:acme/hooks-kit', 'github:acme/tools#review']],
    ['scripts', ['github:acme/hooks-kit']],
    ['hooks', ['github:acme/hooks-kit']],
  ]) {
    await catalog.getByLabel('Artifact type').selectOption(type)
    await expect(items.getByRole('heading')).toHaveText(expected)
  }
  await catalog.getByLabel('Artifact type').selectOption('skills')
  await search.fill('hooks-kit')
  await expect(catalog.getByText('No plugins match your search.')).toBeVisible()
  await expect(items).toHaveCount(0)
})

test('a result shows every declared field and the exact source tree', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('acme')
  const hooks = catalog.getByRole('listitem').filter({ hasText: 'acme/hooks-kit' })
  await expect(hooks.getByRole('link')).toHaveAttribute('href', 'https://github.com/acme/hooks-kit/tree/' + 'a'.repeat(40))
  await expect(hooks).toContainText('Version2.0.0')
  await expect(hooks).toContainText('Tagv2.0.0')
  await expect(hooks).toContainText('Only darwin, linux')
  await expect(hooks).toContainText('Rulessafe-shell')
  await expect(hooks).toContainText('Scriptsscan-diff')
  await expect(hooks).toContainText('SkillsNone')
  await expect(hooks).toContainText('Hooksblock-secrets (pre-tool-use), block-secrets (session-start), notify (stop)')
  const review = catalog.getByRole('listitem').filter({ hasText: 'acme/tools#review' })
  await expect(review.getByRole('link')).toHaveAttribute(
    'href', 'https://github.com/acme/tools/tree/' + 'b'.repeat(40) + '/plugins/review')
  await expect(review).toContainText('No restriction')
  await expect(review).toContainText('Tag0.3.0-rc.1')
})

test('descriptions render as text and markup never runs', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('hooks-kit')
  const item = catalog.getByRole('listitem')
  await expect(item).toContainText('Guards <img src=x onerror="window.injected=1"> and <b>bold</b> shell calls')
  await expect(item.locator('img, b')).toHaveCount(0)
  expect(await page.evaluate(() => /** @type {any} */ (window).injected)).toBeUndefined()
})

test('copy offers only the source and commit install command', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  const command = `acr install '${unifi}@${unifiCommit}'`
  await expect(catalog.locator('.install code')).toHaveText(command)
  await catalog.getByRole('button', { name: 'Copy install command for ' + unifi }).click()
  await expect(catalog.getByRole('status').filter({ hasText: 'Copied' })).toBeVisible()
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(command)
  await expect(catalog.getByRole('link', { name: unifi })).toHaveAttribute(
    'href', 'https://github.com/jbaruch/agentic-unifi/tree/' + unifiCommit)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('acme/tools')
  await expect(catalog.locator('.install code')).toHaveText(`acr install 'github:acme/tools#review@${'b'.repeat(40)}'`)
})

test('the discovery notice and static guidance work without scripts', async ({ browser }) => {
  const page = await browser.newPage({ javaScriptEnabled: false })
  await visit(page, '/#catalog')
  const catalog = catalogSection(page)
  await expect(catalog).toContainText('Discovery only. No security review. Inspect the source first. Hooks and scripts can run code.')
  await expect(catalog).toContainText('Search needs scripts')
  await expect(catalog).toContainText('acr install owner/repo')
  await expect(catalog.getByRole('link', { name: 'publish or withdraw a listing' })).toHaveAttribute(
    'href', /docs\/plugin-authoring\.md#publish-to-and-withdraw-from-the-catalog$/)
  await page.close()
})

test('a snapshot older than 48 hours warns and rows past seven days are hidden', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('')
  await expect(catalog.getByText('This snapshot is stale')).toHaveCount(0)
  await expect(catalog.getByText('old/expired')).toHaveCount(0)
  await expect(catalog.getByText(/1 listing is hidden/)).toBeVisible()
  await expect(catalog.getByRole('listitem').filter({ hasText: 'agentic-unifi' })).toContainText('2 days ago')

  const stale = await page.context().newPage()
  await serveCatalog(stale, catalog => ({
    ...catalog,
    generated_at: '2026-12-21T11:59:59Z',
    plugins: catalog.plugins.map((/** @type {any} */ row) => ({ ...row, checked_at: '2026-12-21T00:00:00Z' })),
  }))
  await visit(stale)
  await stale.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(stale.locator('#catalog').getByText('This snapshot is stale')).toBeVisible()
  await expect(stale.locator('#catalog').getByText(/generated 3 days ago/)).toBeVisible()
  await expect(stale.locator('#catalog').getByRole('listitem')).toHaveCount(1)
})

test('exactly 48 hours is fresh and exactly seven days is still listed', async ({ page }) => {
  await serveCatalog(page, catalog => ({
    ...catalog,
    generated_at: '2026-12-22T12:00:00Z',
    plugins: catalog.plugins.map((/** @type {any} */ row) => ({ ...row, checked_at: '2026-12-17T12:00:00Z' })),
  }))
  await visit(page)
  await page.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('expired')
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(1)
  await expect(page.locator('#catalog').getByText('This snapshot is stale')).toHaveCount(0)
  await expect(page.locator('#catalog').getByText(/hidden/)).toHaveCount(0)
})

test('a partial snapshot is labelled', async ({ page }) => {
  await serveCatalog(page, catalog => ({ ...catalog, partial: true }))
  await visit(page)
  await page.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(page.locator('#catalog').getByText('This snapshot is partial.')).toBeVisible()
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(1)
})

test('an empty snapshot is not the same as no matches', async ({ page }) => {
  await serveCatalog(page, catalog => ({ ...catalog, plugins: [] }))
  await visit(page)
  await page.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('x')
  await expect(page.locator('#catalog').getByText('The catalog lists no plugins right now.')).toBeVisible()
})

/** @type {[string, { status?: number, body?: string, change?: (catalog: any) => any }][]} */
const unavailable = [
  ['a missing file', { status: 404, body: 'not found' }],
  ['a server error', { status: 503, body: '{}' }],
  ['text that is not JSON', { body: '<html>' }],
  ['an unsupported document version', { change: c => ({ ...c, schema_version: 2 }) }],
  ['a row with its own version', { change: c => ({ ...c, plugins: c.plugins.map((/** @type {any} */ p) => ({ ...p, schema_version: 1 })) }) }],
  ['an unknown document field', { change: c => ({ ...c, extra: true }) }],
  ['a missing partial flag', { change: c => { const copy = { ...c }; delete copy.partial; return copy } }],
  ['unsorted rows', { change: c => ({ ...c, plugins: [...c.plugins].reverse() }) }],
  ['duplicate sources', { change: c => ({ ...c, plugins: [c.plugins[0], c.plugins[0]] }) }],
  ['a short commit', { change: c => ({ ...c, plugins: [{ ...c.plugins[0], commit: 'abc123' }] }) }],
  ['a tag that does not name the version', { change: c => ({ ...c, plugins: [{ ...c.plugins[0], tag: 'v9.9.9' }] }) }],
  ['a source outside GitHub', { change: c => ({ ...c, plugins: [{ ...c.plugins[0], source: 'npm:left-pad' }] }) }],
  ['a description with a control character', { change: c => ({ ...c, plugins: [{ ...c.plugins[0], description: 'bad\u0007' }] }) }],
  ['an unsorted hook list', { change: c => ({ ...c, plugins: [{ ...c.plugins[0], hooks: [...c.plugins[0].hooks].reverse() }] }) }],
  ['a check after the snapshot', { change: c => ({ ...c, plugins: [{ ...c.plugins[0], checked_at: '2026-12-25T00:00:00Z' }] }) }],
  ['a body over 500,000 bytes', { body: fixture.trimEnd() + ' '.repeat(500_000) + '\n' }],
]
for (const [label, { change, ...override }] of unavailable) {
  test(`${label} leaves the catalog unavailable but not installation`, async ({ page }) => {
    await serveCatalog(page, change, override)
    await visit(page)
    const catalog = catalogSection(page)
    await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
    await expect(catalog.getByRole('alert')).toContainText('The catalog is unavailable.')
    await expect(catalog.getByRole('alert')).toContainText('acr install owner/repo')
    await expect(catalog.getByRole('listitem')).toHaveCount(0)
    await expect(catalog.getByText('No plugins match')).toHaveCount(0)
  })
}

test('a failed request is unavailable', async ({ page }) => {
  await page.route('**/catalog.json', route => route.abort())
  await visit(page)
  await page.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(page.locator('#catalog').getByRole('alert')).toContainText('The catalog is unavailable.')
})

test('keyboard users can search, filter and copy', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).focus()
  await page.keyboard.type('acme')
  await page.keyboard.press('Tab')
  await expect(catalog.getByLabel('Artifact type')).toBeFocused()
  // The native select handles its own keys, so choose the option directly.
  await catalog.getByLabel('Artifact type').selectOption('rules')
  await expect(catalog.getByRole('listitem')).toHaveCount(2)
  await page.keyboard.press('Tab')
  await expect(catalog.getByRole('button', { name: 'Search' })).toBeFocused()
  await page.keyboard.press('Tab')
  await expect(catalog.getByRole('link', { name: 'github:acme/hooks-kit' })).toBeFocused()
  await page.keyboard.press('Tab')
  await page.keyboard.press('Enter')
  await expect(catalog.getByText('Copied')).toBeVisible()
})

test('the catalog fits a 320 pixel screen', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 720 })
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('acme')
  await expect(catalog.getByRole('listitem')).toHaveCount(2)
  await catalog.getByRole('button', { name: /Copy install command for github:acme\/hooks-kit/ }).scrollIntoViewIfNeeded()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(320)
  const box = await catalog.getByRole('button', { name: 'Search' }).boundingBox()
  expect(box?.height).toBeGreaterThanOrEqual(44)
})

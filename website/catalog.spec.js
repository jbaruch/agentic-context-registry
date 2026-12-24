import { readFileSync } from 'node:fs'
import { test, expect } from '@playwright/test'

// The catalog is only ever served from this fixture; no test reads the network.
const fixture = readFileSync(new URL('./tests/fixtures/catalog.json', import.meta.url), 'utf8')
const now = new Date('2026-12-24T12:00:00Z')
const unifi = 'github:jbaruch/agentic-unifi'
const unifiCommit = '1590a815d68ce21dc79f9c0a008ef0b664f324f1'

/**
 * A fixture catalog of exactly `bytes` ASCII bytes, of rows with long descriptions.
 * @param {number} bytes
 */
function sized(bytes) {
  const catalog = { ...JSON.parse(fixture), plugins: [] }
  const template = JSON.parse(fixture).plugins.find((/** @type {any} */ row) => row.source === unifi)
  /** @param {number} i @param {number} length */
  const row = (i, length) => ({
    ...template, source: 'github:acme/p' + String(i).padStart(4, '0'), description: 'a'.repeat(length),
  })
  const envelope = JSON.stringify(catalog).length + 1
  const bare = JSON.stringify(row(0, 0)).length
  // Each row adds its bytes and a comma, except the first.
  const count = Math.ceil((bytes - envelope + 1) / (bare + 1 + 512))
  const letters = bytes - envelope + 1 - count * (bare + 1)
  catalog.plugins = Array.from({ length: count }, (_, i) =>
    row(i + 1, Math.floor(letters / count) + (i < letters % count ? 1 : 0)))
  const result = JSON.stringify(catalog) + '\n'
  if (result.length !== bytes) throw new Error(`sized catalog is ${result.length} bytes`)
  return result
}

/**
 * Serves catalog.json and records the URLs requested for it.
 * @param {import('@playwright/test').Page} page
 * @param {(catalog: any) => any} [change]
 * @param {{ status?: number, body?: string | Buffer }} [override]
 */
async function serveCatalog(page, change = catalog => catalog, override = {}) {
  /** @type {string[]} */
  const urls = []
  await page.clock.setFixedTime(now)
  await page.route('**/catalog.json', route => {
    urls.push(route.request().url())
    const body = override.body ?? JSON.stringify(change(JSON.parse(fixture))) + '\n'
    return route.fulfill({ status: override.status ?? 200, contentType: 'application/json', body })
  })
  return urls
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

/** @param {import('@playwright/test').Page} page @param {string} text */
async function searchFor(page, text) {
  await catalogSection(page).getByRole('searchbox', { name: 'Search plugins' }).fill(text)
}

test('the catalog is staged: hidden and not linked until launch', async ({ page }) => {
  await page.goto('/')
  await expect(page.locator('#catalog')).toBeHidden()
  await expect(page.locator('a[href="#catalog"]')).toHaveCount(0)
})

test('the catalog downloads once, on first use', async ({ page }) => {
  const urls = await serveCatalog(page)
  await visit(page, '/#catalog')
  expect(urls).toEqual([])
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(catalog.getByRole('listitem')).toHaveCount(1)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('acme')
  await catalog.getByLabel('Artifact type').selectOption('hooks')
  await expect(catalog.getByRole('listitem')).toHaveCount(1)
  expect(urls).toEqual([new URL('catalog.json', page.url()).href])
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
    ['review', ['github:acme/tools#review']], // selector only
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
  await expect(review).toContainText('Skillspr-review')
  await searchFor(page, 'unifi')
  await expect(catalog.getByRole('listitem')).toContainText(
    'Skillsunifi-doctor, unifi-network, unifi-protect, unifi-security')
  await expect(catalog.getByText('This snapshot is partial.')).toHaveCount(0)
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
  const selected = `acr install 'github:acme/tools#review@${'b'.repeat(40)}'`
  await expect(catalog.locator('.install code')).toHaveText(selected)
  await catalog.getByRole('button', { name: 'Copy install command for github:acme/tools#review' }).click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(selected)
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

test('exactly 48 hours is fresh and exactly seven days is expired', async ({ page }) => {
  await serveCatalog(page, catalog => ({
    ...catalog,
    generated_at: '2026-12-22T12:00:00Z',
    plugins: catalog.plugins.map((/** @type {any} */ row) => ({
      ...row, checked_at: row.source === unifi ? '2026-12-17T12:00:01Z' : '2026-12-17T12:00:00Z',
    })),
  }))
  await visit(page)
  await searchFor(page, '')
  await expect(page.locator('#catalog').getByRole('listitem').getByRole('heading')).toHaveText([unifi])
  await expect(page.locator('#catalog').getByText('This snapshot is stale')).toHaveCount(0)
  await expect(page.locator('#catalog').getByText(/3 listings are hidden/)).toBeVisible()
})

test('a new search uses the current time, not the download time', async ({ page }) => {
  const urls = await serveCatalog(page)
  await visit(page)
  await searchFor(page, 'unifi')
  await expect(page.locator('#catalog').getByRole('listitem')).toContainText('2 days ago')
  await page.clock.setFixedTime('2026-12-29T03:17:00Z')
  await searchFor(page, 'agentic-unifi')
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(0)
  await expect(page.locator('#catalog').getByText('This snapshot is stale')).toBeVisible()
  expect(urls).toHaveLength(1)
})

test('returning to the tab rechecks ages against the clock', async ({ page }) => {
  const urls = await serveCatalog(page)
  await visit(page)
  await searchFor(page, 'unifi')
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(1)
  await page.clock.setFixedTime('2026-12-29T03:17:00Z')
  await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')))
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(0)
  await expect(page.locator('#catalog').getByText('This snapshot is stale')).toBeVisible()
  await expect(page.locator('#catalog').getByText(/2 listings are hidden/)).toBeVisible()
  expect(urls).toHaveLength(1)
})

test('a visible tab rechecks ages every minute', async ({ page }) => {
  await page.clock.install({ time: now })
  const urls = await serveCatalog(page)
  await visit(page)
  await searchFor(page, 'unifi')
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(1)
  await page.clock.setFixedTime('2026-12-29T03:17:00Z')
  await page.clock.runFor(60_000)
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(0)
  await expect(page.locator('#catalog').getByText('This snapshot is stale')).toBeVisible()
  expect(urls).toHaveLength(1)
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

/** @param {(row: any) => any} change */
const firstRow = change => (/** @type {any} */ c) => ({ ...c, plugins: [change(c.plugins[0])] })
/** @param {string} description */
const describe = description => firstRow(row => ({ ...row, description }))
/** @param {string} value */
const source = value => firstRow(row => ({ ...row, source: value }))

/** @type {[string, { status?: number, body?: string | Buffer, change?: (catalog: any) => any }][]} */
const unavailable = [
  ['a missing file', { status: 404, body: 'not found' }],
  ['a server error with a valid body', { status: 503, body: fixture }],
  ['text that is not JSON', { body: '<html>' }],
  ['an unsupported document version', { change: c => ({ ...c, schema_version: 2 }) }],
  ['a row without its version', { change: firstRow(row => { const copy = { ...row }; delete copy.schema_version; return copy }) }],
  ['an unsupported row version', { change: firstRow(row => ({ ...row, schema_version: 2 })) }],
  ['a row version after its source', { body: fixture.replace('{"schema_version":1,"source":"github:acme/hooks-kit"', '{"source":"github:acme/hooks-kit","schema_version":1') }],
  ['an unknown document field', { change: c => ({ ...c, extra: true }) }],
  ['a missing partial flag', { change: c => { const copy = { ...c }; delete copy.partial; return copy } }],
  ['a partial flag that is a string', { change: c => ({ ...c, partial: 'false' }) }],
  ['unsorted rows', { change: c => ({ ...c, plugins: [...c.plugins].reverse() }) }],
  ['duplicate sources', { change: c => ({ ...c, plugins: [c.plugins[0], c.plugins[0]] }) }],
  // Canonical form
  ['a duplicate key', { body: fixture.replace('"partial":false', '"partial":true,"partial":false') }],
  ['reordered fields', { body: fixture.replace('"generated_at":"2026-12-24T03:17:00Z","partial":false', '"partial":false,"generated_at":"2026-12-24T03:17:00Z"') }],
  ['no trailing newline', { body: fixture.trimEnd() }],
  ['indented JSON', { body: JSON.stringify(JSON.parse(fixture), null, 1) + '\n' }],
  ['a byte-order mark', { body: '\ufeff' + fixture }],
  ['malformed UTF-8', { body: Buffer.from(Buffer.from(fixture.replace('Checklist', 'Check\u00e9list')).filter(byte => byte !== 0xc3)) }],
  ['HTML-escaped description text', { body: fixture.replace('Guards <img', 'Guards \\u003cimg') }],
  ['an empty description', { change: describe('') }],
  ['an empty OS list', { change: firstRow(row => ({ ...row, os: [] })) }],
  ['a hook with three strings', { change: firstRow(row => ({ ...row, hooks: [['notify', 'stop', 'extra']] })) }],
  // Dates
  ['an impossible check date', { change: firstRow(row => ({ ...row, checked_at: '2026-02-30T00:00:00Z' })) }],
  ['a generated time with an offset', { change: c => ({ ...c, generated_at: '2026-12-24T03:17:00+00:00' }) }],
  ['a check after the snapshot', { change: firstRow(row => ({ ...row, checked_at: '2026-12-25T00:00:00Z' })) }],
  // Identity and release
  ['a repository ID with a leading zero', { change: firstRow(row => ({ ...row, repository_id: '01001' })) }],
  ['a 20-digit repository ID', { change: firstRow(row => ({ ...row, repository_id: '1' + '0'.repeat(19) })) }],
  ['a version that is not SemVer', { change: firstRow(row => ({ ...row, version: '2.0', tag: 'v2.0' })) }],
  ['a tag that does not name the version', { change: firstRow(row => ({ ...row, tag: 'v9.9.9' })) }],
  ['a short commit', { change: firstRow(row => ({ ...row, commit: 'abc123' })) }],
  ['an uppercase commit', { change: firstRow(row => ({ ...row, commit: 'A'.repeat(40) })) }],
  // Source grammar from internal/packageref/source.go
  ['a source outside GitHub', { change: source('npm:left-pad') }],
  ['an uppercase owner', { change: source('github:Acme/tools') }],
  ['an underscore selector', { change: source('github:acme/tools#BAD_NAME') }],
  ['a dotted selector', { change: source('github:acme/tools#bad.slug') }],
  ['a repository ending in a dot', { change: source('github:acme/tools.') }],
  // Descriptions
  ['a description over 512 characters', { change: describe('a'.repeat(513)) }],
  ['a description with a control character', { change: describe('bad\u0007') }],
  ['a description with a format character', { change: describe('zero\ufeffwidth') }],
  ['a description with uncollapsed spaces', { change: describe('two  spaces') }],
  ['a description with a local path', { change: describe('See /Users/example/private') }],
  ['a description with a Windows path', { change: describe('Open C:\\Users\\me') }],
  ['a description with a GitHub token', { change: describe('token ghp_' + 'a'.repeat(36)) }],
  ['a description with an API key', { change: describe('key sk-' + 'a'.repeat(20)) }],
  // Go's ASCII \b sees a word start after the Kelvin sign, so Go rejects this too.
  ['a description with a Kelvin-sign key', { change: describe('x\u212aAKIA' + '0'.repeat(12)) }],
  // Lists
  ['an unknown operating system', { change: firstRow(row => ({ ...row, os: ['macos'] })) }],
  ['unsorted operating systems', { change: firstRow(row => ({ ...row, os: ['linux', 'darwin'] })) }],
  ['an uppercase rule ID', { change: firstRow(row => ({ ...row, rules: ['Safe-shell'] })) }],
  ['a script ID with a double hyphen', { change: firstRow(row => ({ ...row, scripts: ['scan--diff'] })) }],
  ['unsorted skills', { change: firstRow(row => ({ ...row, skills: ['b-skill', 'a-skill'] })) }],
  ['an unsupported hook event', { change: firstRow(row => ({ ...row, hooks: [['notify', 'on-save']] })) }],
  ['an invalid hook ID', { change: firstRow(row => ({ ...row, hooks: [['Notify', 'stop']] })) }],
  ['hook events out of order for one ID', { change: firstRow(row => ({ ...row, hooks: [['block-secrets', 'session-start'], ['block-secrets', 'pre-tool-use']] })) }],
  ['an unsorted hook list', { change: firstRow(row => ({ ...row, hooks: [...row.hooks].reverse() })) }],
  ['duplicate hooks', { change: firstRow(row => ({ ...row, hooks: [['notify', 'stop'], ['notify', 'stop']] })) }],
  ['500,001 bytes in 500,000 characters', { body: sized(500_000).replace('"description":"a', '"description":"\u00e9') }],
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
  await searchFor(page, 'unifi')
  await expect(page.locator('#catalog').getByRole('alert')).toContainText('The catalog is unavailable.')
})

test('a redirected request is unavailable and not followed', async ({ page }) => {
  await serveCatalog(page)
  await page.route('**/catalog.json', (route, request) => new URL(request.url()).pathname === '/catalog.json'
    ? route.fulfill({ status: 302, headers: { location: '/mirror/catalog.json' } })
    : route.fallback())
  /** @type {string[]} */
  const requested = []
  page.on('request', request => { requested.push(new URL(request.url()).pathname) })
  await visit(page)
  await searchFor(page, 'unifi')
  await expect(page.locator('#catalog').getByRole('alert')).toContainText('The catalog is unavailable.')
  expect(requested).toContain('/catalog.json')
  expect(requested).not.toContain('/mirror/catalog.json')
})

test('a description Go accepts despite Unicode case folding is accepted', async ({ page }) => {
  // Go's ASCII \b finds no word start before ſ, so this is not an sk- key.
  await serveCatalog(page, describe('Use \u017fk-' + 'a'.repeat(16) + ' keys'))
  await visit(page)
  await searchFor(page, 'hooks-kit')
  await expect(page.locator('#catalog').getByRole('listitem')).toContainText('Use \u017fk-' + 'a'.repeat(16) + ' keys')
})

test('a description of 512 characters is accepted', async ({ page }) => {
  await serveCatalog(page, describe('\u00e9'.repeat(512)))
  await visit(page)
  await searchFor(page, 'hooks-kit')
  await expect(page.locator('#catalog').getByRole('listitem')).toContainText('\u00e9'.repeat(512))
})

test('a document of exactly 500,000 bytes is accepted', async ({ page }) => {
  await serveCatalog(page, undefined, { body: sized(500_000) })
  await visit(page)
  await searchFor(page, 'acme/p0001')
  await expect(page.locator('#catalog').getByRole('listitem')).toHaveCount(1)
  await expect(page.locator('#catalog').getByRole('alert')).toHaveCount(0)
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

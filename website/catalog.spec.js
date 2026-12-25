import { readFileSync } from 'node:fs'
import { test, expect } from '@playwright/test'
import { age, isInstallable, parseCatalog, search } from './catalog.js'

// The catalog is only ever served from this fixture; no test reads the network.
const fixture = readFileSync(new URL('./tests/fixtures/catalog.json', import.meta.url), 'utf8')
const now = new Date('2026-12-24T12:00:00Z')
const unifi = 'github:jbaruch/agentic-unifi'
const unifiCommit = '1590a815d68ce21dc79f9c0a008ef0b664f324f1'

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

test('search matches source, description and artifact IDs with an artifact filter', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  const search = catalog.getByRole('searchbox', { name: 'Search plugins' })
  const items = catalog.getByRole('listitem')
  await search.fill('')
  await expect(items.getByRole('heading')).toHaveText([
    'github:acme/hooks-kit', 'github:acme/tools#review', unifi, 'github:sample/notes',
  ])
  for (const [query, expected] of [
    ['ACME', ['github:acme/hooks-kit', 'github:acme/tools#review']],
    ['AGENTIC-UNIFI', [unifi]],
    ['#review', ['github:acme/tools#review']],
    ['github:acme/hooks-kit', ['github:acme/hooks-kit']],
    ['acr install github:acme/hooks-kit', ['github:acme/hooks-kit']],
    ['unifi network', [unifi]],
    ['shell', ['github:acme/hooks-kit']],
    ['pr-review', ['github:acme/tools#review']],
    ['safe-shell', ['github:acme/hooks-kit']],
    ['scan-diff', ['github:acme/hooks-kit']],
    ['BLOCK-SECRETS', ['github:acme/hooks-kit']],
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
  await expect(catalog.getByRole('status')).toHaveText('No plugins match your search.')
  await expect(items).toHaveCount(0)
})

test('the same status announces loading, results, no matches and recovery', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  const status = catalogSection(page).getByRole('status').and(page.locator('p'))
  await expect(status).toBeEmpty()
  const original = await status.elementHandle()
  await page.route('**/catalog.json', async route => {
    await expect(status).toHaveText('Loading the catalog…')
    expect(await status.evaluate((node, first) => node === first, original)).toBe(true)
    await route.fallback()
  })
  await searchFor(page, 'acme')
  await expect(status).toHaveText('Showing 2 plugins.')
  expect(await status.evaluate((node, first) => node === first, original)).toBe(true)
  await searchFor(page, 'zzz')
  await expect(status).toHaveText('No plugins match your search.')
  expect(await status.evaluate((node, first) => node === first, original)).toBe(true)
  await searchFor(page, 'unifi')
  await expect(status).toHaveText('Showing 1 plugin.')
  expect(await status.evaluate((node, first) => node === first, original)).toBe(true)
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
  await expect(review.getByText('Tag').locator('..')).toHaveText('Tag0.3.0')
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

test('copy offers the unpinned install command', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  const command = `acr install ${unifi}`
  await expect(catalog.locator('.install code')).toHaveText(command)
  await catalog.getByRole('button', { name: 'Copy install command for ' + unifi }).click()
  await expect(catalog.getByRole('status').filter({ hasText: 'Copied' })).toBeVisible()
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(command)
  await expect(catalog.getByRole('link', { name: unifi })).toHaveAttribute(
    'href', 'https://github.com/jbaruch/agentic-unifi/tree/' + unifiCommit)
  await catalog.getByRole('searchbox', { name: 'Search plugins' }).fill('acme/tools')
  const selected = 'acr install github:acme/tools#review'
  await expect(catalog.locator('.install code')).toHaveText(selected)
  await catalog.getByRole('button', { name: 'Copy install command for github:acme/tools#review' }).click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(selected)
})

for (const failure of ['denied', 'type error', 'missing clipboard']) {
  test(`copy suggests manual selection on ${failure}`, async ({ page }) => {
    await serveCatalog(page)
    await visit(page)
    await searchFor(page, 'unifi')
    await page.evaluate(reason => {
      const clipboard = {
        async writeText() {
          if (reason === 'denied') throw new DOMException('Denied', 'NotAllowedError')
          throw new TypeError('Cannot write')
        },
      }
      Object.defineProperty(navigator, 'clipboard', { value: reason === 'missing clipboard' ? undefined : clipboard })
    }, failure)
    const row = catalogSection(page).getByRole('listitem')
    await row.getByRole('button').click()
    await expect(row.getByRole('status')).toContainText('Select the command')
    await expect(row.locator('.install code')).toHaveText(`acr install ${unifi}`)
  })
}

test('copy propagates unexpected errors', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  await searchFor(page, 'unifi')
  await page.evaluate(() => {
    navigator.clipboard.writeText = async () => { throw new Error('Unexpected copy error') }
  })
  const error = page.waitForEvent('pageerror')
  await catalogSection(page).getByRole('listitem').getByRole('button').click()
  expect((await error).message).toBe('Unexpected copy error')
})

test('the discovery notice and static guidance work without scripts', async ({ browser }) => {
  const page = await browser.newPage({ javaScriptEnabled: false })
  await visit(page, '/#catalog')
  const catalog = catalogSection(page)
  await expect(catalog).toContainText('Discovery only. No security review. Inspect the source first. Hooks and scripts can run code.')
  await expect(catalog).toContainText('Search needs scripts')
  await expect(catalog).toContainText('acr install owner/repo')
  await expect(catalog.getByRole('link', { name: 'read about the catalog' })).toHaveAttribute(
    'href', /docs\/plugin-authoring\.md#the-plugin-catalog$/)
  await page.close()
})

test('a snapshot older than 48 hours warns and exactly 48 hours does not', async ({ page }) => {
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  await searchFor(page, '')
  await expect(catalog.getByText('This snapshot is stale')).toHaveCount(0)
  await expect(catalog.getByRole('listitem').filter({ hasText: 'agentic-unifi' })).toContainText('2 days ago')

  const stale = await page.context().newPage()
  await serveCatalog(stale, catalog => ({ ...catalog, generated_at: '2026-12-22T11:59:59Z' }))
  await visit(stale)
  await stale.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(stale.locator('#catalog').getByText(/This snapshot is stale.*generated 2 days ago/)).toBeVisible()

  const boundary = await page.context().newPage()
  await serveCatalog(boundary, catalog => ({ ...catalog, generated_at: '2026-12-22T12:00:00Z' }))
  await visit(boundary)
  await boundary.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(boundary.locator('#catalog').getByRole('listitem')).toHaveCount(1)
  await expect(boundary.locator('#catalog').getByText('This snapshot is stale')).toHaveCount(0)
})

test('an unparsable generation time counts as stale', async ({ page }) => {
  await serveCatalog(page, catalog => ({ ...catalog, generated_at: 'yesterday' }))
  await visit(page)
  await page.locator('#catalog').getByRole('searchbox', { name: 'Search plugins' }).fill('unifi')
  await expect(page.locator('#catalog').getByText('This snapshot is stale')).toBeVisible()
})

test('Copied stays off a different plugin after filtering', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await serveCatalog(page)
  await visit(page)
  const catalog = catalogSection(page)
  const box = catalog.getByRole('searchbox', { name: 'Search plugins' })
  await box.fill('acme')
  await catalog.getByRole('button', { name: 'Copy install command for github:acme/hooks-kit' }).click()
  await expect(catalog.getByText('Copied')).toBeVisible()
  await box.fill('acme/tools')
  await expect(catalog.getByRole('listitem')).toHaveCount(1)
  await expect(catalog.getByText('Copied')).toHaveCount(0)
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
  await expect(catalogSection(page).getByRole('status')).toHaveText('The catalog lists no plugins right now.')
})

test('an unusable snapshot leaves the catalog unavailable but not installation', async ({ page }) => {
  await serveCatalog(page, undefined, { body: '<html>' })
  await visit(page)
  const catalog = catalogSection(page)
  await searchFor(page, 'unifi')
  await expect(catalog.getByRole('alert')).toContainText('The catalog is unavailable.')
  await expect(catalog.getByRole('alert')).toContainText('acr install owner/repo')
  await expect(catalog.getByRole('listitem')).toHaveCount(0)
  await expect(catalog.getByText('No plugins match')).toHaveCount(0)
})

test('a failed response with a valid body leaves the catalog unavailable', async ({ page }) => {
  await serveCatalog(page, undefined, { status: 500 })
  await visit(page)
  const catalog = catalogSection(page)
  await searchFor(page, 'unifi')
  await expect(catalog.getByRole('alert')).toContainText('The catalog is unavailable.')
  await expect(catalog.getByRole('listitem')).toHaveCount(0)
})

test('a row with a bad source or commit is left out', async ({ page }) => {
  await serveCatalog(page, catalog => ({
    ...catalog,
    plugins: [
      { ...catalog.plugins[0], source: 'github:acme/x" onclick="alert(1)', hooks: 'junk', description: 7 },
      { ...catalog.plugins[1], commit: '../../evil' },
      catalog.plugins[2],
    ],
  }))
  await visit(page)
  const catalog = catalogSection(page)
  await searchFor(page, '')
  await expect(catalog.getByRole('listitem').getByRole('heading')).toHaveText([unifi])
  await expect(catalog.getByText('onclick')).toHaveCount(0)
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

const row = { schema_version: 1, source: 'github:acme/tools#review', commit: 'b'.repeat(40) }
const doc = { schema_version: 1, generated_at: '2026-12-24T03:17:00Z', partial: false, plugins: [row] }

for (const [label, text] of /** @type {[string, string][]} */ ([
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

test('search and age tolerate rows with unexpected fields', () => {
  const rows = /** @type {any[]} */ ([row, { ...row, source: 7, skills: 'x' }, { ...row, skills: ['a'] }])
  expect(search(rows, 'REVIEW', '')).toHaveLength(2)
  expect(search(rows, '', 'skills')).toHaveLength(1)
  expect(age('not a time', now.getTime())).toBe('at an unknown time')
})

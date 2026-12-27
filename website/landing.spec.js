import { test, expect } from '@playwright/test'

test('the agent guide is served at /llms.txt', async ({ request }) => {
  const response = await request.get('/llms.txt')
  expect(response.ok()).toBe(true)
  expect(response.headers()['content-type']).toMatch(/^text\/plain\b/)
  const text = await response.text()
  expect(text).toContain('acr skill show reference')
  expect(text).not.toMatch(/^## (?!Docs$)/m)
})

test('agent setup is visible without scripts', async ({ browser }) => {
  const page = await browser.newPage({ javaScriptEnabled: false })
  await page.goto('/')
  const agents = page.getByRole('region', { name: 'For agents' })
  await expect(agents.getByRole('heading', { name: 'For agents' })).toBeVisible()
  await expect(agents.getByText('acr skill setup', { exact: true })).toBeVisible()
  await expect(agents.getByRole('link', { name: 'llms.txt' })).toHaveAttribute('href', './llms.txt')
  await page.close()
})

test('compare plugin distribution and replay the example', async ({ page }) => {
  await page.goto('/')
  const demo = page.locator('#demo')
  await demo.getByRole('button', { name: 'Pause' }).click()
  await expect(demo.getByRole('button', { name: 'Play', exact: true })).toBeVisible()
  const missingScript = demo.getByText('No doctor.py', { exact: true })
  await expect(missingScript.first()).toBeVisible()
  await expect(demo.getByText('Copy SKILL.md', { exact: true })).toBeVisible()
  await expect(demo.locator('.file')).toHaveCount(3)
  await demo.getByRole('radio', { name: 'Without ACR' }).focus()
  await page.keyboard.press('ArrowRight')
  await expect(demo.locator('.file')).toHaveText([
    'Claude Code, Grok and Copilot CLI.claude/skills/4 skills',
    'Codex and Cursor CLI.codex/skills/4 skills',
    'Antigravity.agent/skills/4 skills',
  ])
  await expect(demo.getByText(/Cursor desktop merges the Claude and Codex copies into one entry per skill/)).toBeVisible()
  await expect(demo.getByText('acr install jbaruch/agentic-unifi', { exact: true })).toBeVisible()
  await demo.getByRole('button', { name: 'Replay' }).click()
  await expect(missingScript.first()).toBeVisible()
  await page.getByRole('link', { name: 'Install a plugin' }).click()
  await expect(page).toHaveURL(/#try$/)
})

test('release policies update eligible projects and preserve pins', async ({ page }) => {
  await page.goto('/')
  const story = page.locator('#story')
  await story.scrollIntoViewIfNeeded()
  for (const expected of [/generated files/, /Web/, /Mobile/, /API/]) {
    await expect(story.getByRole('heading', { name: expected })).toBeVisible()
    await story.locator('.progress').evaluate(el => {
      for (const animation of el.getAnimations()) animation.finish()
    })
  }
  await story.getByRole('button', { name: 'Replay' }).click()
  await expect(story.getByText('Waiting')).toHaveCount(3)
})

test('mobile visitors can step through both examples with reduced motion', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 720 })
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await page.goto('/')
  await page.getByRole('radio', { name: 'With ACR', exact: true }).click()
  await expect(page.getByRole('radio', { name: 'With ACR', exact: true })).toBeChecked()
  await expect(page.getByRole('button', { name: 'Pause' })).toHaveCount(0)
  for (const [id, label, command] of [
    ['oss', 'Install', 'acr install jbaruch/agentic-unifi'],
    ['enterprise', 'Lock', 'acr update acme/review-policy --lock-only'],
    ['enterprise', 'Apply', 'acr realize'],
  ]) {
    await page.getByRole('tab', { name: id === 'oss' ? 'Open Source' : 'Enterprise' }).click()
    const film = page.locator('#' + id + '-scene')
    await film.getByRole('button', { name: label, exact: true }).click()
    await expect(film.locator('code')).toHaveText(command)
    await expect(film.locator('.response')).toHaveCSS('opacity', '1')
    expect(await film.locator('.flow').evaluate(el => el.getAnimations({ subtree: true }).length)).toBe(0)
  }
  await page.getByRole('button', { name: 'Pin' }).click()
  const projects = page.locator('.rollout > div')
  await expect(projects.nth(0)).toContainText('v1.3.0')
  await expect(projects.nth(1)).toContainText('Review available')
  await expect(projects.nth(1)).toContainText('v1.2.0')
  await expect(projects.nth(2)).toContainText('Pinned')
  await expect(projects.nth(2)).toContainText('v1.2.0')
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(320)
})

test('the comparison and installation instructions survive without scripts', async ({ browser }) => {
  const page = await browser.newPage({ javaScriptEnabled: false })
  await page.goto('/')
  await expect(page.locator('#demo')).toContainText('acr update')
  await expect(page.locator('#package')).toContainText('outdated')
  await expect(page.locator('#try')).toContainText('acr uninstall')
  await expect(page.locator('#enterprise')).toBeHidden()
  await page.locator('#team-tabs a[href="#enterprise"]').click()
  await expect(page.locator('#enterprise')).toBeVisible()
  await expect(page.locator('#oss')).toBeHidden()
  await page.close()
})

test('visitors can distinguish shipped checks from upcoming features', async ({ page }) => {
  await page.goto('/')
  await expect(page.locator('.pitch .eyebrow, #try .eyebrow, .status')).toContainText(['Beta', 'Beta', 'Beta'])
  await expect(page.getByRole('link', { name: 'Latest release notes' })).toHaveAttribute(
    'href', 'https://github.com/jbaruch/agentic-context-registry/releases/latest')
  await page.getByText('Help people find your plugin').click()
  const catalog = page.getByRole('link', { name: 'searchable catalog' })
  await expect(catalog).toHaveAttribute(
    'href', 'https://github.com/jbaruch/agentic-context-registry/issues/430')
  await expect(catalog.locator('..')).toContainText(/planned.*public GitHub repositories only/)
  const quality = page.locator('#quality')
  await expect(quality.getByRole('row', { name: /Lint/ })).toContainText('acr lint')
  await expect(quality.getByRole('row', { name: /Review/ })).toContainText('acr review --runner claude')
  await expect(quality.getByRole('row', { name: /Evals/ })).toContainText('Coming soon')
  await expect(quality.getByRole('row', { name: /Evals/ }).getByRole('link')).toHaveAttribute('href', /issues\/431$/)
  await page.getByText('Review an update or roll it back').click()
  await expect(page.getByText(/outdated or none, installed hooks still run/)).toBeVisible()
})

test('the first install explains trust and links to all three update policies', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 800 })
  await page.goto('/')
  const warning = page.locator('.pitch').getByText(/sandbox/)
  await expect(warning).toBeInViewport()
  await expect(warning).toContainText(/by default/i)
  await warning.getByRole('link', { name: /update/ }).click()
  await expect(page).toHaveURL(/#trust$/)
  const policies = page.locator('#package dl')
  await expect(policies).toContainText(/install.*default/i)
  await expect(policies).toContainText('outdated')
  await expect(policies).toContainText('none')
  await expect(page.locator('#try pre').filter({ hasText: 'acr install' })).toContainText(
    /jbaruch\/agentic-unifi@[a-f0-9]{40}\s+--freshness none/)
})

test('the support matrix exposes non-fatal hook skips and their CI signal', async ({ page }) => {
  await page.goto('/#support')
  const support = page.locator('#support')
  const notice = support.locator('p').filter({ hasText: /exit (code )?0/ })
  await expect(notice).toBeVisible()
  await expect(notice).toContainText('adapter_hook_skipped')
  await expect(notice).toContainText('result.notices')
  await support.getByText('Using several agents in one repo', { exact: true }).click()
  await expect(support.getByText(/Grok runs each package hook once, including when launched inside Claude Code or Cursor/)).toBeVisible()
  await expect(support.getByRole('row', { name: /Grok/ })).toContainText('6/6')
  await expect(support.getByRole('row', { name: /Antigravity/ })).toContainText('4/6')
  await expect(support.getByText(/Antigravity skips SessionEnd and UserPromptSubmit/)).toBeVisible()
})

test('the Copilot CLI row explains which files it shares with other agents', async ({ page }) => {
  await page.goto('/#support')
  const support = page.locator('#support')
  const copilot = support.getByRole('row', { name: /GitHub Copilot CLI/ })
  await expect(copilot.getByRole('rowheader')).toHaveText('GitHub Copilot CLI')
  await expect(copilot.getByRole('cell')).toHaveText(['.md', 'Yes', 'No', '6/6'])
  await expect(copilot).toHaveAccessibleDescription(/same AGENTS\.md.*Claude Code, Codex.*block.*root AGENTS\.md/)
  await expect(copilot).toHaveAccessibleDescription(/\.github\/skills.*\.claude\/skills.*\.agents\/skills/)
  await expect(copilot).toHaveAccessibleDescription(/select Claude Code.*reuses.*\.claude\/settings\.json.*\.github\/hooks\/acr\.json/)
  await expect(support.getByRole('link', { name: 'Copilot CLI' })).toHaveAttribute(
    'href', /adapters\.md#copilot$/)
})

test('the format comparison explains which Agent Plugins v1 packages install', async ({ page }) => {
  await page.goto('/#agent-plugins')
  const formats = page.locator('#agent-plugins')
  await expect(formats.getByRole('link', { name: 'Agent Plugins v1', exact: true })).toHaveAttribute(
    'href', 'https://agent-plugins.org/specification')
  await expect(formats).toContainText(/installs skills from Agent Plugins v1 packages on GitHub/)
  const importer = formats.getByRole('link', { name: 'Installing from plugin.json' })
  await expect(importer).toHaveAttribute('href', /package-manifest\.md#agent-plugins-specification$/)
  await expect(importer.locator('..')).toContainText(/plugin\.json at the repository root if there's no agent-plugin\.yaml/)
  await expect(importer.locator('..')).toContainText(/ignores client extensions.*rejects packages.*mcp\.json/)
})

test('the comparison explains the differences without a competitor walkthrough', async ({ page }) => {
  await page.goto('/#hook-example')
  const comparison = page.locator('#sources')
  await expect(comparison.getByRole('heading', { name: /Plugin formats/ })).toBeInViewport()
  const apm = page.locator('#apm')
  await expect(apm).toContainText('Microsoft APM')
  await expect(apm).toContainText('apm.yml')
  await expect(apm).toContainText('hook decisions')
  await expect(comparison).toContainText('npm')
  await expect(comparison).toContainText('skills.sh')
  await expect(comparison.locator('pre, details')).toHaveCount(0)
  await expect(comparison).not.toContainText(/\.apm\/hooks|permissionDecision|acr install/)
})

test('enterprise example links to least-privilege access for the plugin repo', async ({ page }) => {
  await page.goto('/#enterprise')
  await page.getByRole('link', { name: /Private repository access/ }).click()
  const access = page.locator('#ci-access')
  await expect(access).toBeVisible()
  await expect(access).toContainText('GH_TOKEN')
  await expect(access).toContainText('Contents read-only')
})

for (const [area, steps] of [
  ['oss', [
    ['Maya', 'acr publish', 'available on GitHub'],
    ['Vik', 'acr install jbaruch/agentic-unifi', '4 skills installed'],
    ['Vik', 'acr check', 'expected files'],
  ]],
  ['enterprise', [
    ['Nora', 'acr publish', 'Private release'],
    ['Serge', 'acr outdated', 'v1.2.0 installed'],
    ['Serge', 'acr update acme/review-policy --lock-only', 'v1.2.0 still active'],
    ['Serge', 'acr realize', 'updated to v1.3.0'],
  ]],
]) {
  test(area + ' walkthrough keeps the person, command and result together', async ({ page }) => {
    await page.goto('/#' + area)
    const film = page.locator('#' + area + '-scene')
    await expect(page.locator('#' + area + ' .brief')).toContainText(steps[1][0])
    const portrait = page.getByRole('img', { name: steps[1][0], exact: true })
    await expect(portrait).toBeVisible()
    await expect.poll(() => portrait.evaluate(img => img instanceof HTMLImageElement && img.naturalWidth > 0)).toBe(true)
    await film.scrollIntoViewIfNeeded()
    await film.getByRole('button', { name: 'Pause' }).click()
    const animations = film.locator('.flow')
    await expect.poll(() => animations.evaluate(node =>
      node.getAnimations({ subtree: true }).every(a => a.playState === 'paused')
    )).toBe(true)
    await film.getByRole('button', { name: 'Play', exact: true }).click()
    for (const [person, command, result] of steps) {
      await expect(film.getByRole('img')).toHaveAccessibleName(new RegExp('^' + person))
      await expect(film.getByText(person, { exact: true })).toBeVisible()
      await expect(film.locator('.who')).toContainText(person)
      await expect(film.locator('.flow p')).toContainText(person)
      await expect(film.locator('code')).toHaveText(command)
      await animations.evaluate(node => {
        for (const animation of node.getAnimations({ subtree: true })) animation.currentTime = 4200
      })
      await expect(film.locator('.response')).toContainText(result)
      await expect(film.locator('.response')).toHaveCSS('opacity', '1')
      await film.locator('.progress').evaluate(el => el.getAnimations()[0].finish())
    }
    await film.getByRole('button', { name: 'Replay' }).click()
    await expect(film.getByRole('img')).toHaveAccessibleName(new RegExp('^' + steps[0][0]))
  })
}

test('audience tabs switch one panel at a time and pause the other animation', async ({ page }) => {
  await page.goto('/#oss')
  const oss = page.getByRole('tab', { name: 'Open Source' })
  const company = page.getByRole('tab', { name: 'Enterprise' })
  await expect(oss).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByRole('tabpanel')).toHaveCount(1)
  await oss.press('ArrowRight')
  await expect(company).toBeFocused()
  await expect(page.getByRole('tabpanel', { name: 'Enterprise' })).toBeVisible()
  await expect(page.locator('#oss')).toBeHidden()
  await expect(page).toHaveURL(/#enterprise$/)
  await expect(page.locator('#oss-scene .progress')).toHaveCSS('animation-play-state', 'paused')
  await company.press('Home')
  await expect(oss).toBeFocused()
  await expect(page.locator('#enterprise')).toBeHidden()
  await expect(page.locator('#enterprise-scene .progress')).toHaveCSS('animation-play-state', 'paused')
  await page.locator('.pitch a[href="#enterprise"]').click()
  await expect(company).toHaveAttribute('aria-selected', 'true')
})

test('shared scene links select the right audience on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 760 })
  for (const id of ['enterprise', 'oss']) {
    await page.goto('/#' + id + '-scene')
    await expect(page.locator('#' + id + '-tab')).toHaveAttribute('aria-selected', 'true')
    await expect(page.locator('#' + id + '-scene')).toBeInViewport({ ratio: 0.8 })
  }
})

test('a shared audience link keeps the tabs in view on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 850 })
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await page.goto('/#enterprise')
  await expect(page.getByRole('tab', { name: 'Enterprise' })).toHaveAttribute('aria-selected', 'true')
  await expect(page.getByRole('tablist')).toBeInViewport({ ratio: 1 })
  await expect(page.locator('#enterprise-scene')).toBeInViewport({ ratio: 1 })
})

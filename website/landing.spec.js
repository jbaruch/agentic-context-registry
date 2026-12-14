import { test, expect } from '@playwright/test'

test('compare plugin distribution and replay the example', async ({ page }) => {
  await page.goto('/')
  const demo = page.locator('#demo')
  await demo.getByRole('button', { name: 'Pause' }).click()
  await expect(demo.getByRole('button', { name: 'Play', exact: true })).toBeVisible()
  await expect(demo.getByText('No scripts', { exact: true })).toBeVisible()
  await demo.getByRole('radio', { name: 'Without ACR' }).focus()
  await page.keyboard.press('ArrowRight')
  await expect(demo.getByText('4 skills', { exact: true })).toHaveCount(3)
  await expect(demo.getByText('acr install jbaruch/agentic-unifi', { exact: true })).toBeVisible()
  await demo.getByRole('button', { name: 'Replay' }).click()
  await expect(demo.getByText('No scripts', { exact: true })).toBeVisible()
  await page.getByRole('link', { name: 'Install a plugin' }).click()
  await expect(page).toHaveURL(/#try$/)
})

test('the ticket walkthrough reaches a README-only fix and replays', async ({ page }) => {
  await page.goto('/')
  const story = page.locator('#story')
  await story.scrollIntoViewIfNeeded()
  for (const expected of ['test-runner.js', 'Read the test command', 'team/tickets', '1 file changed']) {
    await expect(story.getByText(expected, { exact: false }).last()).toBeVisible()
    await story.locator('.progress').evaluate(el => {
      for (const animation of el.getAnimations()) animation.finish()
    })
  }
  await story.getByRole('button', { name: 'Replay' }).click()
  await expect(story.getByText(/test-runner.js/)).toBeVisible()
})

test('mobile visitors can step through both examples with reduced motion', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 720 })
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await page.goto('/')
  await page.getByRole('radio', { name: 'With ACR', exact: true }).click()
  await expect(page.getByText('4 skills', { exact: true })).toHaveCount(3)
  await expect(page.getByRole('button', { name: 'Pause' })).toHaveCount(0)
  await page.getByRole('button', { name: 'Result' }).click()
  await expect(page.getByText(/1 file changed/)).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(320)
})

test('the comparison and installation instructions survive without scripts', async ({ browser }) => {
  const page = await browser.newPage({ javaScriptEnabled: false })
  await page.goto('/')
  await expect(page.locator('#demo')).toContainText('acr update')
  await expect(page.locator('#story')).toContainText('Hook')
  await expect(page.locator('#try')).toContainText('acr uninstall')
  await page.close()
})

import { expect, test, type APIRequestContext } from '@playwright/test'

// An indexer connection has two tests in Settings: reachability (a fresh
// t=caps, free) and search (one real search, with what came back). This spec
// brings its own indexer, saved switched off so no other spec's searches see
// it, and removes it afterwards: the server is shared and stateful.

const ARR = `http://127.0.0.1:${process.env.FAKE_ARR_PORT ?? 7799}`
const NAME = 'connection-tests.fake'

test.use({ serviceWorkers: 'block' })

async function saveIndexer(request: APIRequestContext): Promise<number> {
  const res = await request.post('/api/v1/indexers', {
    data: { name: NAME, url: ARR, apiKey: 'k', protocol: 'torrent', enabled: false },
  })
  expect(res.status()).toBe(201)
  return (await res.json()).id
}

for (const width of [390, 1280]) {
  test(`saved indexer: reachability and search tests answer in the viewport at ${width}px`, async ({ page, request }) => {
    const id = await saveIndexer(request)
    try {
      await page.setViewportSize({ width, height: 700 })
      await page.goto('/settings#indexers')
      const row = page.locator('#indexers tbody').getByRole('row').filter({
        has: page.getByRole('cell', { name: NAME, exact: true }),
      })

      await row.getByRole('button', { name: 'Test reachability', exact: true }).click()
      await expect(row.getByText('✓ reachable', { exact: true })).toBeVisible()

      const trigger = row.getByRole('button', { name: 'Test search', exact: true })
      await trigger.scrollIntoViewIfNeeded()
      await trigger.click()
      const dialog = page.getByRole('dialog', { name: `Search test · ${NAME}` })
      await expect(dialog.locator('.action-dialog-head h2')).toBeInViewport({ ratio: 1 })
      await dialog.getByLabel('Search for').fill('test movie')
      await dialog.getByRole('button', { name: 'Run search', exact: true }).click()
      const answer = dialog.getByText(/^✓ \d+ releases? for “test movie”/)
      await expect(answer).toBeInViewport()
      await expect(dialog.locator('.search-test-results li').first()).toBeVisible()
      await page.screenshot({ path: test.info().outputPath(`indexer-search-test-${width}.png`) })
      await dialog.getByRole('button', { name: 'Close', exact: true }).click()
      await expect(dialog).toHaveCount(0)
      await expect(trigger).toBeFocused()
    } finally {
      expect((await request.delete(`/api/v1/indexers/${id}`)).status()).toBe(204)
    }
  })
}

test('add form: both tests say why an unreachable indexer fails', async ({ page }) => {
  await page.goto('/settings#indexers')
  const panel = page.locator('#indexers')
  await panel.getByPlaceholder('Name').fill('nowhere')
  // Port 9 (discard) on loopback: nothing listens there in the test runner.
  await panel.getByPlaceholder(/^URL/).fill('http://127.0.0.1:9')
  await panel.getByRole('button', { name: 'Test reachability', exact: true }).click()
  await expect(panel.getByText(/^✕ .*refused/)).toBeVisible()
  await expect(panel.getByText(/^✕ .*refused/)).toBeInViewport()
  const trigger = panel.getByRole('button', { name: 'Test search', exact: true })
  await trigger.click()
  const dialog = page.getByRole('dialog', { name: 'Search test · nowhere' })
  await dialog.getByRole('button', { name: 'Run search', exact: true }).click()
  const alert = dialog.getByRole('alert')
  await expect(alert).toContainText('refused')
  await expect(alert).toBeInViewport()
  await page.keyboard.press('Escape')
  await expect(dialog).toHaveCount(0)
  await expect(trigger).toBeFocused()
})

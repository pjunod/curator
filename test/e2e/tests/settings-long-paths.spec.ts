import { expect, test, type Page } from '@playwright/test'

// A folder path has no spaces to wrap at, so a long one used to push the
// Settings page wider than the window. The paths are fixtures rather than
// folders on disk: how long the machine's temporary folder is must not decide
// whether this passes.

test.use({ serviceWorkers: 'block' })

const DEEP = '/volume1/media/' + 'averyveryverylongfoldernamewithoutanybreaks'.repeat(3)
const ROOTS = ['/volume1/shared-media/household/curated-collection/television-series/hd', `${DEEP}/library`]
const DISMISSED = `${DEEP}/dismissed`
const MISSING = `${DEEP}/missing`
const DRIVE = `${DEEP}/completed`
const MAPPED = `${DEEP}/remote`
const REFUSED = `stat ${DEEP}/typed: no such file or directory`
const INDEXER = `http://prowlarr.example${DEEP}`

async function mockLongPaths(page: Page) {
  const json = (path: string, body: unknown) =>
    page.route(`**/api/v1${path}`, (route) => route.fulfill({ json: body }))
  await json('/rootfolders', [
    { id: 1, path: ROOTS[0], kind: 'series', autoAdopt: true, freeBytes: 1e12, accessible: true },
    { id: 2, path: ROOTS[1], kind: 'movie', autoAdopt: false, freeBytes: 1e12, accessible: false },
  ])
  await json('/system/stores', { stores: ROOTS.map((path, i) => ({
    rootId: i + 1, path, name: path, deviceId: '1', deviceDeclared: false, deviceKind: '', floorBytes: 1e10,
    floorAuto: true, importConcurrency: 1, concurrencyAuto: true, checkedAt: new Date().toISOString(),
  })) })
  await json('/library/scan/ignored', [{ path: DISMISSED, reason: '', ignoredAt: new Date().toISOString() }])
  await json('/library/scan/report', {
    scannedAt: new Date().toISOString(), rootsScanned: 2, itemsScanned: 1, filesLinked: 0, filesRemoved: 0,
    unmatchedDirs: [], missingPaths: [], missingItems: [{ id: 9, kind: 'movie', title: 'Dune', path: MISSING }],
  })
  await json('/system/storage-observations', { roots: [{
    path: DRIVE, role: 'completed', owner: 'Curator', storageIdentity: 'a', observedStorageIdentity: 'b',
    error: `stat ${DRIVE}: no such file or directory`,
  }] })
  await json('/customformats', [{ id: 1, name: 'Long', pattern: DEEP, score: 1 }])
  await json('/importlists', [{ id: 1, name: 'Popular', type: 'tmdb-popular' }])
  await json('/indexers', [{ id: 1, name: 'Indexer', url: INDEXER, protocol: 'usenet', enabled: true }])
  await json('/downloadclients', [{
    id: 1, name: 'Client', type: 'nzbget', url: 'http://nzbget.example:6789', category: 'monarr', mode: 'poll',
    pathMappings: [{ remote: MAPPED, local: ROOTS[1] }],
  }])
  // The server's messages quote the path or address that was typed.
  const refuse = (path: string, method: string) =>
    page.route(`**/api/v1${path}`, (route) => route.request().method() === method
      ? route.fulfill({ status: 400, json: { message: REFUSED } })
      : route.fallback())
  await refuse('/rootfolders', 'POST')
  await refuse('/indexers/test', 'POST')
  await refuse('/notifiers/test', 'POST')
}

for (const layout of ['classic', 'plex', 'theater', 'marquee']) {
  test(`long folder paths stay inside the Settings page in ${layout}`, async ({ page }) => {
    await mockLongPaths(page)
    await page.addInitScript((value) => localStorage.setItem('monarr-layout', value), layout)
    for (const [width, height] of [[390, 800], [768, 800], [1000, 600], [1440, 900]]) {
      await page.setViewportSize({ width, height })
      const fits = async (tab: string) =>
        expect.soft(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth), `${tab} at ${width}px`)
          .toBeLessThanOrEqual(0)

      await page.goto('/settings')
      await expect(page.locator('html')).toHaveAttribute('data-layout', layout)
      const folders = page.locator('#library-folders')
      await folders.locator('summary', { hasText: 'Dismissed folders' }).click()
      await folders.locator('summary', { hasText: 'Folders needing attention' }).click()
      // Every path is there in full, not cut short.
      for (const path of [...ROOTS, DISMISSED, MISSING, DRIVE]) {
        await expect(folders.getByText(path, { exact: true }).first()).toBeVisible()
      }
      await expect(page.getByText(DEEP, { exact: true })).toBeVisible()
      await folders.getByPlaceholder('/absolute/path/to/media').fill(`${DEEP}/typed`)
      await folders.getByRole('button', { name: 'Add root folder' }).click()
      await expect(folders.locator('.banner')).toContainText(REFUSED)
      // Wrapped, but not to a sliver a few characters wide.
      for (const cell of await folders.locator('tbody tr td:first-child').all()) {
        expect.soft((await cell.boundingBox())!.width, `path column at ${width}px`).toBeGreaterThanOrEqual(120)
      }
      await fits('General')
      // A desktop shows every control of the folder table without scrolling it.
      if (width === 1440) {
        expect.soft(await folders.locator('.table-scroll').evaluate((box) => box.scrollWidth - box.clientWidth),
          `folder table at ${width}px`).toBeLessThanOrEqual(0)
      }

      await page.getByRole('button', { name: 'Connections', exact: true }).click()
      for (const text of [INDEXER, `${MAPPED} → ${ROOTS[1]}`]) {
        await expect(page.getByText(text, { exact: true })).toBeVisible()
      }
      const indexers = page.locator('#indexers')
      await indexers.getByPlaceholder(/^URL/).fill(INDEXER)
      await indexers.locator('.form-row').getByRole('button', { name: 'Test reachability' }).click()
      await expect(indexers.locator('.error-text')).toContainText(REFUSED)
      const notifiers = page.locator('#notifications')
      await notifiers.locator('.add-controls').getByRole('button', { name: 'Test', exact: true }).click()
      await expect(notifiers.getByRole('status')).toContainText(REFUSED)
      await fits('Connections')
    }
  })
}

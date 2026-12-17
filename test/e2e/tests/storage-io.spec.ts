import { expect, test, type Locator, type Page } from '@playwright/test'

test.use({ serviceWorkers: 'block', colorScheme: 'dark' })

// Storage operations in Activity, a title's Storage activity, per-store
// limits and a show's After watching rule (ADR 0032). The API is mocked at
// the network edge with the approved mockups' own figures, so what is checked
// is what a person sees: every row of the mockup, that each action answers
// on screen, and that nothing spills sideways on a phone. With SHOT_DIR set
// the run also writes the screenshots compared against the mockups.

const GB = 1024 ** 3
const TB = 1024 ** 4
const at = (h: number, m: number) => new Date(2026, 11, 8, h, m).getTime()
const shots = process.env.SHOT_DIR

async function shot(page: Page, name: string, region?: Locator) {
  if (!shots) return
  await page.screenshot({ path: `${shots}/${name}.png`, fullPage: true })
  if (region) await region.screenshot({ path: `${shots}/${name}-region.png` })
}

const stores = [
  { rootId: 1, name: '20T', path: '/20t', deviceId: 'qnap-20t', deviceKind: 'usb', freeBytes: 215 * GB, totalBytes: 18 * TB, floorBytes: 500 * GB, belowFloor: true, state: 'saturated', writeBps: 6 * 1024 ** 2 },
  { rootId: 2, name: '8t-2', path: '/8t-2', deviceId: 'fs:2', deviceKind: 'disk', freeBytes: 1.7 * TB, totalBytes: 8 * TB, floorBytes: 100 * GB, belowFloor: false, state: 'ok' },
  { rootId: 3, name: '8tb', path: '/8tb', deviceId: 'fs:3', deviceKind: 'disk', freeBytes: 1.3 * TB, totalBytes: 8 * TB, floorBytes: 100 * GB, belowFloor: false, state: 'ok' },
  { rootId: 4, name: 'media', path: '/media', deviceId: 'fs:4', deviceKind: 'raid', freeBytes: 2.2 * TB, totalBytes: 12 * TB, floorBytes: 100 * GB, belowFloor: false, state: 'ok' },
]
const offloadBB = { id: 'offload:of-bb', kind: 'offload', itemId: 4401, title: 'Breaking Bad', action: 'Offload', scope: 'Whole show', state: 'complete', stateLabel: 'Complete',
  store: '20T', summary: '67 files · 174 GB freed', startedAt: at(15, 48), updatedAt: at(16, 3), finishedAt: at(16, 3), canDismiss: true, canCancel: false, reacquire: { scope: 'item' } }
const operations = [
  { id: 'import:162', kind: 'import', itemId: 4402, title: 'Quem Ama Cuida S01E162', action: 'Import', state: 'waiting', stateLabel: 'Waiting on disk: 20T is saturated',
    store: '20T', done: 6.9 * GB, total: 7.7 * GB, unit: 'bytes', startedAt: at(16, 21), updatedAt: at(16, 21), canDismiss: false, canCancel: false },
  { id: 'import:153', kind: 'import', itemId: 4402, title: 'Quem Ama Cuida S01E153', action: 'Import', state: 'waiting', stateLabel: 'Waiting on disk: 20T is saturated',
    store: '20T', done: 6.5 * GB, total: 7.0 * GB, unit: 'bytes', startedAt: at(16, 18), updatedAt: at(16, 18), canDismiss: false, canCancel: false },
  offloadBB,
  { id: 'after_watching:7', kind: 'after_watching', itemId: 4402, title: 'Quem Ama Cuida', action: 'Watch cleanup', scope: 'Watched 2+ days ago', state: 'complete', stateLabel: 'Complete',
    store: '20T', summary: '3 episodes offloaded', startedAt: at(4, 0), updatedAt: at(4, 0), finishedAt: at(4, 0), canDismiss: true, canCancel: false },
  { id: 'move:mv-1', kind: 'move', itemId: 4403, title: 'Bates Motel S05', action: 'Move', scope: 'Re-match', state: 'queued', stateLabel: 'Queued',
    store: '20T', storeTo: '8t-2', startedAt: at(16, 24), updatedAt: at(16, 24), canDismiss: false, canCancel: true },
  { id: 'cleanup:88', kind: 'cleanup', title: '12.12.12 S01E01–E05', action: 'Cleanup', scope: 'Sources', state: 'running', stateLabel: 'Removing sources',
    store: '/processing', done: 4, total: 5, unit: 'files', startedAt: at(16, 25), updatedAt: at(16, 25), canDismiss: false, canCancel: false },
]

const series = (id: number, title: string, seasons: number[]) => ({
  id, kind: 'series', source: 'tmdb', title, year: 2008, monitored: true, path: `/20t/tv/${title}`, offloaded: true,
  genres: [], ratings: [], ids: {}, copies: [], aliases: [], countries: [], identitySources: [],
  downloadPriority: 0, downloadPriorityOverride: null, qualityProfileId: 1, rootFolderId: 1, files: [],
  seasons: seasons.map((count, i) => ({ number: i + 1, monitored: false, episodes: Array.from({ length: count }, (_, n) => ({
    id: id * 1000 + i * 100 + n, seasonNumber: i + 1, episodeNumber: n + 1, title: `Ep ${n + 1}`, monitored: false, offloaded: true, hasFile: false, airDate: '' })) })),
})

async function fixture(page: Page) {
  const hidden = new Set<string>()
  const calls = { bulk: [] as string[], dismissed: [] as string[], cancelled: [] as string[], saved: [] as unknown[], previews: [] as unknown[], patches: [] as unknown[] }
  let rule: unknown = null
  await page.route('**/api/v1/activity/storage**', async route => {
    const url = new URL(route.request().url())
    const id = decodeURIComponent(url.pathname.split('/')[5] ?? '')
    if (url.pathname === '/api/v1/activity/storage/dismiss') {
      calls.bulk.push(url.search)
      const done = operations.filter(o => o.canDismiss && !['running', 'waiting', 'queued', 'needs_review'].includes(o.state) && !hidden.has(o.id))
      done.forEach(o => hidden.add(o.id))
      return route.fulfill({ json: { dismissed: done.length } })
    }
    if (url.pathname.endsWith('/dismiss')) { calls.dismissed.push(id); return route.fulfill({ status: 204, body: '' }) }
    if (url.pathname.endsWith('/cancel')) { calls.cancelled.push(id); return route.fulfill({ status: 204, body: '' }) }
    const root = Number(url.searchParams.get('root') ?? 0)
    const store = stores.find(st => st.rootId === root)?.name
    if (root && !store) return route.fulfill({ json: { stores, operations: [] } })
    return route.fulfill({ json: { stores, operations: operations.filter(o => !hidden.has(o.id) && (!store || o.store === store || o.storeTo === store)) } })
  })
  await page.route('**/api/v1/system/io**', route => route.fulfill({ json: {
    app: 'curator', generated_at: new Date().toISOString(),
    devices: [
      { device_id: 'qnap-20t', label: '20T', kind: 'usb', state: 'saturated', latency_ms: 310, free_bytes: 215 * GB, total_bytes: 18 * TB, stores: [{ name: '20T', path: '/20t', state: 'saturated' }] },
      { device_id: 'fs:4', label: 'media', kind: 'raid', state: 'ok', latency_ms: 4, free_bytes: 2.2 * TB, total_bytes: 12 * TB, stores: [{ name: 'media', path: '/media', state: 'ok' }] },
    ],
    claims: [{ app: 'curator', device_id: 'qnap-20t', class: 'import', kind: 'import', title: 'Quem Ama Cuida S01E160', bytes_est: 7 * GB, started: new Date().toISOString(), ttl: 60 }],
    peers: [
      { name: 'Cinema', state: 'ok', fetched_at: new Date().toISOString(), devices: [], claims: [{ app: 'cinema', device_id: 'nas-usb1', class: 'playback', kind: 'stream', title: 'Breaking Bad S03E07', bytes_est: 0, started: new Date().toISOString(), ttl: 60, curator_device_id: 'qnap-20t' }] },
      { name: 'Cinema (bedroom)', state: 'unknown', error: 'not reachable', devices: [], claims: [] },
    ],
  } }))
  await page.route('**/api/v1/system/stores', route => route.fulfill({ json: { stores: [
    { rootId: 1, path: '/20t', name: '20T', deviceId: 'qnap-20t', deviceDeclared: true, deviceKind: 'usb', freeBytes: 215 * GB, totalBytes: 18 * TB, floorBytes: 500 * GB, floorAuto: false, importConcurrency: 1, concurrencyAuto: false, checkedAt: '' },
    { rootId: 4, path: '/media', name: 'media', deviceId: 'fs:4', deviceDeclared: false, deviceKind: 'raid', freeBytes: 2.2 * TB, totalBytes: 12 * TB, floorBytes: 500 * GB, floorAuto: false, importConcurrency: 1, concurrencyAuto: false, checkedAt: '' },
  ] } }))
  await page.route('**/api/v1/rootfolders/*/storage', async route => {
    calls.patches.push(route.request().postDataJSON())
    await route.fulfill({ json: {} })
  })
  for (const [id, item] of [[4401, series(4401, 'Breaking Bad', [7, 13, 13, 13, 16])], [4402, series(4402, 'Quem Ama Cuida', [160])]] as const) {
    await page.route(`**/api/v1/library/${id}`, route => route.fulfill({ json: item }))
    await page.route(`**/api/v1/library/${id}/status`, route => route.fulfill({ status: 404, json: { error: 'none' } }))
    await page.route(`**/api/v1/library/${id}/offload/operations`, route => route.fulfill({ json: [] }))
    if (id === 4401) await page.route('**/api/v1/library/4401/after-watching', route => route.fulfill({ json: { rule: null, plan: null, knownUsers: ['ana', 'paul'] } }))
    await page.route(`**/api/v1/library/${id}/storage-activity`, route => route.fulfill({ json: { stores, operations: id === 4401 ? [offloadBB] : [] } }))
  }
  const plan = { targets: [{ scope: 'episode', episodeId: 1, label: 'S01E01–E148', episodes: ['S01E01'], bytes: 38 * GB }], episodes: 14, bytes: 38 * GB, range: 'S01E01–E148',
    watchers: ['ana', 'paul'], waitingOn: ['paul'], knownUsers: ['ana', 'paul'], summary: 'Right now this removes 14 episodes, 38 GB' }
  await page.route('**/api/v1/library/4402/after-watching/preview', async route => {
    calls.previews.push(route.request().postDataJSON())
    await route.fulfill({ json: plan })
  })
  await page.route('**/api/v1/library/4402/after-watching', async route => {
    if (route.request().method() === 'PUT') {
      const body = route.request().postDataJSON()
      calls.saved.push(body)
      rule = { itemId: 4402, ...body, acknowledgedAt: Date.now(), createdAt: 0, updatedAt: 0 }
    }
    await route.fulfill({ json: { rule, plan: rule ? plan : null, knownUsers: ['ana', 'paul'] } })
  })
  return calls
}

test('Activity · Storage shows every store and operation, and its actions answer', async ({ page }) => {
  const calls = await fixture(page)
  await page.goto('/activity#storage')
  await expect(page.getByRole('heading', { name: 'Activity' })).toBeVisible()
  await expect(page.getByText('Downloads, imports and storage.')).toBeVisible()
  await expect(page.getByRole('button', { name: /^Storage 6/ })).toHaveAttribute('aria-pressed', 'true')
  const storesCard = page.getByLabel('Library stores')
  await expect(storesCard).toContainText('215 GB free of 18 TB')
  await expect(storesCard).toContainText('Saturated · writes 6 MB/s')
  await expect(storesCard).toContainText('2.2 TB free · RAID')
  await expect(storesCard.locator('.storage-path').first()).toHaveText('/20t')
  const ops = page.getByLabel('Storage operations')
  await expect(ops.locator('[data-storage-op="import:162"]')).toContainText('Import · Waiting on disk: 20T is saturated')
  await expect(ops.locator('[data-storage-op="import:162"]')).toContainText('6.9 of 7.7 GB')
  await expect(ops.locator('[data-storage-op="offload:of-bb"]')).toContainText('Offload · Whole show · Complete')
  await expect(ops.locator('[data-storage-op="offload:of-bb"]')).toContainText('67 files · 174 GB freed')
  await expect(ops.locator('[data-storage-op="after_watching:7"]')).toContainText('Watch cleanup · Watched 2+ days ago · Complete')
  await expect(ops.locator('[data-storage-op="move:mv-1"]')).toContainText('20T → 8t-2')
  await expect(ops.locator('[data-storage-op="cleanup:88"]')).toContainText('Cleanup · Sources')
  await expect(ops.locator('[data-storage-op="cleanup:88"]')).toContainText('4 of 5')
  await shot(page, 'storage-desktop', page.locator('.activity-feed'))

  await ops.locator('[data-storage-op="offload:of-bb"]').getByRole('button', { name: 'Dismiss' }).click()
  await expect(page.getByRole('status').filter({ hasText: 'Breaking Bad dismissed.' })).toBeInViewport()
  await ops.locator('[data-storage-op="move:mv-1"]').getByRole('button', { name: 'Cancel' }).click()
  await expect(page.getByRole('status').filter({ hasText: 'Stopping Bates Motel S05.' })).toBeInViewport()
  expect(calls.dismissed).toEqual(['offload:of-bb'])
  expect(calls.cancelled).toEqual(['move:mv-1'])

  const filtered = page.waitForRequest(r => new URL(r.url()).pathname === '/api/v1/activity/storage' && new URL(r.url()).searchParams.get('root') === '2')
  await page.getByLabel('Store', { exact: true }).selectOption({ label: '8t-2' })
  await filtered
  await expect(ops.locator('[data-storage-op]')).toHaveCount(1)
})

test('Activity · Storage dismisses every finished row at once and says how many', async ({ page }) => {
  const calls = await fixture(page)
  await page.goto('/activity#storage')
  const ops = page.getByLabel('Storage operations')
  await expect(ops.locator('[data-storage-op]')).toHaveCount(6)
  const button = page.getByRole('button', { name: 'Dismiss finished (2)' })
  await button.click()
  await expect(page.getByRole('status').filter({ hasText: '2 finished operations dismissed.' })).toBeInViewport()
  await expect(ops.locator('[data-storage-op]')).toHaveCount(4)
  await expect(ops.locator('[data-storage-op="offload:of-bb"]')).toHaveCount(0)
  await expect(ops.locator('[data-storage-op="import:162"]')).toBeVisible()
  const after = page.getByRole('button', { name: 'Dismiss finished', exact: true })
  await expect(after).toHaveAttribute('aria-disabled', 'true')
  await expect(after).toBeFocused()
  expect(calls.bulk).toEqual([''])
  expect(calls.dismissed).toEqual([])
})

test('Activity · Disks shows who uses each disk and treats a silent peer as unknown', async ({ page }) => {
  await fixture(page)
  await page.goto('/activity#disks')
  const disks = page.getByLabel('Disks')
  await expect(disks.locator('[data-device="qnap-20t"]')).toContainText('Saturated · 310 ms')
  await expect(disks.locator('[data-device="qnap-20t"]')).toContainText('Curator is importing Quem Ama Cuida S01E160')
  await expect(disks.locator('[data-device="qnap-20t"]')).toContainText('Cinema is playing Breaking Bad S03E07')
  await expect(disks.locator('[data-device="fs:4"]')).toContainText('Nothing using it')
  await expect(page.getByText('Cinema (bedroom): unknown · not reachable · never holds anything back')).toBeVisible()
  await shot(page, 'disks-desktop', page.locator('.activity-feed'))
})

test('a title page shows its storage activity, and Re-acquire answers', async ({ page }) => {
  await fixture(page)
  let reacquired: unknown = null
  await page.route('**/api/v1/library/4401/reacquire', async route => {
    reacquired = route.request().postDataJSON()
    await route.fulfill({ json: { cleared: 62, state: 'searching' } })
  })
  await page.goto('/library/4401')
  const section = page.locator('.item-storage-activity')
  await expect(section.getByRole('heading', { name: 'Storage activity' })).toBeVisible()
  await expect(section).toContainText('Offload · Whole show · Complete')
  await expect(section).toContainText('67 files · 174 GB freed from 20T · 15:48–16:03')
  await shot(page, 'title-desktop', section)
  await section.getByRole('button', { name: 'Re-acquire' }).click()
  await expect.poll(() => reacquired).toMatchObject({ scope: 'item' })
})

test('Settings · Library stores saves a floor and says so', async ({ page }) => {
  const calls = await fixture(page)
  await page.goto('/settings')
  const table = page.locator('.library-stores')
  await table.scrollIntoViewIfNeeded()
  await expect(table.getByLabel('Device for 20T')).toHaveValue('usb')
  await expect(table.getByLabel('Free-space floor for 20T')).toHaveValue('500 GB')
  await expect(table.getByLabel('Concurrent imports for 20T')).toHaveValue('1')
  await shot(page, 'stores-desktop', table)
  await table.getByLabel('Free-space floor for 20T').fill('750 GB')
  await table.getByLabel('Free-space floor for 20T').press('Enter')
  await expect(table.getByRole('status')).toContainText('20T: free-space floor saved.')
  expect(calls.patches[0]).toMatchObject({ deviceId: 'qnap-20t', deviceKind: 'usb', freeFloorBytes: 750 * GB, importConcurrency: 1 })
  await table.getByLabel('Concurrent imports for 20T').fill('lots')
  await table.getByLabel('Concurrent imports for 20T').press('Enter')
  await expect(table.getByRole('status')).toContainText('whole number from 1 to 64')
})

test('After watching previews, confirms and saves', async ({ page }) => {
  const calls = await fixture(page)
  await page.goto('/library/4402')
  const panel = page.locator('.after-watching')
  await panel.scrollIntoViewIfNeeded()
  await expect(panel.getByRole('button', { name: 'Keep every episode' })).toHaveAttribute('aria-pressed', 'true')
  await panel.getByRole('button', { name: 'Keep only the latest watched episodes' }).click()
  await expect(panel).toContainText('Right now this removes 14 episodes, 38 GB (S01E01–E148, watched)')
  await shot(page, 'after-watching-desktop', panel)
  await panel.getByRole('combobox').nth(1).selectOption('everyone')
  await expect(panel).toContainText('Counts ana and paul. Waiting on paul.')
  await panel.getByRole('combobox').nth(1).selectOption('anyone')
  await panel.getByRole('button', { name: 'Preview episodes' }).click()
  const preview = page.getByRole('dialog', { name: 'After watching · Quem Ama Cuida' })
  await expect(preview).toContainText('S01E01–E148')
  await preview.getByRole('button', { name: 'Close' }).click()
  await panel.getByRole('button', { name: 'Save' }).click()
  const confirm = page.getByRole('dialog', { name: 'Turn on After watching for Quem Ama Cuida?' })
  await expect(confirm).toContainText('deletes the files from this server')
  await confirm.getByRole('button', { name: 'Turn on and offload' }).click()
  await expect(panel.getByRole('status')).toContainText('After watching is on for Quem Ama Cuida.')
  expect(calls.saved[0]).toMatchObject({ mode: 'episodes', keep: 3, watchers: 'anyone', waitDays: 2, acknowledged: true })
})

test.describe('on a phone', () => {
  test.use({ viewport: { width: 390, height: 844 } })
  for (const [path, name] of [['/activity#storage', 'storage'], ['/activity#disks', 'disks'], ['/library/4401', 'title'], ['/library/4402', 'after-watching']] as const) {
    test(`${name} fits the width`, async ({ page }) => {
      await fixture(page)
      await page.goto(path)
      await expect(page.locator(name === 'title' ? '.item-storage-activity' : name === 'after-watching' ? '.after-watching' : '.storage-card').first()).toBeVisible()
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)
      expect(overflow).toBeLessThanOrEqual(0)
      await shot(page, `${name}-phone`)
    })
  }
})

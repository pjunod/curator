import { expect, test } from '@playwright/test'

test.use({ serviceWorkers: 'block' })

const GIB = 1024 ** 3
const zero = '0001-01-01T00:00:00Z'
const member = (id: number, userId: string, name: string, state: string, patch: Record<string, unknown> = {}) => ({
  id, planId: 7, userId, name, fromSeason: 1, fromEpisode: 1, state, joinedBy: 'requester',
  lastActivity: zero, next: null, pausesAt: null, ...patch,
})
const pending = {
  id: 7, mediaItemId: 0, tmdbId: 95396, title: '', state: 'pending_approval', waiting: 'approval',
  requesterUserId: 'u-sam', requesterName: 'Sam', invitations: 1, invitationsUsed: 0, rootFolderId: 0, profileId: 0,
  lookahead: 3, keepAfter: 1, pauseDays: 21, skipDays: 7, budgetBytes: 0, approvedAt: zero, dormantSince: zero,
  dormantPrompt: false, acceptedAt: zero, addedShow: false, endedAt: zero, createdAt: '2026-12-10T12:00:00Z',
  updatedAt: '2026-12-10T12:00:00Z',
  members: [member(1, 'u-sam', 'Sam', 'active'), member(2, 'u-jo', 'Jo', 'pending', { joinedBy: 'request', fromSeason: 2 })],
  lead: null, trail: null, window: [], budgetEstimate: 12 * GIB, usageBytes: 0, reacquire: [], episodes: [], holders: 0,
}
// Binge the owner turned on: no requester, waiting for anyone in Cinema.
const dormant = {
  ...pending, id: 8, mediaItemId: 0, tmdbId: 1399, title: '', state: 'dormant', waiting: 'join', openJoin: true,
  requesterUserId: '', requesterName: '', members: [], createdAt: '2026-12-09T12:00:00Z',
}

for (const width of [390, 1280]) {
  test(`a pending binge is approved from the list with its defaults shown first at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 700 })
    let plans: unknown[] = [pending, dormant]
    let submitted: Record<string, unknown> | undefined
    await page.route('**/api/v1/binge/plans', (route) => route.fulfill({ json: plans }))
    await page.route('**/api/v1/binge/defaults?*', (route) => route.fulfill({ json: {
      mediaItemId: 0, rootFolderId: 0, profileId: 4, pauseDays: 21, lookahead: 3, keepAfter: 1,
      episodeBytes: 2 * GIB, budgetEstimate: 12 * GIB, reacquire: [{ season: 1, episode: 3 }],
    } }))
    await page.route('**/api/v1/rootfolders', (route) => route.fulfill({ json: [
      { id: 2, path: '/tv', kind: 'series', freeBytes: 0, accessible: true },
    ] }))
    await page.route('**/api/v1/profiles', (route) => route.fulfill({ json: [
      { id: 4, name: 'HD-1080p', target: { source: 'webdl', resolution: 1080 }, upgradesAllowed: true, downloadPriority: 0 },
    ] }))
    await page.route('**/api/v1/binge/plans/7/approve', async (route) => {
      submitted = route.request().postDataJSON()
      const approved = { ...pending, state: 'active', waiting: '', rootFolderId: 2, profileId: 4, budgetBytes: 12 * GIB }
      plans = [approved, dormant]
      await route.fulfill({ json: approved })
    })

    await page.goto('/binges')
    await expect(page.getByRole('heading', { name: 'Binges', exact: true })).toBeVisible()
    // Binge the owner turned on waits for anyone in Cinema, not for named people.
    await expect(page.getByText('No one has joined yet')).toBeVisible()
    await expect(page.getByText('waiting for someone to join from Cinema', { exact: false })).toBeVisible()

    const trigger = page.getByRole('button', { name: 'Review…', exact: true })
    await trigger.scrollIntoViewIfNeeded()
    await expect(trigger).toBeInViewport({ ratio: 1 })
    await trigger.click()
    const dialog = page.getByRole('dialog', { name: /Approve binge/ })
    const heading = dialog.locator('.action-dialog-head h2')
    await expect(heading).toBeInViewport({ ratio: 1 })
    await expect(heading).toBeFocused()
    await expect(dialog.getByText('Sam', { exact: true }).first()).toBeVisible()
    await expect(dialog.getByText('from S2 E1', { exact: false })).toBeVisible()
    await expect(dialog.getByText('Estimate 12.0 GB', { exact: false })).toBeVisible()
    await expect(dialog.getByText('Approving re-acquires S1 E3', { exact: false })).toBeVisible()

    const approve = dialog.getByRole('button', { name: 'Approve', exact: true })
    await approve.scrollIntoViewIfNeeded()
    await expect(approve).toBeInViewport({ ratio: 1 })
    await expect(approve).toBeEnabled()
    await approve.click()
    await expect.poll(() => submitted).toEqual({ rootFolderId: 2, profileId: 4, pauseDays: 21, budgetBytes: 12 * GIB })
    await expect(dialog).toHaveCount(0)
    const notice = page.getByRole('status').filter({ hasText: 'Approved the binge' })
    await expect(notice).toBeInViewport()
  })
}

async function mockPolicy(page: import('@playwright/test').Page) {
  await page.route('**/api/v1/binge/defaults?*', (route) => route.fulfill({ json: {
    mediaItemId: 0, rootFolderId: 0, profileId: 4, pauseDays: 21, lookahead: 3, keepAfter: 1,
    episodeBytes: 2 * GIB, budgetEstimate: 12 * GIB, reacquire: [],
  } }))
  await page.route('**/api/v1/rootfolders', (route) => route.fulfill({ json: [
    { id: 2, path: '/tv', kind: 'series', freeBytes: 0, accessible: true },
  ] }))
  await page.route('**/api/v1/profiles', (route) => route.fulfill({ json: [
    { id: 4, name: 'HD-1080p', target: { source: 'webdl', resolution: 1080 }, upgradesAllowed: true, downloadPriority: 0 },
  ] }))
}

test('a refused approval rereads the plan and stops offering a decision', async ({ page }) => {
  let plans: unknown[] = [pending]
  await page.route('**/api/v1/binge/plans', (route) => route.fulfill({ json: plans }))
  await mockPolicy(page)
  await page.route('**/api/v1/binge/plans/7/approve', async (route) => {
    // Approved elsewhere meanwhile: the server refuses, and the list now says so.
    plans = [{ ...pending, state: 'active', waiting: '' }]
    await route.fulfill({ status: 409, json: { message: 'only a pending plan can be approved' } })
  })
  await page.goto('/binges')
  await page.getByRole('button', { name: 'Review…', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: /Approve binge/ })
  await dialog.getByRole('button', { name: 'Approve', exact: true }).click()
  await expect(dialog.getByText('only a pending plan can be approved')).toBeVisible()
  await expect(dialog.getByText('This plan has been approved since you opened it.', { exact: false })).toBeVisible()
  await expect(dialog.getByRole('button', { name: 'Approve', exact: true })).toHaveCount(0)
  await expect(dialog.getByRole('button', { name: 'Decline…', exact: true })).toHaveCount(0)
})

test('pending binge plans wait in the Requests view and its badge', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 })
  await page.route('**/api/v1/auth/me', (route) => route.fulfill({ status: 401, json: { message: 'not signed in' } }))
  await page.route('**/api/v1/binge/plans', (route) => route.fulfill({ json: [pending, dormant] }))
  await mockPolicy(page)
  await page.goto('/requests')
  await expect(page.locator('.sidebar a[href="/requests"] .nav-count')).toHaveText('1')
  const section = page.getByRole('region', { name: 'Binge plans waiting for you' })
  await expect(section.getByText('Show not in the library yet (TMDB 95396)')).toBeVisible()
  await expect(section.getByText('TMDB 1399')).toHaveCount(0)
  await section.getByRole('button', { name: 'Review…', exact: true }).click()
  await expect(page.getByRole('dialog', { name: /Approve binge/ })).toBeVisible()
})

test('the Binges page adds a new series with Binge as its monitoring', async ({ page }) => {
  await page.route('**/api/v1/binge/plans', (route) => route.fulfill({ json: [] }))
  await page.goto('/binges')
  await page.getByRole('button', { name: 'Add a series to binge…', exact: true }).click()
  await expect(page).toHaveURL(/\/add\?.*monitor=binge/)
  await expect(page.getByRole('combobox', { name: 'Episode monitoring' })).toHaveValue('binge')
  await expect(page.getByText('Adding turns binge on', { exact: false })).toBeVisible()
  await expect(page.getByRole('checkbox', { name: 'Search on add' })).toHaveCount(0)
})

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
const dormant = {
  ...pending, id: 8, mediaItemId: 0, tmdbId: 1399, title: '', state: 'dormant', waiting: 'invited',
  members: [member(3, 'u-mia', 'Mia', 'invited', { planId: 8 })], createdAt: '2026-12-09T12:00:00Z',
}

for (const width of [390, 1280]) {
  test(`a pending binge is approved from the list with its defaults shown first at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 700 })
    let plans: unknown[] = [pending, dormant]
    let submitted: Record<string, unknown> | undefined
    await page.route('**/api/v1/binge/plans', (route) => route.fulfill({ json: plans }))
    await page.route('**/api/v1/binge/defaults?*', (route) => route.fulfill({ json: {
      mediaItemId: 0, rootFolderId: 0, profileId: 4, pauseDays: 21, lookahead: 3, keepAfter: 1,
      episodeBytes: 2 * GIB, budgetEstimate: 12 * GIB,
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
    // An owner-started plan's people are invited, shown apart from members.
    await expect(page.getByText('Invited, not yet accepted')).toBeVisible()
    await expect(page.getByText('Waiting for invited people to accept in Cinema.', { exact: false })).toBeVisible()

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

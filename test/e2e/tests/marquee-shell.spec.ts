import { expect, test, type Page } from '@playwright/test'

// The Marquee layout's navigation containers (docs/MARQUEE_DESIGN_CONTRACT.md
// §4): sidebar at 1200 and wider, icon rail 840–1199, bottom bar under 840.
// Geometry is asserted against the viewport, not toBeVisible(). The switch
// test is the regression for the shell remounting the page: choosing or
// leaving Marquee must restyle the current page in place at every width.

const DESTINATIONS = 11

function useLayout(page: Page, layout: string) {
  return page.addInitScript((value) => localStorage.setItem('monarr-layout', value), layout)
}

// The rectangle of every match, in viewport coordinates.
function rects(page: Page, selector: string) {
  return page.locator(selector).evaluateAll((nodes) =>
    nodes.map((node) => {
      const r = node.getBoundingClientRect()
      return { top: r.top, bottom: r.bottom, left: r.left, right: r.right, height: r.height, width: r.width }
    }),
  )
}

async function noSideScroll(page: Page) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(0)
}

test('Marquee sidebar at 1440px', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await useLayout(page, 'marquee')
  await page.goto('/settings')
  await expect(page.locator('html')).toHaveAttribute('data-layout', 'marquee')
  const [sidebar] = await rects(page, '.sidebar')
  expect(sidebar.left).toBe(0)
  expect(sidebar.width).toBe(232)
  const links = await rects(page, '.sidebar nav a')
  expect(links).toHaveLength(DESTINATIONS)
  for (const link of links) {
    expect(link.right).toBeLessThanOrEqual(sidebar.right)
    expect(link.bottom).toBeLessThanOrEqual(900)
  }
  await expect(page.locator('.mobile-tabs')).toHaveCount(0)
  await noSideScroll(page)
})

test('Marquee icon rail at 1000px fits the viewport at every scroll position', async ({ page }) => {
  await page.setViewportSize({ width: 1000, height: 600 })
  await useLayout(page, 'marquee')
  await page.goto('/settings')
  for (const scroll of [0, 400]) {
    await page.evaluate((y) => window.scrollTo(0, y), scroll)
    const [rail] = await rects(page, '.sidebar nav')
    expect(rail.width).toBe(88)
    expect(rail.top).toBeGreaterThanOrEqual(0)
    expect(rail.bottom).toBeLessThanOrEqual(600)
  }
  await page.evaluate(() => window.scrollTo(0, 0))
  // The search and display strip sits above the page, beside the brand.
  const [search] = await rects(page, '.global-search')
  const [content] = await rects(page, '.content')
  expect(search.bottom).toBeLessThanOrEqual(content.top)
  expect(await page.evaluate(() => document.documentElement.style.scrollPaddingTop)).toBe('0px')
  await expect(page.locator('.mobile-tabs')).toHaveCount(0)
  await noSideScroll(page)
})

test('Marquee bottom bar at 800px carries every destination with 44px targets', async ({ page }) => {
  await page.setViewportSize({ width: 800, height: 700 })
  await useLayout(page, 'marquee')
  await page.goto('/settings')
  const [bar] = await rects(page, '.sidebar nav')
  expect(bar.left).toBe(0)
  expect(bar.right).toBe(800)
  expect(Math.round(bar.bottom)).toBe(700)
  const links = await rects(page, '.sidebar nav a')
  expect(links).toHaveLength(DESTINATIONS)
  for (const link of links) {
    expect(link.left).toBeGreaterThanOrEqual(0)
    expect(link.right).toBeLessThanOrEqual(800)
    expect(link.bottom).toBeLessThanOrEqual(700)
    expect(link.height).toBeGreaterThanOrEqual(44)
  }
  // Focus and revealed results are kept clear of the bar.
  expect(await page.evaluate(() => document.documentElement.style.scrollPaddingBottom)).toBe(`${Math.round(bar.height)}px`)
  // Controls are touch-sized (design reference §2).
  const controls = await rects(page, '.content :is(button, select, input[type="text"], input:not([type]))')
  expect(controls.length).toBeGreaterThan(0)
  for (const control of controls.filter((c) => c.width > 0)) expect(control.height).toBeGreaterThanOrEqual(44)
  await expect(page.locator('.mobile-tabs')).toHaveCount(0)
  await noSideScroll(page)

  // Wide tables scroll inside their card, not the page (System's tasks).
  await page.goto('/system')
  await expect(page.locator('.panel table').first()).toBeAttached()
  await noSideScroll(page)
  const spill = await page.locator('.panel').evaluateAll((panels) =>
    panels.filter((panel) => getComputedStyle(panel).overflowX === 'visible' && panel.scrollWidth > panel.clientWidth).length,
  )
  expect(spill).toBe(0)
  // The phone table treatment covers the whole compact range, whatever the
  // fixture's table widths happen to be: the card scrolls, the table keeps
  // its columns readable.
  const treatment = await page.locator('.panel:has(table)').evaluateAll((panels) =>
    panels.map((panel) => [getComputedStyle(panel).overflowX, getComputedStyle(panel.querySelector('table')!).minWidth]),
  )
  expect(treatment.length).toBeGreaterThan(0)
  for (const pair of treatment) expect(pair).toEqual(['auto', '560px'])
})

test('Marquee at 390px uses the phone shell', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 800 })
  await useLayout(page, 'marquee')
  await page.goto('/settings')
  await expect(page.locator('.sidebar')).toHaveCount(0)
  const [tabs] = await rects(page, '.mobile-tabs')
  expect(Math.round(tabs.bottom)).toBe(800)
  for (const tab of await rects(page, '.mobile-tab')) {
    expect(tab.right).toBeLessThanOrEqual(390)
    expect(tab.height).toBeGreaterThanOrEqual(44)
  }
  await noSideScroll(page)
})

test('Marquee item links have room for a pointer or a finger', async ({ page }) => {
  await page.route('**/api/v1/profiles', (route) => route.fulfill({ json: [] }))
  await page.route('**/api/v1/queue', (route) => route.fulfill({ json: [] }))
  await page.route('**/api/v1/library/4243', (route) => route.fulfill({ json: {
    id: 4243, kind: 'movie', title: 'Dune', year: 1984, monitored: true, ids: { imdb: 'tt0087182' },
    genres: [], ratings: [], seasons: [], files: [], copies: [], aliases: [], countries: [], identitySources: [],
    downloadPriority: 0, downloadPriorityOverride: null, qualityProfileId: 1, rootFolderId: 1,
  } }))
  await page.route('**/api/v1/library/4243/status', (route) => route.fulfill({
    json: {
      mediaItemId: 4243, kind: 'movie', generatedAt: Date.now(), active: false, done: true,
      headline: { state: 'done', title: 'In Cinema' }, stages: [], history: [],
    },
  }))
  await page.route('**/api/v1/library/4243/replacement-operations', (route) =>
    route.fulfill({ json: { operations: [], openReports: [] } }),
  )
  await useLayout(page, 'marquee')
  await page.goto('/library/4243')
  const back = page.getByRole('link', { name: /← Library/ })
  const imdb = page.getByRole('link', { name: /IMDb/ })
  for (const width of [1440, 840, 839, 390]) {
    await page.setViewportSize({ width, height: 844 })
    // Crossing the phone breakpoint remounts the page in the new shell.
    for (const link of [back, imdb]) {
      await expect.poll(async () => {
        const box = await link.boundingBox()
        return box && box.width >= 24 && box.height === (width < 840 ? 44 : 32)
      }).toBe(true)
    }
    await noSideScroll(page)
  }
})

test('switching layouts at 800px keeps the page mounted: input, scroll and focus survive', async ({ page }) => {
  await page.setViewportSize({ width: 800, height: 700 })
  await useLayout(page, 'classic')
  await page.goto('/settings')
  const html = page.locator('html')
  await expect(html).toHaveAttribute('data-layout', 'classic')

  const display = page.locator('details.display-settings')
  await display.locator('summary').click()
  const layoutSelect = display.getByLabel('Layout')
  await expect(layoutSelect).toBeVisible()

  const field = page.getByPlaceholder('Name', { exact: true }).first()
  await field.click()
  await field.pressSequentially('typed before switching')
  await page.evaluate(() => window.scrollTo(0, 300))
  await expect.poll(() => page.evaluate(() => window.scrollY)).toBe(300)
  await expect(field).toBeFocused()

  // Change the picker's value the way its own change event does, without
  // moving focus or scroll to it: the question is what happens to the page.
  const choose = (layout: string) =>
    layoutSelect.evaluate((select: HTMLSelectElement, value) => {
      select.value = value
      select.dispatchEvent(new Event('change', { bubbles: true }))
    }, layout)

  for (const layout of ['marquee', 'classic']) {
    await choose(layout)
    await expect(html).toHaveAttribute('data-layout', layout)
    await expect(field).toHaveValue('typed before switching')
    await expect(field).toBeFocused()
    expect(await page.evaluate(() => window.scrollY)).toBe(300)
    await expect(display).toHaveAttribute('open', '')
  }
  // Back in Classic, the bottom bar is gone and the sidebar is the sidebar.
  expect(await page.locator('.sidebar nav').evaluate((nav) => getComputedStyle(nav).position)).not.toBe('fixed')
  await page.evaluate(() => localStorage.setItem('monarr-layout', 'classic'))
})

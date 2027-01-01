import { expect, test, type Page } from '@playwright/test'

// ADR 0031 §4-5 in the profile editor: every control that removes itself
// hands focus to what took its place (CLAUDE.md §5), and the device panel
// opens in view, closes on Escape, and returns focus to its trigger — also
// after "Use this device's order" turns the preference on.
test.use({ serviceWorkers: 'block' })

const device = {
  source: 'cinema', id: 'a1b2c3d4', device: 'Living room TV', client: 'plurx tvOS', user: 'paul',
  fel: false, dolbyVision: true, profile5: true, profile10: true, hdr10plus: false, hdr10: true, hlg: true,
  hdrOrder: ['dv-p7-fel', 'dv-p7-mel', 'dv-p8', 'dv-p10', 'dv-p5', 'dv-p10-0', 'hdr10plus', 'hdr10', 'hlg'],
  hdrTies: [['dv-p7-fel', 'dv-p7-mel', 'dv-p8', 'dv-p10', 'dv-p5', 'dv-p10-0'], ['hdr10plus', 'hdr10']],
  hdrReject: [],
}

async function openEditor(page: Page) {
  await page.route('**/api/v1/hdr/devices', route => route.fulfill({ json: { devices: [device], errors: [] } }))
  await page.goto('/settings')
  const panel = page.locator('#profiles')
  await panel.getByRole('button', { name: 'New profile' }).click()
}

test('the HDR editor keeps focus on the control that replaced the one pressed', async ({ page }) => {
  await openEditor(page)
  const hdr = page.getByRole('group', { name: 'HDR and Dolby Vision' })
  await hdr.getByRole('button', { name: 'Rank by HDR and Dolby Vision' }).click()
  await expect(hdr.getByRole('button', { name: 'Remove DV P7 FEL' })).toBeFocused()
  await hdr.getByRole('button', { name: 'Remove DV P7 FEL' }).click()
  await expect(hdr.getByRole('button', { name: 'Remove DV P7 MEL' })).toBeFocused()
  await hdr.getByRole('button', { name: 'Remove HDR preference' }).click()
  const enable = hdr.getByRole('button', { name: 'Rank by HDR and Dolby Vision' })
  await expect(enable).toBeFocused()

  const trigger = hdr.getByRole('button', { name: 'Derive order from device' })
  await trigger.click()
  const devices = hdr.getByTestId('hdr-devices')
  await expect(devices).toBeInViewport()
  await expect(devices).toBeFocused()
  await expect(devices).toContainText('Living room TV')
  await page.keyboard.press('Escape')
  await expect(devices).toHaveCount(0)
  await expect(trigger).toBeFocused()

  await trigger.click()
  await devices.getByRole('button', { name: "Use this device's order" }).click()
  await expect(devices).toHaveCount(0)
  await expect(trigger).toBeFocused()
  await expect(hdr.getByTestId('hdr-order')).toContainText('DV P7 FEL')
})

for (const width of [390, 1280]) {
  test(`profile 10 tiers can be ranked from suggestions or a device at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    if (width === 1280) await page.addInitScript(() => localStorage.setItem('monarr-layout', 'theater'))
    await openEditor(page)
    const hdr = page.getByRole('group', { name: 'HDR and Dolby Vision' })
    const button = (name: string) => hdr.getByRole('button', { name, exact: true })
    await button('Rank by HDR and Dolby Vision').click()
    await expect(hdr.locator('.hdr-chip.reject')).toHaveText(['DV P5 ×', 'DV P10.0 ×'])
    await button('Stop rejecting DV P10.0').click()

    const order = hdr.getByTestId('hdr-order')
    for (const label of ['DV P10', 'DV P10.0']) {
      await button(`Prefer ${label}`).click()
      await expect(button(`Remove ${label}`)).toBeFocused()
      await expect(order.getByText(label, { exact: true })).toBeInViewport({ ratio: 1 })
    }
    const tiers = order.locator('.hdr-tier').filter({ hasText: /^DV P10/ })
    await expect(tiers).toHaveText(['DV P10', 'DV P10.0'])
    await button('Move DV P10.0 up').click()
    await expect(tiers).toHaveText(['DV P10.0', 'DV P10'])
    await expect(tiers.first()).toBeInViewport({ ratio: 1 })
    await button('Move DV P10 up').click()
    await expect(tiers).toHaveText(['DV P10', 'DV P10.0'])
    await expect(tiers.first()).toBeInViewport({ ratio: 1 })

    const trigger = button('Derive order from device')
    await trigger.click()
    const devices = hdr.getByTestId('hdr-devices')
    await expect(devices).toBeFocused()
    const profile10 = devices.getByText('P10 (AV1)', { exact: true })
    await expect(profile10).toBeInViewport({ ratio: 1 })
    // A sticky bar can obscure a control inside the viewport. Hit-test
    // before any Playwright click has a chance to scroll the panel again.
    const close = button('Close devices')
    await expect.poll(() => close.evaluate(el => {
      const box = el.getBoundingClientRect()
      return el.contains(document.elementFromPoint(box.x + box.width / 2, box.y + box.height / 2))
    })).toBe(true)
    await expect(devices.locator('span:text-is("P10 (AV1)") + span')).toHaveText('Dolby Vision')
    await button("Use this device's order").click()
    await expect(trigger).toBeFocused()
    await expect(order.locator('li.tied .hdr-tier')).toHaveText(['DV P7 MEL', 'DV P8', 'DV P10', 'DV P5', 'DV P10.0', 'HDR10'])
  })
}

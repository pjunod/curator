import { describe, expect, it } from 'vitest'
import { fmtWhen, upgradeCheckLine } from './itemStatus'

describe('upgradeCheckLine', () => {
  it('gives the check its own time and result', () => {
    const at = new Date(2026, 11, 30, 20, 12).getTime()
    expect(upgradeCheckLine({ at, detail: 'automatic · 11 seen, 0 accepted' }))
      .toBe(`Last upgrade check: ${fmtWhen(at)} · automatic · 11 seen, 0 accepted`)
  })
  it('says so when none has been made', () => {
    expect(upgradeCheckLine({})).toBe('Last upgrade check: none since this file was added')
  })
})

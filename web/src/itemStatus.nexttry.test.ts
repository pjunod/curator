import { describe, expect, it } from 'vitest'
import { fmtNextTry } from './itemStatus'

describe('fmtNextTry', () => {
  const now = new Date(2026, 11, 7, 20, 0)
  it('shows only the time today', () => {
    expect(fmtNextTry(new Date(2026, 11, 7, 20, 38).getTime(), now)).not.toMatch(/Mon|Tue|Wed|Thu|Fri|Sat|Sun/)
  })
  it('names the day when it is not today', () => {
    const at = new Date(2026, 11, 8, 1, 38)
    expect(fmtNextTry(at.getTime(), now)).toContain(at.toLocaleDateString([], { weekday: 'short' }))
  })
})

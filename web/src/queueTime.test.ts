import { describe, expect, it } from 'vitest'
import { awaitingText, fmtDuration, measuredText } from './queueTime'

describe('awaitingText', () => {
  const now = Date.parse('2026-11-07T12:00:00Z')
  it('shows how long an awaiting_import row has waited', () => {
    expect(awaitingText('2026-11-07T09:30:00Z', now)).toBe('Waiting for your approval for 2h 30m')
    expect(awaitingText('2026-11-04T12:00:00Z', now)).toBe('Waiting for your approval for 3d 0h')
  })
  it('says nothing it does not know', () => {
    expect(awaitingText(undefined, now)).toBe('Waiting for your approval')
    expect(awaitingText('not a date', now)).toBe('Waiting for your approval')
  })
})

describe('measuredText', () => {
  const GB = 1024 ** 3, MB = 1024 ** 2
  it('says how long is left at the current speed', () => {
    expect(measuredText(4 * GB, 44 * GB, 80 * MB)).toBe('4.0 GB / 44.0 GB · 80.0 MB/s · 8m 32s remaining')
  })
  it('claims no speed or time it does not know', () => {
    expect(measuredText(4 * GB, 44 * GB)).toBe('4.0 GB / 44.0 GB')
    expect(measuredText(44 * GB, 44 * GB, 80 * MB)).toBe('44.0 GB / 44.0 GB')
  })
})

describe('fmtDuration', () => {
  it('rounds to minutes and caps the units', () => {
    expect(fmtDuration(0)).toBe('now')
    expect(fmtDuration(59 * 60000)).toBe('59m')
    expect(fmtDuration(49 * 3600000)).toBe('2d 1h')
  })
})

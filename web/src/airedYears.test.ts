import { describe, expect, it } from 'vitest'
import type { SeasonInfo } from './api'
import { airedYears, type AiredYearsInput } from './airedYears'

// Every test pins its "today" so the expectations never drift with the clock.
const TODAY = '2026-12-08'

function season(number: number, ...airDates: string[]): SeasonInfo {
  return {
    number,
    monitored: true,
    episodes: airDates.map((airDate, i) => ({
      id: number * 100 + i,
      seasonNumber: number,
      episodeNumber: i + 1,
      title: `Episode ${i + 1}`,
      airDate,
      monitored: true,
      hasFile: false,
    })),
  }
}

function series(over: Partial<AiredYearsInput> = {}): AiredYearsInput {
  return {
    kind: 'series',
    year: 2016,
    releaseDate: '2016-09-12',
    status: 'Returning Series',
    ended: false,
    seasons: [season(1, '2016-09-12', '2016-12-05'), season(2, '2017-09-11', '2017-12-04')],
    ...over,
  }
}

describe('airedYears', () => {
  it('runs to present while the series is still airing', () => {
    expect(airedYears(series(), TODAY)).toBe('2016 – present')
    expect(airedYears(series({ status: 'Running' }), TODAY)).toBe('2016 – present')
  })

  it('closes the range at the last aired regular episode once ended', () => {
    expect(airedYears(series({ status: 'Ended', ended: true }), TODAY)).toBe('2016 – 2017')
  })

  it('shows one year for an ended series that aired within one year', () => {
    const one = series({ status: 'Canceled', ended: true, seasons: [season(1, '2016-09-12', '2016-12-05')] })
    expect(airedYears(one, TODAY)).toBe('2016')
  })

  it('does not let specials move the end year', () => {
    const withLateSpecial = series({
      status: 'Ended',
      ended: true,
      seasons: [season(0, '2024-12-30'), season(1, '2016-09-12', '2016-12-05'), season(2, '2019-01-02')],
    })
    expect(airedYears(withLateSpecial, TODAY)).toBe('2016 – 2019')
  })

  it('ignores future-dated placeholders on an ended series', () => {
    const placeholder = series({ status: 'Ended', ended: true, seasons: [season(1, '2016-09-12', '2030-01-01')] })
    expect(airedYears(placeholder, TODAY)).toBe('2016')
  })

  it('ignores missing and malformed episode dates', () => {
    const gaps = series({ status: 'Ended', ended: true, seasons: [season(1, '2016-09-12', '', 'TBA'), season(2, '', '2018-03-01')] })
    expect(airedYears(gaps, TODAY)).toBe('2016 – 2018')
  })

  it('does not claim "present" without a known status', () => {
    expect(airedYears(series({ status: '' }), TODAY)).toBe('2016')
    expect(airedYears(series({ status: '   ' }), TODAY)).toBe('2016')
    // An older server, or a fixture, can omit status and ended altogether.
    const bare = { ...series(), status: undefined, ended: undefined } as unknown as AiredYearsInput
    expect(airedYears(bare, TODAY)).toBe('2016')
  })

  it('shows only the year for a series that has not premiered yet', () => {
    const upcoming = series({ year: 2027, releaseDate: '2027-01-15', seasons: [season(1, '2027-01-15')] })
    expect(airedYears(upcoming, TODAY)).toBe('2027')
  })

  it('treats a premiere today as aired', () => {
    const premiere = series({ year: 2026, releaseDate: TODAY, seasons: [season(1, TODAY)] })
    expect(airedYears(premiere, TODAY)).toBe('2026 – present')
  })

  it('falls back to the earliest regular episode when the year is unknown', () => {
    expect(airedYears(series({ year: 0, releaseDate: '' }), TODAY)).toBe('2016 – present')
    expect(airedYears(series({ year: 0, releaseDate: '', status: 'Ended', ended: true }), TODAY)).toBe('2016 – 2017')
  })

  it('renders nothing when no start year is known', () => {
    expect(airedYears(series({ year: 0, releaseDate: '', seasons: [season(1, '')] }), TODAY)).toBe('')
    expect(airedYears(series({ year: 0, releaseDate: '', seasons: [] }), TODAY)).toBe('')
  })

  it('never renders a backwards range', () => {
    const odd = series({ year: 2018, status: 'Ended', ended: true, seasons: [season(1, '2016-09-12')] })
    expect(airedYears(odd, TODAY)).toBe('2018')
  })

  it('keeps the plain year for movies and books', () => {
    expect(airedYears({ ...series(), kind: 'movie', seasons: [] }, TODAY)).toBe('2016')
    expect(airedYears({ ...series(), kind: 'book', seasons: [] }, TODAY)).toBe('2016')
  })
})

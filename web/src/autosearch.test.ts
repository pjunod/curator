import { describe, expect, it } from 'vitest'
import type { AutoSearchResult, AutoSearchTarget, OpenSearch } from './api'
import { describeAutoSearch } from './autosearch'

function target(over: Partial<AutoSearchTarget> = {}): AutoSearchTarget {
  return {
    wantableId: 'movie:1',
    label: 'Blade Runner (1982)',
    seen: 0,
    matched: 0,
    accepted: 0,
    ...over,
  }
}

function result(targets: AutoSearchTarget[]): AutoSearchResult {
  return { grabbed: targets.filter((t) => t.grabbed).length, targets }
}

describe('describeAutoSearch', () => {
  it('names the release it grabbed', () => {
    const msg = describeAutoSearch(
      result([target({ seen: 9, matched: 3, accepted: 2, grabbed: 'Blade.Runner.1982.2160p' })]),
    )
    expect(msg).toContain('Blade.Runner.1982.2160p')
  })

  it('counts multiple grabs rather than naming one', () => {
    const msg = describeAutoSearch(
      result([
        target({ wantableId: 'season:1:1', label: 'Show season 1', grabbed: 'Show.S01' }),
        target({ wantableId: 'season:1:2', label: 'Show season 2', grabbed: 'Show.S02' }),
      ]),
    )
    expect(msg).toContain('2 releases')
  })

  it('explains eligibility when there are no targets', () => {
    expect(describeAutoSearch({ grabbed: 0, targets: [] })).toContain('Check monitoring selections and air dates')
  })

  // The three no-grab outcomes have to read differently. They were all one
  // sentence before, which is how an auto search that never ran at all looked
  // exactly like one that ran and found nothing.
  it('distinguishes empty indexers from a non-match from a profile rejection', () => {
    const nothing = describeAutoSearch(result([target({ seen: 0 })]))
    const noMatch = describeAutoSearch(result([target({ seen: 6, matched: 0 })]))
    const declined = describeAutoSearch(result([target({ seen: 6, matched: 4, accepted: 0 })]))

    expect(nothing).toContain('No releases came back')
    expect(noMatch).toContain('none of them were')
    expect(declined).toContain('quality profile turned every one down')
    expect(new Set([nothing, noMatch, declined]).size).toBe(3)
  })

  it('tells the user monitoring is off, and how to fix it', () => {
    const msg = describeAutoSearch(result([target({ skipped: 'unmonitored' })]))
    expect(msg).toContain('not monitored')
    expect(msg).toContain('Turn monitoring on')
  })

  it('tells the user a download is already running', () => {
    const msg = describeAutoSearch(result([target({ skipped: 'downloading' })]))
    expect(msg).toContain('already in progress')
  })

  it('breaks down a mixed set of skips', () => {
    const msg = describeAutoSearch(
      result([target({ skipped: 'unmonitored' }), target({ skipped: 'downloading' })]),
    )
    expect(msg).toContain('1 not monitored')
    expect(msg).toContain('1 already downloading')
  })

  it('mentions skipped targets alongside a searched one', () => {
    const msg = describeAutoSearch(
      result([target({ seen: 3, matched: 0 }), target({ skipped: 'downloading' })]),
    )
    expect(msg).toContain('1 other target(s) skipped')
  })

  it('surfaces an error over a bare count', () => {
    const msg = describeAutoSearch(result([target({ error: 'indexer refused the query' })]))
    expect(msg).toContain('indexer refused the query')
  })
})

it('explains deferred season comparison without claiming a grab', () => {
 expect(describeAutoSearch({grabbed:0,targets:[target({skipped:'queued'})]})).toContain('Queued the Blade Runner (1982) search.')
})

describe('describeAutoSearch with unsearched indexers', () => {
  // A refused search and an empty one both see zero releases. Only one of
  // them means there is nothing to grab.
  it('says the indexers were not asked instead of claiming nothing exists', () => {
    const line = 'nzb.life: indexer search request allowance exhausted; retry at 2026-10-04T18:42:05Z'
    const sameDay = new Date('2026-10-04T18:36:00Z')
    const msg = describeAutoSearch(result([target({ seen: 0, incomplete: [line] })]), sameDay)
    expect(msg).not.toContain('No releases came back')
    expect(msg).toContain('not every indexer could be searched')
    expect(msg).toContain('nzb.life: indexer search request allowance exhausted')
    expect(msg).toContain('retry after')
    expect(msg).not.toContain('2026-10-04T18:42:05Z')

    // Six minutes away needs no date; three days away does.
    const weekday = new Date('2026-10-04T18:42:05Z').toLocaleDateString([], { weekday: 'short' })
    expect(msg).not.toContain(`retry after ${weekday}`)
    const earlier = describeAutoSearch(
      result([target({ seen: 0, incomplete: [line] })]),
      new Date('2026-10-01T18:36:00Z'),
    )
    expect(earlier).toContain(`retry after ${weekday}`)
  })

  it('mentions an indexer that was not searched alongside a real result', () => {
    const msg = describeAutoSearch(
      result([target({ seen: 6, matched: 0, incomplete: ['drunkenslug: timeout'] })]),
    )
    expect(msg).toContain('none of them were')
    expect(msg).toContain('Not every indexer was searched — drunkenslug: timeout')
  })

  it('does not call a season queued when its comparison was not repeated', () => {
    const all = describeAutoSearch(result([target({ skipped: 'compared_recently' })]))
    expect(all).toContain('Not searched')
    expect(all).not.toContain('Queued')
    const mixed = describeAutoSearch(
      result([target({ skipped: 'queued' }), target({ skipped: 'compared_recently' })]),
    )
    expect(mixed).toContain('Queued the Blade Runner (1982) search.')
    expect(mixed).toContain('1 other season comparison was completed too recently')
  })
})

describe('describeAutoSearch with an unticked season', () => {
  const unticked = target({ wantableId: 'season:136:4', label: 'The Gilded Age season 4', skipped: 'unmonitored' })

  it('names the season instead of saying there are no eligible targets', () => {
    const msg = describeAutoSearch(result([unticked]))
    expect(msg).toContain('The Gilded Age season 4 has aired episodes missing but is not monitored')
    expect(msg).toContain('Monitor and search')
    expect(msg).not.toContain('No eligible targets')
  })

  it('adds the season to a queued comparison', () => {
    const msg = describeAutoSearch(result([target({ skipped: 'queued' }), unticked]))
    expect(msg).toContain('Queued the Blade Runner (1982) search.')
    expect(msg).toContain('The Gilded Age season 4 has aired episodes missing')
  })

  it('adds the season when the monitored seasons were compared moments ago', () => {
    const msg = describeAutoSearch(result([target({ skipped: 'compared_recently' }), unticked]))
    expect(msg).toContain('compared moments ago')
    expect(msg).toContain('The Gilded Age season 4')
  })
})

describe('describeAutoSearch season searches', () => {
  const fmt = (ms: number) => `t${ms}`
  const search = (over: Partial<OpenSearch> = {}): OpenSearch => ({
    jobId: 9, mediaItemId: 136, title: 'The Gilded Age', copyId: 1, season: 4, askedBy: 'you', state: 'queued',
    reason: '', detail: '', answered: 0, indexers: 2, releases: 0, ...over,
  })
  const season = (over: Partial<AutoSearchTarget> = {}) =>
    target({ wantableId: 'season:136:4', label: 'The Gilded Age season 4', skipped: 'queued', search: search(), ...over })

  it('says where to follow a newly queued season search', () => {
    const msg = describeAutoSearch(result([season()]), new Date(), fmt)
    expect(msg).toBe('Queued the Season 4 search. Follow it under Where it stands, or in Activity → Searches.')
  })

  it('falls back to the target label without a search, and counts several', () => {
    expect(describeAutoSearch(result([season({ search: undefined })]))).toContain('Queued the The Gilded Age season 4 search.')
    const many = describeAutoSearch(result([season(), season({ wantableId: 'season:136:5' })]))
    expect(many).toBe('Queued 2 season searches. Follow them under Where it stands, or in Activity → Searches.')
  })

  it('joins an open waiting search with its next try time', () => {
    const waiting = search({ state: 'waiting', detail: 'waiting for nzb.life', nextAt: 1234 })
    const msg = describeAutoSearch(result([season({ alreadyOpen: true, search: waiting })]), new Date(), fmt)
    expect(msg).toBe("Season 4 is already being searched. It's waiting for nzb.life, next try t1234.")
    const noTime = describeAutoSearch(result([season({ alreadyOpen: true, search: { ...waiting, nextAt: undefined } })]), new Date(), fmt)
    expect(noTime).toBe("Season 4 is already being searched. It's waiting for nzb.life.")
  })

  it('describes an open search that is comparing or in line', () => {
    expect(describeAutoSearch(result([season({ alreadyOpen: true, search: search({ state: 'comparing' }) })])))
      .toBe('Season 4 is already being searched — comparing releases now.')
    expect(describeAutoSearch(result([season({ alreadyOpen: true, search: search({ state: 'queued', position: 3 }) })])))
      .toBe('Season 4 is already being searched — #3 in line.')
  })

  it('formats next try in the reader locale by default', () => {
    const at = new Date('2026-10-04T20:38:00').getTime()
    const msg = describeAutoSearch(result([season({ alreadyOpen: true, search: search({ state: 'waiting', detail: 'waiting', nextAt: at }) })]), new Date('2026-10-04T12:00:00'))
    expect(msg).toContain(`next try ${new Date(at).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' })}`)
  })

  it('explains a season compared moments ago', () => {
    const msg = describeAutoSearch(result([season({ skipped: 'compared_recently' })]))
    expect(msg).toBe('Not searched again: this was searched moments ago and nothing has changed. Try again in ten minutes, or use Interactive search.')
  })

  it('never points at System Jobs', () => {
    const waiting = search({ state: 'waiting', detail: 'waiting for nzb.life', nextAt: 1 })
    const outputs = [
      describeAutoSearch(result([season()])),
      describeAutoSearch(result([season(), season()])),
      describeAutoSearch(result([season({ alreadyOpen: true, search: waiting })])),
      describeAutoSearch(result([season({ skipped: 'compared_recently' })])),
      describeAutoSearch(result([season(), season({ skipped: 'compared_recently' })])),
    ]
    for (const out of outputs) expect(out).not.toContain('System Jobs')
  })
})

import { describe, expect, it } from 'vitest'
import { plan } from './binge.fixtures'
import {
  approveBlocked, editPatch, endText, episodeText, estimateText, filterPlans, offloadWaiting, planForShow, startChoices,
  usage, waitingOnOwner, waitingText,
} from './bingeView'
import { member } from './binge.fixtures'

describe('binge plan wording', () => {
  it('names the members a group wait is for', () => {
    expect(waitingText(plan({ waiting: 'group', waitingFor: ['u-mia'] }))).toBe(
      'Waiting for the group: Mia has to catch up before the lead moves on.')
    expect(waitingText(plan({ waiting: 'group', waitingFor: ['u-mia', 'u-sam'] }))).toContain('Mia and Sam have to catch up')
    expect(waitingText(plan({ waiting: 'space' }))).toContain('at its budget')
    expect(waitingText(plan({ waiting: 'invited' }))).toContain('accept in Cinema')
    expect(waitingText(plan())).toBe('')
  })

  it('says why a complete plan is still open', () => {
    const kept = (reason: string) => ({ season: 1, episode: 1, state: 'kept', reason })
    const sync = offloadWaiting(plan({ state: 'complete', episodes: [kept('sync'), kept('sync'), kept('keep_after')] }))
    expect(sync?.reason).toBe('sync')
    expect(sync?.text).toBe('Complete, waiting to offload: 2 watched episodes stay on disk until a fresh watch-state snapshot from Cinema confirms them.')
    const unavailable = offloadWaiting(plan({ state: 'complete', episodes: [kept('offload_unavailable')] }))
    expect(unavailable?.reason).toBe('offload_unavailable')
    expect(unavailable?.text).toContain('Cinema would drop their watch history')
    expect(offloadWaiting(plan({ episodes: [kept('keep_after')] }))).toBeNull()
  })

  it('gives every end its reason', () => {
    expect(endText(plan({ state: 'ended', endReason: 'offload_unavailable' }))).toContain('without offloading')
    expect(endText(plan({ state: 'ended', endReason: 'requester' }))).toBe('Ended by Sam, who started it.')
    expect(endText(plan({ state: 'ended', endReason: 'dormant' }))).toBe('Ended after 90 days dormant, with no one watching.')
    expect(endText(plan({ state: 'declined', declinedReason: 'Disk is full' }))).toBe('Declined: Disk is full.')
    expect(endText(plan())).toBe('')
  })

  it('reads episode states, naming who a kept episode waits for', () => {
    const p = plan()
    expect(episodeText({ season: 1, episode: 2, state: 'kept', reason: 'waiting_for', waiting_for: ['u-mia'] }, p)).toBe('kept for Mia')
    expect(episodeText({ season: 1, episode: 4, state: 'downloading', progress: 0.42 }, p)).toBe('downloading 42%')
    expect(episodeText({ season: 2, episode: 1, state: 'not_aired', air_date: '2027-01-17' }, p)).toBe('airs 2027-01-17')
    expect(episodeText({ season: 1, episode: 6, state: 'waiting_space' }, p)).toBe('waiting for space')
  })

  it('shows usage against the budget', () => {
    expect(usage(plan()).text).toBe('3.0 GB of 12.0 GB')
    expect(usage(plan()).fraction).toBeCloseTo(0.25)
    expect(usage(plan({ usageBytes: 13 * 1024 ** 3 })).over).toBe(true)
  })

  it('explains the estimate before commit', () => {
    expect(estimateText({ episodeBytes: 2 * 1024 ** 3, lookahead: 3, keepAfter: 1, budgetEstimate: 12 * 1024 ** 3 }))
      .toBe('Estimate 12.0 GB: about 2.0 GB an episode × 6 (3 ahead, 1 kept behind, 2 spare).')
  })
})

describe('binge plan lists', () => {
  it('filters open and ended plans, pending first', () => {
    const plans = [
      plan({ id: 1, createdAt: '2026-12-03T00:00:00Z' }),
      plan({ id: 2, state: 'pending_approval', createdAt: '2026-12-01T00:00:00Z' }),
      plan({ id: 3, state: 'ended' }),
      plan({ id: 4, state: 'declined' }),
    ]
    expect(filterPlans(plans, 'open').map((p) => p.id)).toEqual([2, 1])
    expect(filterPlans(plans, 'ended').map((p) => p.id).sort()).toEqual([3, 4])
  })

  it("finds a show's open plan before its ended ones", () => {
    const plans = [plan({ id: 1, state: 'ended', createdAt: '2026-12-09T00:00:00Z' }), plan({ id: 2 }), plan({ id: 3, mediaItemId: 99, tmdbId: 1 })]
    expect(planForShow(plans, 12, 95396)?.id).toBe(2)
    expect(planForShow([plans[0]], 12, 95396)?.id).toBe(1)
    // A pending plan for a show Curator did not have yet matches by tmdb.
    expect(planForShow([plan({ id: 5, mediaItemId: 0 })], 12, 95396)?.id).toBe(5)
    expect(planForShow(plans, 50, 50)).toBeUndefined()
  })

  it('offers regular episodes only as starting points', () => {
    const ep = (s: number, e: number) => ({ id: s * 100 + e, seasonNumber: s, episodeNumber: e, title: '', airDate: '', monitored: false, hasFile: false })
    const choices = startChoices([
      { number: 2, monitored: false, episodes: [ep(2, 1)] },
      { number: 0, monitored: false, episodes: [ep(0, 1)] },
      { number: 1, monitored: false, episodes: [ep(1, 2), ep(1, 1)] },
    ])
    expect(choices).toEqual([{ season: 1, episode: 1 }, { season: 1, episode: 2 }, { season: 2, episode: 1 }])
  })
})

describe('owner decisions', () => {
  it('saves only what changed, so a pause edit never rounds the budget', () => {
    const p = plan({ budgetBytes: 12.5 * 1024 ** 3, pauseDays: 21 })
    expect(editPatch(p, 13, 30)).toEqual({ pauseDays: 30 })
    expect(editPatch(p, 20, 21)).toEqual({ budgetBytes: 20 * 1024 ** 3 })
    expect(editPatch(p, 13, 21)).toEqual({})
  })

  it('explains why a plan can no longer be approved', () => {
    expect(approveBlocked(plan({ state: 'pending_approval' }))).toBe('')
    expect(approveBlocked(plan({ state: 'active' }))).toContain('approved since you opened it')
    expect(approveBlocked(plan({ state: 'declined' }))).toContain('declined')
  })

  it('counts plans and joins that wait on the owner', () => {
    const plans = [
      plan({ id: 1, state: 'pending_approval' }),
      plan({ id: 2, members: [member(), member({ id: 9, userId: 'u-jo', state: 'pending' })] }),
      plan({ id: 3 }),
      plan({ id: 4, state: 'ended', members: [member({ state: 'pending' })] }),
    ]
    expect(waitingOnOwner(plans).map((p) => p.id)).toEqual([1, 2])
  })
})

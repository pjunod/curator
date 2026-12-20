import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import type { BingeDefaults, QualityProfile, RootFolder } from './api'
import {
  ApproveSummary, EpisodeGrid, MemberList, PlanFacts, PlanReasons, PolicyFields, planTitle, policyBody, policyProblem,
  type PolicyDraft,
} from './Binge'
import { member, plan } from './binge.fixtures'
import { PlanMembers } from './pages/Binges'

const GIB = 1024 ** 3
const defaults: BingeDefaults = {
  mediaItemId: 12, rootFolderId: 0, profileId: 4, pauseDays: 21, lookahead: 3, keepAfter: 1,
  episodeBytes: 2 * GIB, budgetEstimate: 12 * GIB, reacquire: [], offloaded: [],
}
const roots = [
  { id: 1, path: '/movies', kind: 'movie', freeBytes: 0, accessible: true },
  { id: 2, path: '/tv', kind: 'series', freeBytes: 0, accessible: true },
] as RootFolder[]
const profiles = [
  { id: 4, name: 'HD-1080p', target: { source: 'webdl' } },
  { id: 5, name: 'Ebooks', target: { source: 'epub' } },
] as unknown as QualityProfile[]
const untouched: PolicyDraft = { rootFolderId: 0, profileId: 0, pauseDays: 21, budgetGiB: null }

describe('approve view', () => {
  it('shows the requester and each member with their start episode', () => {
    const html = renderToStaticMarkup(<ApproveSummary plan={plan({
      state: 'pending_approval', waiting: 'approval', mediaItemId: 0, title: '',
      members: [member({ next: null }), member({ id: 2, userId: 'u-jo', name: 'Jo', state: 'pending', joinedBy: 'request', fromSeason: 2, fromEpisode: 1 })],
    })} onDecide={() => undefined} />)
    expect(html).toContain('<strong>Sam</strong> asked to binge')
    expect(html).toContain('<strong>Sam</strong> · from S1 E1')
    expect(html).toContain('<strong>Jo</strong> · from S2 E1')
    expect(html).toContain('Approve join')
    expect(html).toContain('Approving adds it to the library')
    expect(html).toContain('TMDB 95396')
  })

  it('shows the defaults and the estimate before commit, and sends exactly what it showed', () => {
    const html = renderToStaticMarkup(<PolicyFields draft={untouched} onChange={() => undefined} roots={roots} profiles={profiles} defaults={defaults} />)
    expect(html).toContain('Estimate 12.0 GB: about 2.0 GB an episode × 6')
    expect(html).toContain('/tv')
    expect(html).not.toContain('/movies')
    expect(html).not.toContain('Ebooks')
    expect(html).toContain('value="12"')
    // No show root: the first series root, never "none", so imports have a home.
    expect(policyBody(untouched, defaults, roots)).toEqual({ rootFolderId: 2, profileId: 4, pauseDays: 21, budgetBytes: 12 * GIB })
    expect(policyBody({ ...untouched, budgetGiB: 20, pauseDays: 30 }, defaults, roots).budgetBytes).toBe(20 * GIB)
  })

  it('refuses to commit before the estimate is known or with invalid values', () => {
    expect(policyProblem(untouched, undefined, roots, profiles)).toContain('Waiting for the defaults')
    expect(policyProblem(untouched, defaults, roots, undefined)).toContain('Loading root folders and profiles')
    expect(policyProblem({ ...untouched, pauseDays: 5 }, defaults, roots, profiles)).toContain('7 to 90')
    expect(policyProblem({ ...untouched, budgetGiB: 0 }, defaults, roots, profiles)).toContain('more than 0')
    expect(policyProblem(untouched, defaults, roots, profiles)).toBe('')
  })

  it('shows a resolved root or profile the lists do not offer as itself', () => {
    const html = renderToStaticMarkup(<PolicyFields draft={untouched} onChange={() => undefined} roots={roots} profiles={profiles}
      defaults={{ ...defaults, rootFolderId: 1, profileId: 9 }} />)
    expect(html).toContain('<option value="1" selected="">/movies</option>')
    expect(html).toContain('<option value="9" selected="">Profile 9</option>')
  })
})

describe('members', () => {
  it('says an open plan nobody joined is waiting for Cinema, not short of members', () => {
    const p = plan({ state: 'dormant', waiting: 'join', openJoin: true, requesterUserId: '', requesterName: '', members: [] })
    expect(renderToStaticMarkup(<MemberList plan={p} />)).toContain('Anyone in Cinema can')
    expect(renderToStaticMarkup(<PlanMembers plan={p} />)).toContain('No one has joined yet')
  })

  it("lists each watching member's position and hides people who left", () => {
    const html = renderToStaticMarkup(<MemberList plan={plan({ members: [member(), member({ id: 3, name: 'Lee', state: 'left' })] })} />)
    expect(html).toContain('Next S1 E3')
    expect(html).not.toContain('Lee')
  })

  it('offers Remove on active and paused members only, and only where the owner may remove', () => {
    const p = plan({ members: [member(), member({ id: 3, name: 'Lee', state: 'paused' }), member({ id: 4, name: 'Jo', state: 'pending', joinedBy: 'request' })] })
    const html = renderToStaticMarkup(<MemberList plan={p} onRemove={() => {}} onDecide={() => {}} />)
    expect(html).toContain('Remove Lee from the binge')
    expect(html).not.toContain('Remove Jo from the binge')
    expect(html.match(/Remove…/g)?.length).toBe(2)
    expect(renderToStaticMarkup(<MemberList plan={p} />)).not.toContain('Remove…')
  })
})

describe('series panel', () => {
  const p = plan({
    waiting: 'group', waitingFor: ['u-mia'], holders: 2,
    window: [{ season: 1, episode: 3 }, { season: 1, episode: 4 }, { season: 1, episode: 5 }],
    episodes: [
      { season: 1, episode: 1, state: 'kept', reason: 'waiting_for', waiting_for: ['u-mia'] },
      { season: 1, episode: 2, state: 'ready' },
      { season: 1, episode: 3, state: 'downloading', progress: 0.5 },
      { season: 1, episode: 4, state: 'searching' },
      { season: 1, episode: 5, state: 'waiting_space' },
      { season: 1, episode: 6, state: 'not_in_window' },
      { season: 2, episode: 1, state: 'offloaded' },
    ],
  })

  it('names who the group waits on', () => {
    expect(renderToStaticMarkup(<PlanReasons plan={p} />)).toContain('Waiting for the group: Mia has to catch up')
  })

  it('shows the trail, the window, holders and usage', () => {
    const html = renderToStaticMarkup(<PlanFacts plan={p} />)
    expect(html).toContain('<dt>Trail</dt><dd>S1 E1</dd>')
    expect(html).toContain('3 episodes, S1 E3 to S1 E5')
    expect(html).toContain('2 outside the plan')
    expect(html).toContain('3.0 GB of 12.0 GB')
    expect(html).toContain('aria-valuenow="25"')
  })

  it('shows every episode state, with progress, the trail, the lead and who is next', () => {
    const html = renderToStaticMarkup(<EpisodeGrid plan={p} />)
    expect(html).toContain('S1 E1: kept for Mia, trail, next for Mia')
    expect(html).toContain('S1 E3: downloading 50%, lead, next for Sam')
    expect(html).toContain('binge-ep-waiting_space')
    expect(html).toContain('S1 E6: not in the window')
    expect(html).toContain('Season 2')
    expect(html).toContain('width:50%')
  })

  it('shows why a complete plan waits and why an ended one ended', () => {
    const complete = plan({ state: 'complete', episodes: [{ season: 1, episode: 6, state: 'kept', reason: 'sync' }] })
    expect(renderToStaticMarkup(<PlanReasons plan={complete} />)).toContain('Complete, waiting to offload: 1 watched episode stays')
    const ended = plan({ state: 'ended', endReason: 'offload_unavailable', episodes: undefined })
    expect(renderToStaticMarkup(<PlanReasons plan={ended} />)).toContain('without offloading')
  })

  it('names a show Curator does not have yet', () => {
    expect(planTitle({ title: '', tmdbId: 4242 })).toBe('Show not in the library yet (TMDB 4242)')
  })
})

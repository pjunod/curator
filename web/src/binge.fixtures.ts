// Plan views as the owner API returns them, for the binge screens' tests.
import type { BingeMember, BingePlan } from './api'

export const member = (patch: Partial<BingeMember> = {}): BingeMember => ({
  id: 1, planId: 7, userId: 'u-sam', name: 'Sam', fromSeason: 1, fromEpisode: 1, state: 'active', joinedBy: 'requester',
  lastActivity: '0001-01-01T00:00:00Z', next: { season: 1, episode: 3 }, pausesAt: null, ...patch,
})

export const plan = (patch: Partial<BingePlan> = {}): BingePlan => ({
  id: 7, mediaItemId: 12, tmdbId: 95396, title: 'Severance', state: 'active', waiting: '', requesterUserId: 'u-sam',
  requesterName: 'Sam', invitations: 1, invitationsUsed: 0, rootFolderId: 1, profileId: 1, lookahead: 3, keepAfter: 1,
  pauseDays: 21, skipDays: 7, budgetBytes: 12 * 1024 ** 3, approvedAt: '2026-12-01T00:00:00Z',
  dormantSince: '0001-01-01T00:00:00Z', dormantPrompt: false, acceptedAt: '2026-12-01T00:00:00Z', addedShow: true,
  endedAt: '0001-01-01T00:00:00Z', createdAt: '2026-12-01T00:00:00Z', updatedAt: '2026-12-01T00:00:00Z',
  members: [member(), member({ id: 2, userId: 'u-mia', name: 'Mia', joinedBy: 'invitation', next: { season: 1, episode: 1 } })],
  lead: { season: 1, episode: 3 }, trail: { season: 1, episode: 1 }, window: [], budgetEstimate: 12 * 1024 ** 3,
  usageBytes: 3 * 1024 ** 3, reacquire: [], episodes: [], holders: 0, openJoin: false, ...patch,
})

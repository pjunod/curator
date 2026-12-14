// What the owner's binge screens say about a plan (ADR 0033). Everything
// here is a pure reading of the owner's plan view, so the screens and their
// tests agree on one wording.
import { fmtBytes, type BingeEp, type BingeEpisode, type BingeMember, type BingePlan, type SeasonInfo } from './api'

export const GIB = 1024 ** 3

export function epLabel(e: BingeEp | null | undefined): string {
  return e ? `S${e.season} E${e.episode}` : '—'
}

export function sameEp(a: BingeEp | null | undefined, b: BingeEp | null | undefined): boolean {
  return !!a && !!b && a.season === b.season && a.episode === b.episode
}

/** Go writes an unset time as year 1; the screens treat that as absent. */
export function isSetTime(iso: string | null | undefined): iso is string {
  return !!iso && !iso.startsWith('0001-')
}

export function isOpenPlan(plan: Pick<BingePlan, 'state'>): boolean {
  return plan.state !== 'ended' && plan.state !== 'declined'
}

export type PlanFilter = 'open' | 'ended'

/** Open plans first (pending ones at the top), then ended, newest first. */
export function filterPlans(plans: BingePlan[], filter: PlanFilter): BingePlan[] {
  const wanted = plans.filter((plan) => isOpenPlan(plan) === (filter === 'open'))
  const rank = (plan: BingePlan) => (plan.state === 'pending_approval' ? 0 : 1)
  return [...wanted].sort((a, b) => rank(a) - rank(b) || b.createdAt.localeCompare(a.createdAt))
}

/** The show's one open plan, else its most recent plan, else none. */
export function planForShow(plans: BingePlan[], mediaItemId: number, tmdbId: number): BingePlan | undefined {
  const mine = plans.filter((plan) => (mediaItemId > 0 && plan.mediaItemId === mediaItemId) || (tmdbId > 0 && plan.tmdbId === tmdbId))
  return mine.find(isOpenPlan) ?? [...mine].sort((a, b) => b.createdAt.localeCompare(a.createdAt))[0]
}

export const STATE_LABELS: Record<string, string> = {
  pending_approval: 'Pending approval',
  active: 'Active',
  caught_up: 'Caught up',
  dormant: 'Dormant',
  complete: 'Complete',
  ended: 'Ended',
  declined: 'Declined',
}

export function stateLabel(state: string): string {
  return STATE_LABELS[state] ?? state
}

export function statePill(state: string): string {
  switch (state) {
    case 'pending_approval': return 'pill pill-warning'
    case 'active': case 'caught_up': return 'pill pill-ok'
    case 'complete': return 'pill pill-info'
    case 'declined': return 'pill pill-error'
    default: return 'pill pill-neutral'
  }
}

export function members(plan: Pick<BingePlan, 'members'>): BingeMember[] {
  return plan.members ?? []
}

/** Members the screens list: people who left or were declined are history. */
export function currentMembers(plan: Pick<BingePlan, 'members'>): BingeMember[] {
  return members(plan).filter((m) => m.state !== 'left' && m.state !== 'declined')
}

export function memberName(plan: Pick<BingePlan, 'members'>, userId: string): string {
  return members(plan).find((m) => m.userId === userId)?.name || 'Someone'
}

/** "Sam", "Sam and Mia", "Sam, Mia and Jo". */
export function listNames(names: string[]): string {
  if (names.length <= 1) return names.join('')
  return `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`
}

export function memberFrom(m: Pick<BingeMember, 'fromSeason' | 'fromEpisode'>): string {
  return `from ${epLabel({ season: m.fromSeason || 1, episode: m.fromEpisode || 1 })}`
}

export const MEMBER_STATE_LABELS: Record<string, string> = {
  active: 'Watching',
  paused: 'Paused',
  invited: 'Invited',
  pending: 'Asked to join',
  left: 'Left',
  declined: 'Join declined',
}

export function memberStateLabel(state: string): string {
  return MEMBER_STATE_LABELS[state] ?? state
}

/** Why the plan is not admitting more right now (contract §4.8 `waiting`). */
export function waitingText(plan: Pick<BingePlan, 'waiting' | 'waitingFor' | 'members'>): string {
  switch (plan.waiting) {
    case '': case undefined: return ''
    case 'approval': return 'Waiting for your approval.'
    case 'space': return 'Waiting for space: the plan is at its budget.'
    case 'group': {
      const who = (plan.waitingFor ?? []).map((id) => memberName(plan, id))
      return who.length > 0
        ? `Waiting for the group: ${listNames(who)} ${who.length === 1 ? 'has' : 'have'} to catch up before the lead moves on.`
        : 'Waiting for the group to catch up before the lead moves on.'
    }
    case 'invited': return 'Waiting for invited people to accept in Cinema. Nothing is acquired until someone does.'
    case 'floor': return "Waiting for space: the plan's storage is below its free-space floor."
    case 'pack_over_budget': return 'Waiting: only a season pack was found, and it does not fit the budget.'
    case 'library_blocked': return 'Waiting: the library refused the import at its destination; Curator searches again daily.'
    default: return `Waiting: ${plan.waiting}.`
  }
}

/**
 * A plan whose watch rules would let episodes go but which keeps them: no
 * fresh Cinema snapshot backs them (`sync`), or Cinema would drop the watch
 * history (`offload_unavailable`). A complete plan stays open until this
 * settles, so it says so.
 */
export function offloadWaiting(plan: Pick<BingePlan, 'state' | 'episodes'>): { reason: 'sync' | 'offload_unavailable'; count: number; text: string } | null {
  const kept = (plan.episodes ?? []).filter((e) => e.state === 'kept')
  const unavailable = kept.filter((e) => e.reason === 'offload_unavailable').length
  const sync = kept.filter((e) => e.reason === 'sync').length
  const complete = plan.state === 'complete' ? 'Complete, waiting to offload: ' : ''
  const eps = (n: number) => `${n} watched episode${n === 1 ? '' : 's'}`
  if (unavailable > 0) {
    return {
      reason: 'offload_unavailable', count: unavailable,
      text: `${complete}${eps(unavailable)} ${unavailable === 1 ? 'stays' : 'stay'} on disk because Cinema would drop their watch history on an offload.`,
    }
  }
  if (sync > 0) {
    return {
      reason: 'sync', count: sync,
      text: `${complete}${eps(sync)} ${sync === 1 ? 'stays' : 'stay'} on disk until a fresh watch-state snapshot from Cinema confirms them.`,
    }
  }
  return null
}

/** Why an ended or declined plan is over (endReason). */
export function endText(plan: Pick<BingePlan, 'state' | 'endReason' | 'declinedReason' | 'requesterName'>): string {
  if (plan.state === 'declined') return `Declined: ${plan.declinedReason || 'no reason given'}.`
  if (plan.state !== 'ended') return ''
  switch (plan.endReason) {
    case 'owner': return 'Ended by the owner.'
    case 'requester': return `Ended by ${plan.requesterName || 'the requester'}, who started it.`
    case 'admin': return 'Ended by a Cinema admin.'
    case 'no_members': return 'Ended: everyone left.'
    case 'dormant': return 'Ended after 90 days dormant, with no one watching.'
    case 'complete': return 'Ended: everyone watched the last episode and the offloads settled.'
    case 'offload_unavailable':
      return 'Ended when complete, without offloading: Cinema would drop the watch history. Its files stay as ordinary library files.'
    default: return plan.endReason ? `Ended (${plan.endReason}).` : 'Ended.'
  }
}

/** Usage against the budget, and the share used (0-1, capped). */
export function usage(plan: Pick<BingePlan, 'usageBytes' | 'budgetBytes'>): { text: string; fraction: number; over: boolean } {
  const used = Math.max(0, plan.usageBytes)
  if (plan.budgetBytes <= 0) return { text: used > 0 ? `${fmtBytes(used)} used` : 'Nothing on disk yet', fraction: 0, over: false }
  return {
    text: `${used > 0 ? fmtBytes(used) : '0 B'} of ${fmtBytes(plan.budgetBytes)}`,
    fraction: Math.min(1, used / plan.budgetBytes),
    over: used > plan.budgetBytes,
  }
}

const KEPT_REASONS: Record<string, string> = {
  keep_after: 'kept as the last watched episode',
  wait: 'kept for the hour after a mark-watched',
  skip_wait: 'kept until a skip counts',
  in_progress: 'kept for a rewatch in progress',
  held: 'held by someone else watching',
  sync: 'kept until Cinema confirms the watches',
  offload_unavailable: 'kept: Cinema would drop its watch history',
}

/** One episode's state in words, for its label and the legend. */
export function episodeText(e: BingeEpisode, plan: Pick<BingePlan, 'members'>): string {
  switch (e.state) {
    case 'ready': return 'ready'
    case 'kept':
      if (e.reason === 'waiting_for') {
        const who = (e.waiting_for ?? []).map((id) => memberName(plan, id))
        return who.length > 0 ? `kept for ${listNames(who)}` : 'kept for a member who has not watched it'
      }
      return KEPT_REASONS[e.reason ?? ''] ?? 'kept'
    case 'downloading': return `downloading ${Math.round((e.progress ?? 0) * 100)}%`
    case 'offloaded': return 'offloaded'
    case 'searching': return 'searching'
    case 'waiting_space': return 'waiting for space'
    case 'not_aired': return e.air_date ? `airs ${e.air_date}` : 'not aired'
    case 'not_in_window': return 'not in the window'
    default: return e.state
  }
}

export const EPISODE_LEGEND: { state: string; label: string }[] = [
  { state: 'ready', label: 'Ready' },
  { state: 'kept', label: 'Kept' },
  { state: 'downloading', label: 'Downloading' },
  { state: 'searching', label: 'Searching' },
  { state: 'waiting_space', label: 'Waiting for space' },
  { state: 'offloaded', label: 'Offloaded' },
  { state: 'not_in_window', label: 'Not in the window' },
  { state: 'not_aired', label: 'Not aired' },
]

/** Episodes grouped by season, in air order. */
export function bySeason(episodes: BingeEpisode[]): { season: number; episodes: BingeEpisode[] }[] {
  const out: { season: number; episodes: BingeEpisode[] }[] = []
  for (const e of episodes) {
    let group = out.find((g) => g.season === e.season)
    if (!group) {
      group = { season: e.season, episodes: [] }
      out.push(group)
    }
    group.episodes.push(e)
  }
  return out
}

/** Regular episodes a member can start from (specials never join a plan). */
export function startChoices(seasons: SeasonInfo[] | undefined): BingeEp[] {
  const out: BingeEp[] = []
  for (const s of [...(seasons ?? [])].sort((a, b) => a.number - b.number)) {
    if (s.number < 1) continue
    for (const e of [...s.episodes].sort((a, b) => a.episodeNumber - b.episodeNumber)) {
      out.push({ season: s.number, episode: e.episodeNumber })
    }
  }
  return out
}

export function epKey(e: BingeEp): string {
  return `${e.season}:${e.episode}`
}

export function parseEpKey(key: string): BingeEp {
  const [season, episode] = key.split(':').map(Number)
  return { season: season || 1, episode: episode || 1 }
}

/** Whole GiB, the unit budgets are read and typed in. */
export function toGiB(bytes: number): number {
  return Math.ceil(Math.max(0, bytes) / GIB)
}

export function validPauseDays(days: number): boolean {
  return Number.isInteger(days) && days >= 7 && days <= 90
}

export function validBudgetGiB(gib: number): boolean {
  return Number.isFinite(gib) && gib > 0 && gib <= 100_000
}

/** The estimate as the approval explains it (ADR 0033 §6). */
export function estimateText(d: { episodeBytes: number; lookahead: number; keepAfter: number; budgetEstimate: number }): string {
  const n = d.lookahead + d.keepAfter + 2
  return `Estimate ${fmtBytes(d.budgetEstimate)}: about ${fmtBytes(d.episodeBytes)} an episode × ${n} (${d.lookahead} ahead, ${d.keepAfter} kept behind, 2 spare).`
}

/** "S1 E3, S1 E4 and S2 E1". */
export function epList(eps: BingeEp[]): string {
  return listNames(eps.map(epLabel))
}

/** Why the approval of a plan can no longer be decided here, or "". */
export function approveBlocked(plan: Pick<BingePlan, 'state'>): string {
  if (plan.state === 'pending_approval') return ''
  if (plan.state === 'declined') return 'This plan has been declined since you opened it.'
  if (plan.state === 'ended') return 'This plan has ended since you opened it.'
  return 'This plan has been approved since you opened it.'
}

/** Only the fields the owner changed, so saving one never rewrites the other. */
export function editPatch(plan: Pick<BingePlan, 'budgetBytes' | 'pauseDays'>, budgetGiB: number, pauseDays: number): { budgetBytes?: number; pauseDays?: number } {
  const patch: { budgetBytes?: number; pauseDays?: number } = {}
  if (budgetGiB !== toGiB(plan.budgetBytes)) patch.budgetBytes = Math.round(budgetGiB * GIB)
  if (pauseDays !== plan.pauseDays) patch.pauseDays = pauseDays
  return patch
}

/** Plans that wait on the owner: pending approval, or joins to decide. */
export function waitingOnOwner(plans: BingePlan[]): BingePlan[] {
  return plans.filter((p) => p.state === 'pending_approval' ||
    (isOpenPlan(p) && currentMembers(p).some((m) => m.state === 'pending')))
}

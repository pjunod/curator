// The owner's binge screens (ADR 0033): approving a plan, starting one,
// and the series panel on a show's page. The all-binges list lives in
// pages/Binges.tsx and is built from these pieces.
import { useState, type ReactNode } from 'react'
import { useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { ActionDialog, ActionNotice, focusActionTrigger } from './ActionDialog'
import {
  approveBingePlan, bookTypeForSource, fmtBytes, createBingePlan, decideBingeMember, declineBingePlan, endBingePlan,
  getBingeDefaults, getBingePlan, getLibrary, getLibraryItem, getProfiles, getRootFolders, listBingePeople, listBingePlans,
  updateBingePlan,
  type BingeDefaults, type BingeMember, type BingePlan, type BingePolicy, type MediaItemDetail, type QualityProfile,
  type RootFolder, type SeasonInfo,
} from './api'
import {
  EPISODE_LEGEND, GIB, approveBlocked, bySeason, currentMembers, editPatch, endText, epKey, epLabel, epList,
  episodeText, estimateText, isOpenPlan,
  isSetTime, memberFrom, memberStateLabel, offloadWaiting, parseEpKey, planForShow, sameEp, startChoices,
  stateLabel, statePill, toGiB, usage, validBudgetGiB, validPauseDays, waitingText,
} from './bingeView'
import './Binge.css'

export const BINGE_PLANS_KEY = ['binge-plans'] as const
export const bingePlanKey = (id: number) => ['binge-plan', id] as const

/** A plan's show as the owner reads it, even before Curator has it. */
export function planTitle(plan: Pick<BingePlan, 'title' | 'tmdbId'>): string {
  return plan.title || `Show not in the library yet (TMDB ${plan.tmdbId})`
}

/** Every copy of the plans a screen reads is read again: after a change, and after a refused one. */
function refreshPlans(qc: QueryClient) {
  void qc.invalidateQueries({ queryKey: BINGE_PLANS_KEY })
  void qc.invalidateQueries({ queryKey: ['binge-plan'] })
  void qc.invalidateQueries({ queryKey: ['library'] })
}

/**
 * The freshest copy of a plan a dialog shows, read while it is open, so a
 * decision made inside it, or elsewhere meanwhile, shows at once.
 */
function useLivePlan(plan: BingePlan): BingePlan {
  const plans = useQuery({ queryKey: BINGE_PLANS_KEY, queryFn: listBingePlans, refetchInterval: 15_000 })
  return plans.data?.find((p) => p.id === plan.id) ?? plan
}

function storePlan(qc: QueryClient, plan: BingePlan) {
  qc.setQueryData<BingePlan[]>(BINGE_PLANS_KEY, (old) => old?.map((p) => (p.id === plan.id ? { ...p, ...plan } : p)))
}

function fmtDate(iso: string): string {
  return new Date(iso).toLocaleDateString(undefined, { month: 'short', day: 'numeric', year: 'numeric' })
}

export function PlanStateBadge({ plan }: { plan: Pick<BingePlan, 'state'> }) {
  return <span className={statePill(plan.state)}>{stateLabel(plan.state)}</span>
}

/** Why a plan is where it is: waiting, kept-but-due offloads, or its end. */
export function PlanReasons({ plan }: { plan: BingePlan }) {
  const lines: string[] = []
  if (isOpenPlan(plan)) {
    const waiting = waitingText(plan)
    if (waiting) lines.push(waiting)
    const off = offloadWaiting(plan)
    if (off) lines.push(off.text)
    if (plan.state === 'dormant' && plan.dormantPrompt) {
      lines.push('Dormant for 30 days: no member is watching. The plan ends on its own after 90 days dormant; end it now if no one is coming back.')
    }
  } else {
    lines.push(endText(plan))
  }
  if (lines.length === 0) return null
  return <ul className="binge-reasons">{lines.map((line) => <li key={line}>{line}</li>)}</ul>
}

function memberPill(state: string): string {
  switch (state) {
    case 'active': return 'pill pill-ok'
    case 'paused': return 'pill pill-warning'
    case 'pending': return 'pill pill-warning'
    case 'invited': return 'pill pill-outline'
    default: return 'pill pill-neutral'
  }
}

/** Each member with their start, state and position ("Sam · from S1 E1"). */
export function MemberList({ plan, onDecide, deciding = false }: {
  plan: BingePlan
  onDecide?: (member: BingeMember, approve: boolean) => void
  deciding?: boolean
}) {
  const list = currentMembers(plan)
  if (list.length === 0) return <p className="muted">No members.</p>
  return (
    <ul className="binge-members" aria-label={`${planTitle(plan)} members`}>
      {list.map((m) => (
        <li key={m.id} className={`binge-member binge-member-${m.state}`}>
          <span className="binge-member-who">
            <strong>{m.name || 'Unnamed Cinema user'}</strong> · {memberFrom(m)}
            {m.userId === plan.requesterUserId && <span className="muted"> · requester</span>}
          </span>
          <span className={memberPill(m.state)}>{memberStateLabel(m.state)}</span>
          {(m.state === 'active' || m.state === 'paused') && <span className="binge-member-next">Next {epLabel(m.next)}</span>}
          {m.state === 'invited' && <span className="muted small">Counts for nothing until they accept in Cinema.</span>}
          {m.state === 'paused' && <span className="muted small">Stopped holding episodes; playing again picks them back up.</span>}
          {m.state === 'active' && isSetTime(m.pausesAt) && <span className="muted small">Pauses {fmtDate(m.pausesAt)} if they stop watching.</span>}
          {m.state === 'pending' && onDecide && (
            <span className="row-actions">
              <button disabled={deciding} onClick={() => onDecide(m, true)} aria-label={`Approve ${m.name}'s join`}>Approve join</button>
              <button disabled={deciding} onClick={() => onDecide(m, false)} aria-label={`Decline ${m.name}'s join`}>Decline join</button>
            </span>
          )}
        </li>
      ))}
    </ul>
  )
}

export function UsageMeter({ plan }: { plan: Pick<BingePlan, 'usageBytes' | 'budgetBytes'> }) {
  const u = usage(plan)
  const percent = Math.round(u.fraction * 100)
  return (
    <div className={`binge-usage${u.over ? ' binge-usage-over' : ''}`}>
      <span>{u.text}</span>
      {plan.budgetBytes > 0 && (
        <div className="progress-track" role="progressbar" aria-label="Budget used" aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent}>
          <i style={{ width: `${percent}%` }} />
        </div>
      )}
    </div>
  )
}

/** Every regular episode's state, with the trail, the lead and who is next where. */
export function EpisodeGrid({ plan }: { plan: BingePlan }) {
  const episodes = plan.episodes ?? []
  if (episodes.length === 0) {
    return <p className="muted">{plan.mediaItemId > 0 ? 'No episode states yet.' : 'Episode states appear once the show is in the library; approving adds it.'}</p>
  }
  const watching = currentMembers(plan).filter((m) => m.state === 'active')
  return (
    <div className="binge-episodes">
      <ul className="binge-legend" aria-label="Episode states">
        {EPISODE_LEGEND.map((entry) => <li key={entry.state}><span className={`binge-swatch binge-ep-${entry.state}`} aria-hidden="true" />{entry.label}</li>)}
      </ul>
      {bySeason(episodes).map((group) => (
        <section key={group.season} className="binge-season" aria-label={`Season ${group.season}`}>
          <h3>Season {group.season}</h3>
          <ol className="binge-episode-list">
            {group.episodes.map((e) => {
              const text = episodeText(e, plan)
              const marks = [sameEp(e, plan.trail) && 'trail', sameEp(e, plan.lead) && 'lead'].filter(Boolean) as string[]
              const next = watching.filter((m) => sameEp(m.next, e)).map((m) => m.name)
              const percent = Math.round((e.progress ?? 0) * 100)
              return (
                <li key={e.episode} className={`binge-ep binge-ep-${e.state}`}>
                  <span className="sr-only">{`${epLabel(e)}: ${text}${marks.length ? `, ${marks.join(' and ')}` : ''}${next.length ? `, next for ${next.join(', ')}` : ''}`}</span>
                  <span className="binge-ep-num" aria-hidden="true">E{e.episode}</span>
                  <span className="binge-ep-state" aria-hidden="true">{text}</span>
                  {(marks.length > 0 || next.length > 0) && (
                    <span className="binge-ep-mark" aria-hidden="true">{[...marks, ...next.map((name) => `${name} next`)].join(' · ')}</span>
                  )}
                  {e.state === 'downloading' && <div className="progress-track" aria-hidden="true"><i style={{ width: `${percent}%` }} /></div>}
                </li>
              )
            })}
          </ol>
        </section>
      ))}
    </div>
  )
}

// ---- the policy an approval or a start freezes (ADR 0033 §11) ----

/** budgetGiB null takes the estimate shown. */
export interface PolicyDraft { rootFolderId: number; profileId: number; pauseDays: number; budgetGiB: number | null }

export const seriesRoots = (roots: RootFolder[] | undefined) => (roots ?? []).filter((r) => r.kind === 'series' || r.kind === 'mixed')
export const videoProfiles = (profiles: QualityProfile[] | undefined) => (profiles ?? []).filter((p) => bookTypeForSource(p.target.source) === undefined)

/** The values the draft resolves to: the owner's choice, else the defaults. */
export function resolvePolicy(draft: PolicyDraft, defaults: BingeDefaults | undefined, roots: RootFolder[] | undefined) {
  const rootFolderId = draft.rootFolderId || defaults?.rootFolderId || seriesRoots(roots)[0]?.id || 0
  const profileId = draft.profileId || defaults?.profileId || 0
  const budgetGiB = draft.budgetGiB ?? (defaults ? toGiB(defaults.budgetEstimate) : NaN)
  return { rootFolderId, profileId, pauseDays: draft.pauseDays, budgetGiB }
}

/** What the request sends: exactly what the owner saw, estimate included. */
export function policyBody(draft: PolicyDraft, defaults: BingeDefaults | undefined, roots: RootFolder[] | undefined): BingePolicy {
  const p = resolvePolicy(draft, defaults, roots)
  return { rootFolderId: p.rootFolderId, profileId: p.profileId, pauseDays: p.pauseDays, budgetBytes: Math.round(p.budgetGiB * GIB) }
}

export function policyProblem(draft: PolicyDraft, defaults: BingeDefaults | undefined, roots: RootFolder[] | undefined, profiles?: QualityProfile[]): string {
  const p = resolvePolicy(draft, defaults, roots)
  if (!defaults) return 'Waiting for the defaults and estimate.'
  // Until the lists are in, the selects cannot show what would be sent.
  if (!roots || !profiles) return 'Loading root folders and profiles.'
  if (!validPauseDays(p.pauseDays)) return 'Pause days must be a whole number from 7 to 90.'
  if (!validBudgetGiB(p.budgetGiB)) return 'The budget must be more than 0 GiB.'
  return ''
}

export function PolicyFields({ draft, onChange, roots, profiles, defaults, defaultsError, defaultsLoading }: {
  draft: PolicyDraft
  onChange: (draft: PolicyDraft) => void
  roots: RootFolder[] | undefined
  profiles: QualityProfile[] | undefined
  defaults: BingeDefaults | undefined
  defaultsError?: string
  defaultsLoading?: boolean
}) {
  const p = resolvePolicy(draft, defaults, roots)
  const rootList = seriesRoots(roots)
  const profileList = videoProfiles(profiles)
  // A resolved value the lists do not offer is still what would be sent, so
  // it is shown as itself rather than as whichever option happens to be first.
  const strayRoot = p.rootFolderId > 0 && !rootList.some((r) => r.id === p.rootFolderId)
  const strayProfile = p.profileId > 0 && !profileList.some((profile) => profile.id === p.profileId)
  return (
    <fieldset className="binge-policy">
      <legend>Settings this approval freezes</legend>
      <div className="form-grid">
        <label>
          Root folder
          <select value={p.rootFolderId} onChange={(e) => onChange({ ...draft, rootFolderId: Number(e.target.value) })}>
            {p.rootFolderId === 0 && <option value={0}>None: imports wait for a folder</option>}
            {strayRoot && <option value={p.rootFolderId}>{roots?.find((r) => r.id === p.rootFolderId)?.path ?? `Root folder ${p.rootFolderId}`}</option>}
            {rootList.map((r) => <option key={r.id} value={r.id}>{r.path}{r.id === defaults?.rootFolderId ? ' (the show\'s)' : ''}</option>)}
          </select>
        </label>
        <label>
          Quality profile
          <select value={p.profileId} onChange={(e) => onChange({ ...draft, profileId: Number(e.target.value), budgetGiB: null })}>
            {p.profileId === 0 && <option value={0}>Default</option>}
            {strayProfile && <option value={p.profileId}>{profiles?.find((profile) => profile.id === p.profileId)?.name ?? `Profile ${p.profileId}`}</option>}
            {profileList.map((profile) => <option key={profile.id} value={profile.id}>{profile.name}</option>)}
          </select>
        </label>
        <label>
          Pause after (days)
          <input type="number" min={7} max={90} step={1} value={Number.isNaN(draft.pauseDays) ? '' : draft.pauseDays}
            onChange={(e) => onChange({ ...draft, pauseDays: e.target.valueAsNumber })} />
          <small>A member who stops watching for this long, while an episode waits for them, stops holding episodes.</small>
        </label>
        <label>
          Budget (GiB)
          <input type="number" min={1} step={1} value={Number.isNaN(p.budgetGiB) ? '' : p.budgetGiB}
            onChange={(e) => onChange({ ...draft, budgetGiB: e.target.valueAsNumber })} />
          <small>
            {defaults ? estimateText(defaults) : defaultsError ? `No estimate: ${defaultsError}` : defaultsLoading ? 'Working out the estimate…' : ''}
          </small>
        </label>
      </div>
      {defaults && draft.budgetGiB !== null && (
        <button type="button" className="link-button" onClick={() => onChange({ ...draft, budgetGiB: null })}>Use the estimate ({toGiB(defaults.budgetEstimate)} GiB)</button>
      )}
      <p className="muted small">Lookahead {defaults?.lookahead ?? 3} episodes, {defaults?.keepAfter ?? 1} kept behind the trail. Changing the root or profile later needs a new plan; the budget and pause days can change any time.</p>
    </fieldset>
  )
}

function usePolicyInputs(tmdbId: number, initialPauseDays: number, planId = 0) {
  const roots = useQuery({ queryKey: ['rootfolders'], queryFn: getRootFolders })
  const profiles = useQuery({ queryKey: ['profiles'], queryFn: getProfiles })
  const [draft, setDraft] = useState<PolicyDraft>({ rootFolderId: 0, profileId: 0, pauseDays: initialPauseDays, budgetGiB: null })
  const defaults = useQuery({
    queryKey: ['binge-defaults', tmdbId, draft.profileId, planId],
    queryFn: () => getBingeDefaults(tmdbId, draft.profileId, planId),
    enabled: tmdbId > 0,
    retry: false,
  })
  const fields = (
    <PolicyFields draft={draft} onChange={setDraft} roots={roots.data} profiles={profiles.data} defaults={defaults.data}
      defaultsError={defaults.error?.message} defaultsLoading={defaults.isPending && tmdbId > 0} />
  )
  return {
    fields,
    body: () => policyBody(draft, defaults.data, roots.data),
    problem: policyProblem(draft, defaults.data, roots.data, profiles.data),
    reacquire: defaults.data?.reacquire ?? [],
  }
}

// ---- approval ----

/** Who asked and where each member starts, as the approval shows it. */
export function ApproveSummary({ plan, onDecide, deciding }: {
  plan: BingePlan
  onDecide?: (member: BingeMember, approve: boolean) => void
  deciding?: boolean
}) {
  return (
    <div className="binge-approve-summary">
      <p>
        <strong>{plan.requesterName || 'A Cinema user'}</strong> asked to binge <strong>{planTitle(plan)}</strong>
        {isSetTime(plan.createdAt) && <> on {fmtDate(plan.createdAt)}</>}.
        {plan.invitations > 0 && <> They may invite {plan.invitations} {plan.invitations === 1 ? 'person' : 'people'}; Cinema keeps who until they accept.</>}
      </p>
      {plan.mediaItemId === 0 && <p className="muted">Curator does not have this show. Approving adds it to the library, wanting only the episodes this plan admits.</p>}
      <MemberList plan={plan} onDecide={onDecide} deciding={deciding} />
    </div>
  )
}

export function ApproveDialog({ plan: initial, onClose, onDone }: {
  plan: BingePlan
  onClose: () => void
  onDone: (plan: BingePlan, message: string) => void
}) {
  const qc = useQueryClient()
  const plan = useLivePlan(initial)
  const decide = useMutation({
    mutationFn: ({ member, approve }: { member: BingeMember; approve: boolean }) => decideBingeMember(plan.id, member.id, approve),
    onSuccess: (updated) => { storePlan(qc, updated); refreshPlans(qc) },
    onError: () => refreshPlans(qc),
  })
  const policy = usePolicyInputs(plan.tmdbId, plan.pauseDays || 21, plan.id)
  const blocked = approveBlocked(plan)
  const [declining, setDeclining] = useState(false)
  const [reason, setReason] = useState('')
  const approve = useMutation({
    mutationFn: () => approveBingePlan(plan.id, policy.body()),
    onSuccess: (approved) => {
      refreshPlans(qc)
      onDone(approved, `Approved the binge of ${planTitle(approved)}. ${waitingText(approved) || 'Curator starts acquiring its window now.'}`)
    },
    onError: () => refreshPlans(qc),
  })
  const decline = useMutation({
    mutationFn: () => declineBingePlan(plan.id, reason.trim()),
    onSuccess: (declined) => {
      refreshPlans(qc)
      onDone(declined, `Declined the binge of ${planTitle(declined)}. Cinema shows your reason.`)
    },
    onError: () => refreshPlans(qc),
  })
  const error = approve.error ?? decline.error ?? decide.error
  const busy = approve.isPending || decline.isPending || decide.isPending
  return (
    <ActionDialog title={`Approve binge · ${planTitle(plan)}`} onClose={onClose} className="binge-dialog">
      {error && <ActionNotice warning>{error.message}</ActionNotice>}
      <ApproveSummary plan={plan} deciding={busy} onDecide={(member, approve) => decide.mutate({ member, approve })} />
      {policy.fields}
      {policy.reacquire.length > 0 && (
        <p className="banner warning">Approving re-acquires {epList(policy.reacquire)}: you offloaded {policy.reacquire.length === 1 ? 'it' : 'them'}, and {policy.reacquire.length === 1 ? 'it falls' : 'they fall'} in a member's window.</p>
      )}
      {blocked ? (
        <p className="banner" role="status">{blocked} Close this and look at the plan again.</p>
      ) : declining ? (
        <div className="binge-decline">
          <label>
            Reason Cinema shows {plan.requesterName || 'them'}
            <textarea value={reason} maxLength={500} rows={3} onChange={(e) => setReason(e.target.value)} autoFocus />
          </label>
          <div className="row-actions">
            <button disabled={busy} onClick={() => setDeclining(false)}>Back</button>
            <button className="btn-danger" disabled={busy || reason.trim() === ''} onClick={() => decline.mutate()}>
              {decline.isPending ? 'Declining…' : 'Decline plan'}
            </button>
          </div>
        </div>
      ) : (
        <div className="row-actions">
          <span className="muted small" role="status">{policy.problem}</span>
          <button disabled={busy} onClick={() => setDeclining(true)}>Decline…</button>
          <button className="btn-soft" disabled={busy || policy.problem !== ''} onClick={() => approve.mutate()}>
            {approve.isPending ? 'Approving…' : 'Approve'}
          </button>
        </div>
      )}
    </ActionDialog>
  )
}

/** Pending joins of an approved plan: each needs the owner (ADR 0033 §2). */
export function JoinsDialog({ plan: initial, onClose, onDone }: {
  plan: BingePlan
  onClose: () => void
  onDone: (plan: BingePlan, message: string) => void
}) {
  const qc = useQueryClient()
  const plan = useLivePlan(initial)
  const decide = useMutation({
    mutationFn: ({ member, approve }: { member: BingeMember; approve: boolean }) => decideBingeMember(plan.id, member.id, approve),
    onSuccess: (updated, { member, approve }) => {
      storePlan(qc, updated)
      refreshPlans(qc)
      // Stay open while other joins wait; close with the result once none do.
      if (!pendingJoins(updated)) {
        onDone(updated, approve ? `${member.name} joined the binge of ${planTitle(updated)}; their backfill is approved with them.` : `Declined ${member.name}'s join.`)
      }
    },
    onError: () => refreshPlans(qc),
  })
  return (
    <ActionDialog title={`Joins · ${planTitle(plan)}`} onClose={onClose} className="binge-dialog">
      {decide.error && <ActionNotice warning>{decide.error.message}</ActionNotice>}
      <p className="muted">A join that is not an accepted invitation needs your OK, because the newcomer's backfill can bring offloaded episodes back.</p>
      <p role="status" className="muted">{pendingJoins(plan) || decide.isPending ? '' : isOpenPlan(plan) ? 'No joins are waiting any more.' : 'The plan is over; there is nothing to decide.'}</p>
      <MemberList plan={plan} deciding={decide.isPending || !isOpenPlan(plan)} onDecide={(member, approve) => decide.mutate({ member, approve })} />
    </ActionDialog>
  )
}

export const pendingJoins = (plan: BingePlan) => plan.state !== 'pending_approval' && currentMembers(plan).some((m) => m.state === 'pending')

// ---- owner start (ADR 0033 §11; members are invited, §2) ----

export interface StartShow { tmdbId: number; title: string; seasons: SeasonInfo[] }

interface StartPick { userId: string; name: string; from: string }

function ShowPicker({ onPick, plans }: { onPick: (id: number) => void; plans: BingePlan[] }) {
  const library = useQuery({ queryKey: ['library', 'series'], queryFn: () => getLibrary('series') })
  const [query, setQuery] = useState('')
  const busy = new Set(plans.filter(isOpenPlan).map((p) => p.mediaItemId))
  const shows = (library.data ?? []).filter((s) => s.title.toLowerCase().includes(query.trim().toLowerCase()))
  if (library.isError) return <p role="alert" className="error-text">Could not load the library: {library.error.message}</p>
  return (
    <div className="binge-show-picker">
      <label>
        Show
        <input type="search" value={query} placeholder="Filter your series…" onChange={(e) => setQuery(e.target.value)} />
      </label>
      {library.isPending ? <p role="status">Loading your series…</p> : shows.length === 0 ? (
        <p className="muted">No series match. Add the show from Add media first, or start from its page.</p>
      ) : (
        <ul className="binge-show-list" aria-label="Series">
          {shows.slice(0, 50).map((s) => (
            <li key={s.id}>
              <button disabled={busy.has(s.id)} onClick={() => onPick(s.id)}>
                {s.title}{s.year ? ` (${s.year})` : ''}{busy.has(s.id) ? ' · has a plan' : ''}
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

export function StartForm({ show, onDone }: { show: StartShow; onDone: (plan: BingePlan, message: string) => void }) {
  const qc = useQueryClient()
  const people = useQuery({ queryKey: ['binge-people'], queryFn: listBingePeople })
  const policy = usePolicyInputs(show.tmdbId, 21)
  const choices = startChoices(show.seasons)
  const first = choices[0] ? epKey(choices[0]) : '1:1'
  const [picked, setPicked] = useState<StartPick[]>([])
  const toggle = (userId: string, name: string, on: boolean) =>
    setPicked((current) => on ? [...current, { userId, name, from: first }] : current.filter((p) => p.userId !== userId))
  const start = useMutation({
    mutationFn: () => createBingePlan({
      tmdbId: show.tmdbId,
      members: picked.map((p) => ({ userId: p.userId, from: parseEpKey(p.from) })),
      ...policy.body(),
    }),
    onError: () => refreshPlans(qc),
    onSuccess: (plan) => {
      refreshPlans(qc)
      onDone(plan, `Started a binge of ${planTitle(plan)}. ${picked.map((p) => p.name).join(', ')} ${picked.length === 1 ? 'is' : 'are'} invited; nothing is acquired until someone accepts in Cinema.`)
    },
  })
  const problem = picked.length === 0 ? 'Choose at least one person.' : policy.problem
  return (
    <div className="binge-start">
      {start.error && <ActionNotice warning>{start.error.message}</ActionNotice>}
      <fieldset className="binge-people">
        <legend>People to invite</legend>
        {people.isError ? <p role="alert" className="error-text">Could not load Cinema people: {people.error.message}</p>
          : people.isPending ? <p role="status">Loading Cinema people…</p>
            : (people.data ?? []).length === 0 ? (
              <p className="muted">Curator has not seen anyone watch in the connected Cinema yet. People appear here after their first watch from a Cinema that sends who watched.</p>
            ) : (
              <ul className="binge-people-list">
                {(people.data ?? []).map((person) => {
                  const pick = picked.find((p) => p.userId === person.userId)
                  const requester = picked[0]?.userId === person.userId
                  return (
                    <li key={person.userId}>
                      <label className="inline">
                        <input type="checkbox" checked={!!pick} onChange={(e) => toggle(person.userId, person.name, e.target.checked)} />
                        {person.name || 'Unnamed Cinema user'}
                        {requester && <span className="muted"> · requester</span>}
                        <span className="muted small"> · seen {fmtDate(person.lastSeen)}</span>
                      </label>
                      {pick && (
                        <label className="inline binge-from">
                          from
                          <select aria-label={`${person.name}'s first episode`} value={pick.from}
                            onChange={(e) => setPicked((current) => current.map((p) => p.userId === person.userId ? { ...p, from: e.target.value } : p))}>
                            {choices.length === 0 && <option value="1:1">S1 E1</option>}
                            {choices.map((c) => <option key={epKey(c)} value={epKey(c)}>{epLabel(c)}</option>)}
                          </select>
                        </label>
                      )}
                    </li>
                  )
                })}
              </ul>
            )}
        <p className="banner binge-invited-note">Each person you name is <strong>invited</strong>, not added: they count for nothing until they accept in Cinema, and until someone does the plan is dormant and acquires nothing. The first person you pick is the requester.</p>
      </fieldset>
      {policy.fields}
      <div className="row-actions">
        <span className="muted small" role="status">{problem}</span>
        <button className="btn-soft" disabled={start.isPending || problem !== ''} onClick={() => start.mutate()}>
          {start.isPending ? 'Starting…' : 'Start and invite'}
        </button>
      </div>
    </div>
  )
}

function StartForItem({ itemId, onDone }: { itemId: number; onDone: (plan: BingePlan, message: string) => void }) {
  const item = useQuery({ queryKey: ['library-item', String(itemId)], queryFn: () => getLibraryItem(itemId) })
  if (item.isError) return <p role="alert" className="error-text">Could not load the show: {item.error.message}</p>
  if (!item.data) return <p role="status">Loading the show…</p>
  if (!item.data.ids?.tmdb) return <p role="alert" className="error-text">{item.data.title} has no TMDB id, which a plan needs. Re-match it first.</p>
  return <StartForm show={{ tmdbId: item.data.ids.tmdb, title: item.data.title, seasons: item.data.seasons }} onDone={onDone} />
}

/** Start a binge: for a given show, or picking one of the library's series. */
export function StartDialog({ show, onClose, onDone }: {
  show?: StartShow
  onClose: () => void
  onDone: (plan: BingePlan, message: string) => void
}) {
  const plans = useQuery({ queryKey: BINGE_PLANS_KEY, queryFn: listBingePlans })
  const [itemId, setItemId] = useState<number | null>(null)
  let body: ReactNode
  if (show) body = <StartForm show={show} onDone={onDone} />
  else if (itemId !== null) body = <><button className="link-button" onClick={() => setItemId(null)}>Choose another show</button><StartForItem itemId={itemId} onDone={onDone} /></>
  else body = <ShowPicker plans={plans.data ?? []} onPick={setItemId} />
  return (
    <ActionDialog title={show ? `Start a binge · ${show.title}` : 'Start a binge'} onClose={onClose} className="binge-dialog">
      <p className="muted">A binge keeps the next few episodes ready for the people watching and offloads what all of them have seen, within a budget.</p>
      {body}
    </ActionDialog>
  )
}

// ---- the open plan's own changes ----

function EditDialog({ plan, onClose, onDone }: { plan: BingePlan; onClose: () => void; onDone: (plan: BingePlan, message: string) => void }) {
  const qc = useQueryClient()
  const [budget, setBudget] = useState(toGiB(plan.budgetBytes))
  const [pause, setPause] = useState(plan.pauseDays)
  const patch = editPatch(plan, budget, pause)
  const save = useMutation({
    mutationFn: () => updateBingePlan(plan.id, patch),
    onSuccess: (updated) => { refreshPlans(qc); onDone(updated, `Saved: budget ${fmtBytes(updated.budgetBytes)}, pause after ${updated.pauseDays} days.`) },
    onError: () => refreshPlans(qc),
  })
  const problem = !validBudgetGiB(budget) ? 'The budget must be more than 0 GiB.' : !validPauseDays(pause) ? 'Pause days must be a whole number from 7 to 90.'
    : Object.keys(patch).length === 0 ? 'Nothing changed.' : ''
  return (
    <ActionDialog title={`Budget and pause · ${planTitle(plan)}`} onClose={onClose}>
      {save.error && <ActionNotice warning>{save.error.message}</ActionNotice>}
      <div className="form-grid">
        <label>Budget (GiB)<input type="number" min={1} step={1} value={Number.isNaN(budget) ? '' : budget} onChange={(e) => setBudget(e.target.valueAsNumber)} />
          <small>Now {usage(plan).text}. Estimate {toGiB(plan.budgetEstimate)} GiB.</small></label>
        <label>Pause after (days)<input type="number" min={7} max={90} step={1} value={Number.isNaN(pause) ? '' : pause} onChange={(e) => setPause(e.target.valueAsNumber)} /></label>
      </div>
      <div className="row-actions">
        <span className="muted small" role="status">{problem}</span>
        <button disabled={save.isPending} onClick={onClose}>Cancel</button>
        <button className="btn-soft" disabled={save.isPending || problem !== ''} onClick={() => save.mutate()}>{save.isPending ? 'Saving…' : 'Save'}</button>
      </div>
    </ActionDialog>
  )
}

function EndDialog({ plan, onClose, onDone }: { plan: BingePlan; onClose: () => void; onDone: (plan: BingePlan, message: string) => void }) {
  const qc = useQueryClient()
  const end = useMutation({
    mutationFn: () => endBingePlan(plan.id),
    onSuccess: (ended) => { refreshPlans(qc); onDone(ended, `Ended the binge of ${planTitle(ended)}. Its episodes on disk stay as ordinary library files.`) },
    onError: () => refreshPlans(qc),
  })
  return (
    <ActionDialog title={`End the binge of ${planTitle(plan)}?`} onClose={onClose}>
      {end.error && <ActionNotice warning>{end.error.message}</ActionNotice>}
      <p>Grabs not yet imported are cancelled and offloads not yet started are stopped; one already deleting finishes. Episodes on disk stay as ordinary library files, and the show's own After watching rule applies to them again. Cinema shows the members that the plan ended.</p>
      <div className="row-actions">
        <button disabled={end.isPending} onClick={onClose}>Cancel</button>
        <button className="btn-danger" disabled={end.isPending} onClick={() => end.mutate()}>{end.isPending ? 'Ending…' : 'End plan'}</button>
      </div>
    </ActionDialog>
  )
}

type Dialog = 'approve' | 'joins' | 'edit' | 'end' | 'start' | null

/** A plan's actions, shared by the list and the series panel. */
export function usePlanActions() {
  const [dialog, setDialog] = useState<{ kind: Dialog; plan?: BingePlan }>({ kind: null })
  const [notice, setNotice] = useState<{ text: string; at: number } | null>(null)
  const open = (kind: Dialog, plan?: BingePlan) => setDialog({ kind, plan })
  const close = () => setDialog({ kind: null })
  const done = (_plan: BingePlan, text: string) => { setDialog({ kind: null }); setNotice({ text, at: Date.now() }) }
  const render = (startShow?: StartShow) => {
    const plan = dialog.plan
    switch (dialog.kind) {
      case 'approve': return plan && <ApproveDialog plan={plan} onClose={close} onDone={done} />
      case 'joins': return plan && <JoinsDialog plan={plan} onClose={close} onDone={done} />
      case 'edit': return plan && <EditDialog plan={plan} onClose={close} onDone={done} />
      case 'end': return plan && <EndDialog plan={plan} onClose={close} onDone={done} />
      case 'start': return <StartDialog show={startShow} onClose={close} onDone={done} />
      default: return null
    }
  }
  return { open, render, notice }
}

/** The facts line: lead, trail, window, holders. */
export function PlanFacts({ plan }: { plan: BingePlan }) {
  const window = plan.window ?? []
  return (
    <dl className="binge-facts">
      <div><dt>Lead</dt><dd>{epLabel(plan.lead)}</dd></div>
      <div><dt>Trail</dt><dd>{epLabel(plan.trail)}</dd></div>
      <div><dt>Window</dt><dd>{window.length === 0 ? '—' : `${window.length} episode${window.length === 1 ? '' : 's'}, ${epLabel(window[0])}${window.length > 1 ? ` to ${epLabel(window[window.length - 1])}` : ''}`}</dd></div>
      <div><dt>Holders</dt><dd>{plan.holders === 0 ? 'None' : `${plan.holders} outside the plan`}</dd></div>
      <div><dt>Budget</dt><dd><UsageMeter plan={plan} /></dd></div>
      <div><dt>Pause after</dt><dd>{plan.pauseDays} days</dd></div>
    </dl>
  )
}

// ---- the series panel on a show's page ----

export function BingeSeriesPanel({ item }: { item: Pick<MediaItemDetail, 'id' | 'title' | 'ids' | 'seasons'> }) {
  // The list finds the show's plan; an open plan is then read on its own,
  // with its episode states, which the list leaves out.
  const plans = useQuery({ queryKey: BINGE_PLANS_KEY, queryFn: listBingePlans, refetchInterval: 60_000 })
  const actions = usePlanActions()
  const tmdbId = item.ids?.tmdb ?? 0
  const found = plans.data ? planForShow(plans.data, item.id, tmdbId) : undefined
  const open = found !== undefined && isOpenPlan(found)
  const detail = useQuery({
    queryKey: bingePlanKey(found?.id ?? 0),
    queryFn: () => getBingePlan(found!.id),
    enabled: open,
    refetchInterval: 15_000,
  })
  const plan = open && detail.data ? detail.data : found
  const startShow: StartShow | undefined = tmdbId > 0 ? { tmdbId, title: item.title, seasons: item.seasons } : undefined
  const startButton = startShow && (
    <button onClickCapture={focusActionTrigger} onClick={() => actions.open('start')}>{plan ? 'Start a new binge…' : 'Start a binge…'}</button>
  )
  return (
    <section className="panel binge-panel" aria-labelledby="binge-panel-title">
      <h2 id="binge-panel-title">Binge plan {plan && <PlanStateBadge plan={plan} />}</h2>
      {actions.notice && <ActionNotice revision={actions.notice.at}>{actions.notice.text}</ActionNotice>}
      {plans.isError ? (
        <p role="alert" className="error-text">Could not load binge plans: {plans.error.message} <button onClick={() => void plans.refetch()}>Retry</button></p>
      ) : plans.isPending ? (
        <p role="status" className="muted">Loading binge plans…</p>
      ) : !plan ? (
        <>
          <p className="muted">No binge plan. A plan keeps the next few episodes ready for the people watching and offloads what all of them have seen.</p>
          {startButton}
        </>
      ) : !isOpenPlan(plan) ? (
        <>
          <PlanReasons plan={plan} />
          {isSetTime(plan.endedAt) && <p className="muted small">{plan.state === 'declined' ? 'Declined' : 'Ended'} {fmtDate(plan.endedAt)}.</p>}
          {startButton}
        </>
      ) : (
        <>
          <PlanReasons plan={plan} />
          {detail.isError && <p role="alert" className="error-text">Could not read the plan's episodes: {detail.error.message}</p>}
          <PlanFacts plan={plan} />
          {plan.reacquire.length > 0 && <p className="muted small">Approval re-acquires {epList(plan.reacquire)}, which you had offloaded.</p>}
          <h3>Members</h3>
          <MemberList plan={plan} />
          <h3>Episodes</h3>
          <EpisodeGrid plan={plan} />
          <div className="row-actions binge-panel-actions">
            {plan.state === 'pending_approval' && <button className="btn-soft" onClickCapture={focusActionTrigger} onClick={() => actions.open('approve', plan)}>Review and approve…</button>}
            {pendingJoins(plan) && <button className="btn-soft" onClickCapture={focusActionTrigger} onClick={() => actions.open('joins', plan)}>Review joins…</button>}
            {plan.state !== 'pending_approval' && <button onClickCapture={focusActionTrigger} onClick={() => actions.open('edit', plan)}>Budget and pause…</button>}
            {plan.state !== 'pending_approval' && <button className="btn-danger" onClickCapture={focusActionTrigger} onClick={() => actions.open('end', plan)}>End plan…</button>}
          </div>
        </>
      )}
      {actions.render(startShow)}
    </section>
  )
}

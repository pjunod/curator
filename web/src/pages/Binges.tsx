// Every binge plan (ADR 0033), open or ended, with what each waits for.
import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Link, useNavigate } from '@tanstack/react-router'
import { ActionNotice, focusActionTrigger } from '../ActionDialog'
import { listBingePlans, type BingePlan } from '../api'
import {
  BINGE_PLANS_KEY, PlanReasons, PlanStateBadge, UsageMeter, pendingJoins, planTitle, usePlanActions,
} from '../Binge'
import { currentMembers, filterPlans, isOpenPlan, isSetTime, memberFrom, waitingOnOwner, type PlanFilter } from '../bingeView'

export function PlanMembers({ plan }: { plan: BingePlan }) {
  const list = currentMembers(plan)
  if (list.length === 0) return <span className="muted">{plan.openJoin ? 'No one has joined yet' : 'No members'}</span>
  return (
    <ul className="binge-members" aria-label={`${planTitle(plan)} members`}>
      {list.map((m) => (
        <li key={m.id} className={`binge-member binge-member-${m.state}`}>
          <span className="binge-member-who"><strong>{m.name || 'Unnamed Cinema user'}</strong> · {memberFrom(m)}</span>
          {m.state === 'pending' && <span className="pill pill-warning">Asked to join</span>}
          {m.state === 'paused' && <span className="pill pill-warning">Paused</span>}
        </li>
      ))}
    </ul>
  )
}

export function PlanCard({ plan, onReview }: { plan: BingePlan; onReview?: (kind: 'approve' | 'joins') => void }) {
  const created = isSetTime(plan.createdAt) ? new Date(plan.createdAt).toLocaleDateString(undefined, { month: 'short', day: 'numeric', year: 'numeric' }) : ''
  return (
    <li className="panel binge-plan">
      <div className="binge-plan-head">
        <h2>{plan.mediaItemId > 0
          ? <Link to="/library/$id" params={{ id: String(plan.mediaItemId) }}>{planTitle(plan)}</Link>
          : planTitle(plan)}</h2>
        <PlanStateBadge plan={plan} />
        {created && <span className="muted small">Started {created}{plan.requesterName ? ` by ${plan.requesterName}` : ''}</span>}
      </div>
      <div className="binge-plan-row">
        <div>
          <PlanReasons plan={plan} />
          <PlanMembers plan={plan} />
        </div>
        <div>
          <UsageMeter plan={plan} />
          {onReview && plan.state === 'pending_approval' && (
            <div className="row-actions binge-panel-actions">
              <button className="btn-soft" onClickCapture={focusActionTrigger} onClick={() => onReview('approve')}>Review…</button>
            </div>
          )}
          {onReview && pendingJoins(plan) && (
            <div className="row-actions binge-panel-actions">
              <button className="btn-soft" onClickCapture={focusActionTrigger} onClick={() => onReview('joins')}>Review joins…</button>
            </div>
          )}
        </div>
      </div>
    </li>
  )
}

export function BingesPage() {
  const plans = useQuery({ queryKey: BINGE_PLANS_KEY, queryFn: listBingePlans, refetchInterval: 30_000 })
  const [filter, setFilter] = useState<PlanFilter>('open')
  const actions = usePlanActions()
  const navigate = useNavigate()
  const all = plans.data ?? []
  const openCount = all.filter(isOpenPlan).length
  const shown = filterPlans(all, filter)
  return (
    <>
      <header className="page-head">
        <h1>Binges</h1>
        <div className="head-actions">
          <button onClick={() => void navigate({ to: '/add', search: { kind: 'series', monitor: 'binge' } })}>Add a series to binge…</button>
        </div>
      </header>
      <p className="muted">
        A binge keeps the next few episodes of a show ready for the people watching it and offloads what all of them have
        seen, within a budget. Turn it on for a show you have from its page, or add a new series with Binge as its
        monitoring; anyone in Cinema can then join it. Plans Cinema users ask for wait here for your approval.
      </p>
      {actions.notice && <ActionNotice revision={actions.notice.at}>{actions.notice.text}</ActionNotice>}
      <div className="tabs binge-tabs" role="group" aria-label="Which plans">
        <button className={`tab${filter === 'open' ? ' active' : ''}`} aria-pressed={filter === 'open'} onClick={() => setFilter('open')}>
          Open ({openCount})
        </button>
        <button className={`tab${filter === 'ended' ? ' active' : ''}`} aria-pressed={filter === 'ended'} onClick={() => setFilter('ended')}>
          Ended ({all.length - openCount})
        </button>
      </div>
      {plans.isError ? (
        <div className="banner warning" role="alert">
          Could not load binge plans: {plans.error.message}{' '}
          <button onClick={() => void plans.refetch()}>Retry</button>
        </div>
      ) : plans.isPending ? (
        <div className="banner" role="status">Loading binge plans…</div>
      ) : shown.length === 0 ? (
        <p className="empty-state muted">
          {filter === 'open'
            ? 'No open binge plans. Start one here or from a show\'s page; Cinema users can also ask for one.'
            : 'No ended or declined plans yet.'}
        </p>
      ) : (
        <ul className="binge-plan-list" aria-label={filter === 'open' ? 'Open binge plans' : 'Ended binge plans'}>
          {shown.map((plan) => <PlanCard key={plan.id} plan={plan} onReview={(kind) => actions.open(kind, plan)} />)}
        </ul>
      )}
      {actions.render()}
    </>
  )
}

/** How many binge plans wait on the owner, for the Requests badge. */
export function BingeRequestsBadge() {
  const plans = useQuery({ queryKey: BINGE_PLANS_KEY, queryFn: listBingePlans, refetchInterval: 60_000, retry: false })
  const count = waitingOnOwner(plans.data ?? []).length
  if (count === 0) return null
  return <span className="nav-count" aria-label={`${count} binge ${count === 1 ? 'plan waits' : 'plans wait'} for you`}>{count}</span>
}

/**
 * Binge plans and joins waiting on the owner, in the Requests view beside
 * household requests (ADR 0033 §11: the owner approves a plan once, in the
 * requests view).
 */
export function BingeRequests() {
  const plans = useQuery({ queryKey: BINGE_PLANS_KEY, queryFn: listBingePlans, refetchInterval: 30_000 })
  const actions = usePlanActions()
  const waiting = waitingOnOwner(plans.data ?? [])
  return (
    <section className="binge-requests" aria-labelledby="binge-requests-title">
      <h2 id="binge-requests-title">Binge plans waiting for you</h2>
      {actions.notice && <ActionNotice revision={actions.notice.at}>{actions.notice.text}</ActionNotice>}
      {plans.isError ? (
        <p role="alert">Binge plans could not be loaded. <button onClick={() => void plans.refetch()}>Try again</button></p>
      ) : plans.isPending ? (
        <p role="status">Loading binge plans…</p>
      ) : waiting.length === 0 ? (
        <p className="muted">No binge plan or join is waiting. <Link to="/binges">All binges</Link></p>
      ) : (
        <ul className="binge-plan-list" aria-label="Binge plans waiting for you">
          {waiting.map((plan) => <PlanCard key={plan.id} plan={plan} onReview={(kind) => actions.open(kind, plan)} />)}
        </ul>
      )}
      {actions.render()}
    </section>
  )
}

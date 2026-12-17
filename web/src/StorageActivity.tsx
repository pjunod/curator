// Activity · Storage, Activity · Disks and a title's Storage activity
// (ADR 0032). Every action answers on screen: a failed Dismiss or Cancel
// shows its reason in the row's notice.
import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { ActionNotice } from './ActionDialog'
import { type OffloadRequest } from './api'
import { StorageIcon, type StorageIconName } from './StorageIcons'
import {
  cancelStorageOperation, claimText, dismissedText, dismissFinishedStorage, dismissStorageOperation, finishedOperations, getItemStorageActivity, getStorageActivity, getSystemIO,
  operationIsWarning, operationStateText, operationStore, operationTime, progressLabel, progressPercent, STATE_LABEL,
  storeCapacityLabel, storeStateLabel, storeUsedPercent, titleOperationDetail,
  type IOClaim, type IODevice, type IOPeer, type StorageOperation, type StorageStoreRow,
  sizeText,
} from './storageIO'
import './StorageActivity.css'

const OP_ICON: Record<StorageOperation['kind'], StorageIconName> = {
  offload: 'archive', after_watching: 'eye-off', import: 'download', move: 'arrows-right-left', cleanup: 'trash',
}

function Track({ percent, warning }: { percent: number; warning?: boolean }) {
  return <div className={`storage-track${warning ? ' warning' : ''}`} role="progressbar" aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent}>
    <div style={{ width: `${percent}%` }} />
  </div>
}

export const storageActivityKey = (root: number, search: string) => ['storage-activity', root, search]

type Notice = { text: string; warning: boolean; at: number }

function useOperationActions(onDone: () => void) {
  const [notice, setNotice] = useState<Notice | null>(null)
  const act = useMutation({
    mutationFn: ({ op, kind }: { op: StorageOperation; kind: 'dismiss' | 'cancel' }) =>
      kind === 'dismiss' ? dismissStorageOperation(op.id) : cancelStorageOperation(op.id),
    onSuccess: (_, { op, kind }) => {
      setNotice({ text: kind === 'dismiss' ? `${op.title} dismissed.` : `Stopping ${op.title}.`, warning: false, at: Date.now() })
      onDone()
    },
    onError: (e, { op, kind }) => setNotice({ text: `Could not ${kind} ${op.title}: ${(e as Error).message}`, warning: true, at: Date.now() }),
  })
  return { act, notice, setNotice }
}

function StoreRow({ s }: { s: StorageStoreRow }) {
  const used = storeUsedPercent(s)
  const state = storeStateLabel(s)
  return <div className="storage-row storage-store-row">
    <StorageIcon name={s.deviceKind === 'raid' ? 'server' : 'database'} />
    <div className="storage-store-name" title={s.path}>
      <div className="storage-strong storage-ellipsis">{s.name}</div>
      <div className="storage-path storage-ellipsis">{s.path}</div>
    </div>
    {used === null ? <span /> : <Track percent={used} warning={s.state === 'saturated' || s.belowFloor} />}
    <span className="storage-store-capacity muted small">{storeCapacityLabel(s)}</span>
    <span className={`storage-store-state small${state.warning ? ' storage-warning' : ' muted'}`}>{state.text}</span>
  </div>
}

function OperationRow({ op, busy, onAct }: { op: StorageOperation; busy: boolean; onAct: (kind: 'dismiss' | 'cancel') => void }) {
  const percent = progressPercent(op)
  const progress = progressLabel(op)
  const warning = operationIsWarning(op)
  const stateText = operationStateText(op)
  const line = [op.action, op.scope].filter(Boolean).join(' · ')
  return <div className="storage-row storage-op-row" data-storage-op={op.id}>
    <StorageIcon name={OP_ICON[op.kind]} />
    <div className="storage-ellipsis">
      <div className="storage-ellipsis">
        {op.itemId ? <Link to="/library/$id" params={{ id: String(op.itemId) }}>{op.title}</Link> : op.title}
      </div>
      <div className={`storage-ellipsis small${warning ? ' storage-warning' : ' muted'}`}>
        {line}{stateText && <> · <span className={op.state === 'complete' ? 'storage-ok' : undefined}>{stateText}</span></>}
      </div>
    </div>
    <span className="muted small storage-ellipsis">{operationStore(op)}</span>
    {percent !== null
      ? <div><Track percent={percent} warning={warning} />{progress && <div className="muted small storage-under">{progress}</div>}</div>
      : op.summary ? <span className="muted small">{op.summary}</span>
        : op.state === 'queued' ? <Track percent={0} /> : <span />}
    <span className="muted small">{operationTime(op)}</span>
    {op.canCancel ? <button disabled={busy} onClick={() => onAct('cancel')}>Cancel</button>
      : op.canDismiss ? <button disabled={busy} onClick={() => onAct('dismiss')}>Dismiss</button> : <span />}
  </div>
}

/** Activity · Storage. */
export function StorageView({ root, search }: { root: number; search: string }) {
  const qc = useQueryClient()
  const query = useQuery({ queryKey: storageActivityKey(root, search), queryFn: () => getStorageActivity(root, search), refetchInterval: 4000, retry: false })
  const refresh = () => void qc.invalidateQueries({ queryKey: ['storage-activity'] })
  const { act, notice, setNotice } = useOperationActions(refresh)
  const dismissAll = useMutation({
    mutationFn: () => dismissFinishedStorage(root, search),
    // Stay pending until the list is fresh, so the count never goes stale.
    onSuccess: async ({ dismissed }) => {
      setNotice({ text: dismissedText(dismissed), warning: false, at: Date.now() })
      await qc.invalidateQueries({ queryKey: ['storage-activity'] })
    },
    onError: e => setNotice({ text: `Could not dismiss finished operations: ${(e as Error).message}`, warning: true, at: Date.now() }),
  })
  const data = query.data
  const finished = data ? finishedOperations(data.operations).length : 0
  return <div className="storage-view">
    {notice && <ActionNotice warning={notice.warning} revision={notice.at}>{notice.text}</ActionNotice>}
    {query.isLoading && <p role="status">Loading storage…</p>}
    {query.isError && <div className="banner warning" role="alert">{query.error.message} <button onClick={() => void query.refetch()}>Refresh</button></div>}
    {data && data.stores.length > 0 && <div className="storage-card" aria-label="Library stores">
      {data.stores.map(s => <StoreRow key={s.rootId} s={s} />)}
    </div>}
    {data && data.operations.length === 0 && <section className="activity-empty">
      <h2>{search || root ? 'No storage activity matches' : 'No storage activity'}</h2>
      <p className="muted">Offloads, imports writing to a store, moves and watch cleanups show here.</p>
    </section>}
    {data && (data.operations.length > 0 || dismissAll.isSuccess) && <div className="storage-ops-actions">
      {/* aria-disabled, not disabled: a disabled button drops keyboard focus. */}
      <button aria-disabled={finished === 0 || act.isPending || dismissAll.isPending}
        onClick={() => { if (finished > 0 && !act.isPending && !dismissAll.isPending) dismissAll.mutate() }}>
        {dismissAll.isPending ? 'Dismissing…' : finished ? `Dismiss finished (${finished})` : 'Dismiss finished'}
      </button>
    </div>}
    {data && data.operations.length > 0 && <div className="storage-card" aria-label="Storage operations">
      {data.operations.map(op => <OperationRow key={op.id} op={op} busy={act.isPending || dismissAll.isPending} onAct={kind => act.mutate({ op, kind })} />)}
    </div>}
  </div>
}

/** A title page's Storage activity. Renders nothing when there is none. */
export function TitleStorageActivity({ itemId, onReacquire, reacquiring }: {
  itemId: number
  onReacquire: (request: OffloadRequest, label: string) => void
  reacquiring: boolean
}) {
  const qc = useQueryClient()
  const query = useQuery({ queryKey: ['item-storage-activity', itemId], queryFn: () => getItemStorageActivity(itemId), refetchInterval: 5000, retry: false })
  const { act, notice } = useOperationActions(() => {
    void qc.invalidateQueries({ queryKey: ['item-storage-activity', itemId] })
    void qc.invalidateQueries({ queryKey: ['storage-activity'] })
  })
  const ops = query.data?.operations ?? []
  if (ops.length === 0 && !notice) return null
  return <section className="panel item-storage-activity" aria-labelledby="item-storage-activity-title">
    <h2 id="item-storage-activity-title">Storage activity</h2>
    {notice && <ActionNotice warning={notice.warning} revision={notice.at}>{notice.text}</ActionNotice>}
    {ops.length > 0 && <div className="storage-card">
      {ops.map(op => {
        const warning = operationIsWarning(op)
        const stateText = op.stateLabel
        return <div className="storage-row storage-title-row" key={op.id} data-storage-op={op.id}>
          <StorageIcon name={OP_ICON[op.kind]} />
          <div className="storage-ellipsis">
            <div className={`storage-ellipsis${warning ? ' storage-warning' : ''}`}>
              {[op.action, op.scope].filter(Boolean).join(' · ')}{stateText && <> · <span className={op.state === 'complete' ? 'storage-ok' : undefined}>{stateText}</span></>}
            </div>
            <div className="muted small storage-ellipsis">{titleOperationDetail(op)}</div>
          </div>
          {op.reacquire ? <button className="storage-link" disabled={reacquiring}
            onClick={() => onReacquire(op.reacquire as OffloadRequest, op.scope && op.scope !== 'Whole show' ? op.scope : op.title)}>Re-acquire</button> : <span />}
          {op.canCancel ? <button disabled={act.isPending} onClick={() => act.mutate({ op, kind: 'cancel' })}>Cancel</button>
            : op.canDismiss ? <button disabled={act.isPending} onClick={() => act.mutate({ op, kind: 'dismiss' })}>Dismiss</button> : <span />}
        </div>
      })}
    </div>}
  </section>
}

function DeviceClaims({ claims }: { claims: IOClaim[] }) {
  if (claims.length === 0) return <span className="muted small">Nothing using it</span>
  return <ul className="storage-claims">{claims.map((c, i) => <li key={`${c.app}-${c.kind}-${i}`} className="small">
    <StorageIcon name={c.class === 'playback' ? 'device-tv' : c.class === 'import' ? 'download' : c.class === 'offload' ? 'archive' : 'database'} size={14} />
    {claimText(c)}
  </li>)}</ul>
}

function DeviceRow({ d, claims }: { d: IODevice; claims: IOClaim[] }) {
  const used = d.total_bytes && d.free_bytes !== undefined ? Math.round(((d.total_bytes - d.free_bytes) / d.total_bytes) * 100) : null
  const warning = d.state === 'saturated' || d.state === 'strained'
  return <div className="storage-row storage-device-row" data-device={d.device_id}>
    <StorageIcon name={d.kind === 'raid' ? 'server' : 'database'} />
    <div className="storage-ellipsis">
      <div className="storage-strong storage-ellipsis">{d.label}</div>
      <div className="muted small storage-ellipsis">{d.stores.map(s => s.name).join(', ')}{d.device_id !== d.label ? ` · ${d.device_id}` : ''}</div>
    </div>
    {used === null ? <span /> : <div><Track percent={used} warning={warning} /><div className="muted small storage-under">{sizeText(d.free_bytes!)} free</div></div>}
    <span className={`small${warning ? ' storage-warning' : ' muted'}`}>
      {STATE_LABEL[d.state]}{d.latency_ms ? ` · ${Math.round(d.latency_ms)} ms` : ''}
    </span>
    <DeviceClaims claims={claims} />
  </div>
}

function PeerLine({ p }: { p: IOPeer }) {
  return <p className={`small${p.state === 'unknown' ? ' muted' : ''}`}>
    {p.name}: {p.state === 'ok' ? `reporting · ${p.claims.length === 0 ? 'nothing in use' : `${p.claims.length} in use`}` : `unknown${p.error ? ` · ${p.error}` : ''} · never holds anything back`}
  </p>
}

/** Activity · Disks: each device, its state and who is using it, Curator and peers. */
export function DisksView() {
  const query = useQuery({ queryKey: ['system-io'], queryFn: getSystemIO, refetchInterval: 5000, retry: false })
  const data = query.data
  const claimsOn = (device: string): IOClaim[] => [
    ...(data?.claims.filter(c => c.device_id === device) ?? []),
    ...(data?.peers.flatMap(p => p.state === 'ok' ? p.claims.filter(c => c.curator_device_id === device) : []) ?? []),
  ]
  return <div className="storage-view">
    {query.isLoading && <p role="status">Loading disks…</p>}
    {query.isError && <div className="banner warning" role="alert">{query.error.message} <button onClick={() => void query.refetch()}>Refresh</button></div>}
    {data && data.devices.length === 0 && <section className="activity-empty"><h2>No library stores</h2></section>}
    {data && data.devices.length > 0 && <div className="storage-card" aria-label="Disks">
      {data.devices.map(d => <DeviceRow key={d.device_id} d={d} claims={claimsOn(d.device_id)} />)}
    </div>}
    {data && <div className="storage-peers">
      {data.peers.length === 0
        ? <p className="muted small">No Cinema is connected, so only Curator's own work shows here.</p>
        : data.peers.map(p => <PeerLine key={p.name} p={p} />)}
      <p className="muted small">Advisory: offloads and watch cleanups wait while a disk is importing or playing. Nothing else is held back.</p>
    </div>}
  </div>
}

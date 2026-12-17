// Storage activity, the shared disk I/O view, store settings and per-show
// after-watching rules (ADR 0032). Types mirror the Go JSON; helpers here are
// pure so the wording the views show is pinned by tests.
import { ApiError, fmtBytes } from './api'

export type StorageState = 'ok' | 'strained' | 'saturated' | 'unknown'
export type StorageOpKind = 'offload' | 'after_watching' | 'import' | 'move' | 'cleanup'
export type StorageOpState = 'running' | 'waiting' | 'queued' | 'complete' | 'failed' | 'cancelled' | 'needs_review'

export interface StorageStoreRow {
  rootId: number
  name: string
  path: string
  deviceId: string
  deviceKind: string
  freeBytes?: number
  totalBytes?: number
  floorBytes: number
  belowFloor: boolean
  state: StorageState
  latencyMs?: number
  readBps?: number
  writeBps?: number
  error?: string
}

export interface StorageOperation {
  id: string
  kind: StorageOpKind
  itemId?: number
  title: string
  action: string
  scope?: string
  state: StorageOpState
  stateLabel: string
  store?: string
  storeTo?: string
  done?: number
  total?: number
  unit?: 'bytes' | 'files'
  summary?: string
  startedAt: number
  updatedAt: number
  finishedAt?: number
  canDismiss: boolean
  canCancel: boolean
  reacquire?: { scope: 'item' | 'season' | 'episode'; season?: number; episodeId?: number }
}

export interface StorageActivity {
  stores: StorageStoreRow[]
  operations: StorageOperation[]
}

export interface StoreInfo {
  rootId: number
  path: string
  name: string
  deviceId: string
  deviceDeclared: boolean
  deviceKind: string
  freeBytes?: number
  totalBytes?: number
  floorBytes: number
  floorAuto: boolean
  importConcurrency: number
  concurrencyAuto: boolean
  checkedAt: string
  error?: string
}

export interface StoreSettingsPatch {
  deviceId: string
  deviceKind: string
  freeFloorBytes: number | null
  importConcurrency: number | null
}

// /system/io is the cross-app contract, so it is snake_case.
export type IOClass = 'playback' | 'import' | 'offload' | 'scan'
export interface IOClaim {
  app: string
  device_id: string
  class: IOClass
  kind: string
  title?: string
  bytes_est: number
  started: string
  ttl: number
  curator_device_id?: string
}
export interface IOStore {
  name: string
  path: string
  state: StorageState
  latency_ms?: number
  free_bytes?: number
  total_bytes?: number
}
export interface IODevice {
  device_id: string
  label: string
  kind?: string
  state: StorageState
  latency_ms?: number
  read_bps?: number
  write_bps?: number
  free_bytes?: number
  total_bytes?: number
  stores: IOStore[]
}
export interface IOPeer {
  name: string
  state: 'ok' | 'unknown'
  fetched_at?: string
  error?: string
  devices: IODevice[]
  claims: IOClaim[]
}
export interface IOView {
  app: string
  generated_at: string
  devices: IODevice[]
  claims: IOClaim[]
  peers: IOPeer[]
}

export type AfterWatchingMode = 'episodes' | 'seasons'
export type AfterWatchingWatchers = 'anyone' | 'everyone' | 'chosen'
export interface AfterWatchingRule {
  itemId: number
  mode: AfterWatchingMode
  keep: number
  watchers: AfterWatchingWatchers
  chosenUsers: string[]
  waitDays: number
  acknowledgedAt: number
}
export interface AfterWatchingDraft {
  mode: AfterWatchingMode
  keep: number
  watchers: AfterWatchingWatchers
  chosenUsers: string[]
  waitDays: number
}
export interface AfterWatchingTarget {
  scope: 'episode' | 'season'
  season?: number
  episodeId?: number
  label: string
  episodes: string[]
  bytes: number
}
export interface AfterWatchingPlan {
  targets: AfterWatchingTarget[]
  episodes: number
  seasons?: number[]
  bytes: number
  range: string
  watchers: string[]
  waitingOn: string[]
  knownUsers: string[]
  summary: string
}
export interface AfterWatchingView {
  rule: AfterWatchingRule | null
  plan: AfterWatchingPlan | null
  knownUsers: string[]
}

/** fmtBytes without a trailing ".0": "18 TB", "6 MB", "2.2 TB". */
export const sizeText = (n: number) => fmtBytes(n).replace(/\.0 /, ' ')

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(`/api/v1${path}`, {
    method,
    headers: body !== undefined ? { 'Content-Type': 'application/json' } : undefined,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  })
  if (!res.ok) {
    let message = `${method} ${path}: ${res.status}`
    let code: string | undefined
    try {
      const parsed = await res.json() as { message?: string; code?: string }
      message = parsed.message || message
      code = parsed.code
    } catch { /* keep the status line */ }
    throw new ApiError(message, res.status, code)
  }
  const text = await res.text()
  return (text ? JSON.parse(text) : undefined) as T
}

/** root is a store's root folder id; 0 is every store. */
export function getStorageActivity(root = 0, search = '') {
  const q = new URLSearchParams()
  if (root) q.set('root', String(root))
  if (search) q.set('search', search)
  const qs = q.toString()
  return call<StorageActivity>('GET', `/activity/storage${qs ? `?${qs}` : ''}`)
}
export const getItemStorageActivity = (id: number) => call<StorageActivity>('GET', `/library/${id}/storage-activity`)
export const dismissStorageOperation = (id: string) => call<void>('POST', `/activity/storage/${encodeURIComponent(id)}/dismiss`)
/** Dismisses every finished row the Storage view lists for this filter. */
export function dismissFinishedStorage(root = 0, search = '') {
  const q = new URLSearchParams()
  if (root) q.set('root', String(root))
  if (search) q.set('search', search)
  const qs = q.toString()
  return call<{ dismissed: number }>('POST', `/activity/storage/dismiss${qs ? `?${qs}` : ''}`)
}
/** The rows Dismiss finished hides: dismissable, no longer live and not
 * waiting on a review (the server's finished()). */
export const finishedOperations = (ops: StorageOperation[]) =>
  ops.filter(op => op.canDismiss && !['running', 'waiting', 'queued', 'needs_review'].includes(op.state))
export const dismissedText = (n: number) =>
  n === 0 ? 'Nothing finished to dismiss.' : `${n} finished ${n === 1 ? 'operation' : 'operations'} dismissed.`
export const cancelStorageOperation = (id: string) => call<void>('POST', `/activity/storage/${encodeURIComponent(id)}/cancel`)
export const getSystemIO = () => call<IOView>('GET', '/system/io?include=peers')
export const getStoreMap = () => call<{ stores: StoreInfo[] }>('GET', '/system/stores')
export const updateStoreSettings = (rootId: number, patch: StoreSettingsPatch) =>
  call<StoreInfo>('PATCH', `/rootfolders/${rootId}/storage`, patch)
export const getAfterWatching = (id: number) => call<AfterWatchingView>('GET', `/library/${id}/after-watching`)
export const previewAfterWatching = (id: number, draft: AfterWatchingDraft) =>
  call<AfterWatchingPlan>('POST', `/library/${id}/after-watching/preview`, draft)
export const saveAfterWatching = (id: number, draft: AfterWatchingDraft) =>
  call<AfterWatchingView>('PUT', `/library/${id}/after-watching`, { ...draft, acknowledged: true })
export const deleteAfterWatching = (id: number) => call<void>('DELETE', `/library/${id}/after-watching`)

/** Share of the store in use, 0–100, or null when capacity is unknown. */
export function storeUsedPercent(s: { freeBytes?: number; totalBytes?: number }): number | null {
  if (!s.totalBytes || s.freeBytes === undefined) return null
  return Math.max(0, Math.min(100, Math.round(((s.totalBytes - s.freeBytes) / s.totalBytes) * 100)))
}

const KIND_LABEL: Record<string, string> = { usb: 'USB disk', disk: 'Disk', raid: 'RAID pool', ssd: 'SSD' }
export const deviceKindLabel = (kind: string) => KIND_LABEL[kind] ?? 'Not set'

/** "215 GB free of 18 TB"; a RAID pool says its kind instead of its size. */
export function storeCapacityLabel(s: StorageStoreRow): string {
  if (s.error) return 'Not reachable'
  if (s.freeBytes === undefined) return 'Free space unknown'
  if (s.deviceKind === 'raid' || !s.totalBytes) return `${sizeText(s.freeBytes)} free${s.deviceKind === 'raid' ? ' · RAID' : ''}`
  return `${sizeText(s.freeBytes)} free of ${sizeText(s.totalBytes)}`
}

/** The store's state column, and whether it is a warning. */
export function storeStateLabel(s: StorageStoreRow): { text: string; warning: boolean } {
  const writes = s.writeBps && s.writeBps >= 1024 * 1024 ? `writes ${sizeText(s.writeBps)}/s` : ''
  if (s.state === 'saturated') return { text: ['Saturated', writes].filter(Boolean).join(' · '), warning: true }
  if (s.state === 'strained') return { text: ['Strained', writes].filter(Boolean).join(' · '), warning: true }
  if (s.belowFloor) return { text: `Below ${sizeText(s.floorBytes)} floor`, warning: true }
  if (s.state === 'ok') return { text: writes ? `Writes ${sizeText(s.writeBps!)}/s` : 'Idle', warning: false }
  return { text: 'Not measured', warning: false }
}

/** "6.9 of 7.7 GB" or "4 of 5"; empty when there is no measured progress. */
export function progressLabel(op: Pick<StorageOperation, 'done' | 'total' | 'unit'>): string {
  if (!op.total) return ''
  const done = op.done ?? 0
  if (op.unit === 'files') return `${done} of ${op.total}`
  const total = fmtBytes(op.total)
  const unit = total.split(' ')[1]
  const doneText = done <= 0 ? '0' : fmtBytes(done)
  return doneText.endsWith(` ${unit}`) ? `${doneText.split(' ')[0]} of ${total}` : `${doneText} of ${total}`
}

export function progressPercent(op: Pick<StorageOperation, 'done' | 'total'>): number | null {
  if (!op.total) return null
  return Math.max(0, Math.min(100, Math.round(((op.done ?? 0) / op.total) * 100)))
}

/** The state shown after "Action · Scope", or none while measured work runs. */
export function operationStateText(op: StorageOperation): string {
  if (op.state === 'running' && op.total) return ''
  return op.stateLabel
}

export const operationIsWarning = (op: StorageOperation) => op.state === 'waiting' || op.state === 'needs_review' || op.state === 'failed'
export const operationIsLive = (op: StorageOperation) => op.state === 'running' || op.state === 'waiting' || op.state === 'queued'

export function operationStore(op: StorageOperation): string {
  if (op.store && op.storeTo) return `${op.store} → ${op.storeTo}`
  return op.store ?? ''
}

/** 24-hour clock of when it finished, else when it started. */
export function operationTime(op: StorageOperation): string {
  const at = op.finishedAt || op.startedAt
  if (!at) return ''
  const d = new Date(at)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

/** "15:48–16:03" for the title page's detail line. */
export function operationSpan(op: StorageOperation): string {
  const clock = (ms: number) => { const d = new Date(ms); return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}` }
  if (!op.startedAt) return ''
  return op.finishedAt ? `${clock(op.startedAt)}–${clock(op.finishedAt)}` : clock(op.startedAt)
}

/** The title page's second line: "67 files · 174 GB freed from 20T · 15:48–16:03". */
export function titleOperationDetail(op: StorageOperation): string {
  const parts: string[] = []
  const progress = progressLabel(op)
  if (op.summary) parts.push(op.store && op.kind === 'offload' ? `${op.summary} from ${op.store}` : op.summary)
  else if (progress) parts.push(progress)
  if (!op.summary && operationStore(op)) parts.push(operationStore(op))
  const span = operationSpan(op)
  if (span) parts.push(span)
  return parts.join(' · ')
}

const CLASS_LABEL: Record<IOClass, string> = { playback: 'playing', import: 'importing', offload: 'offloading', scan: 'scanning' }
/** "Cinema is playing Breaking Bad S01E01". */
export function claimText(c: IOClaim): string {
  const app = c.app ? c.app[0].toUpperCase() + c.app.slice(1) : 'Something'
  return `${app} is ${CLASS_LABEL[c.class] ?? c.class}${c.title ? ` ${c.title}` : ''}`
}

export const STATE_LABEL: Record<StorageState, string> = { ok: 'OK', strained: 'Strained', saturated: 'Saturated', unknown: 'Not measured' }

/** "500 GB" → bytes, in the same 1024-based units fmtBytes shows (a bare
 *  number is GB); null when blank, "invalid" when unreadable. */
export function parseSize(text: string): number | null | 'invalid' {
  const t = text.trim()
  if (!t) return null
  const m = /^(\d+(?:\.\d+)?)\s*(b|kb|mb|gb|tb)?$/i.exec(t)
  if (!m) return 'invalid'
  const pow = { b: 0, kb: 1, mb: 2, gb: 3, tb: 4 }[(m[2] ?? 'gb').toLowerCase() as 'b']
  return Math.round(Number(m[1]) * 1024 ** pow)
}

export const watchersLabel: Record<AfterWatchingWatchers, string> = {
  anyone: 'Anyone watches it',
  everyone: 'Everyone in the household has watched it',
  chosen: 'Chosen people…',
}

export const defaultAfterWatching = (): AfterWatchingDraft => ({ mode: 'episodes', keep: 3, watchers: 'anyone', chosenUsers: [], waitDays: 2 })
export const draftFromRule = (r: AfterWatchingRule): AfterWatchingDraft =>
  ({ mode: r.mode, keep: r.keep, watchers: r.watchers, chosenUsers: [...r.chosenUsers], waitDays: r.waitDays })

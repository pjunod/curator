import type { Theme } from './theme'
import type { QueueItem, StatusState } from './types'

// The suite's one status vocabulary (docs/UI_DESIGN_REFERENCE.md §5): each
// status has a fixed icon, label and colour role, and is always shown with
// all three. The Marquee layout shows it on Activity rows and the item status
// panel; it is derived only from data those screens already have.

export type StatusKind = 'queued' | 'running' | 'paused' | 'completed' | 'stalled' | 'failed'
export type StatusRole = 'neutral' | 'accent' | 'neutralStrong' | 'success' | 'warning' | 'danger'

// Text-presentation glyphs only: U+FE0E keeps iOS from drawing the warning
// sign as a colour emoji, which would ignore the status colour.
export const STATUS_VOCABULARY: Record<StatusKind, { label: string; icon: string; role: StatusRole }> = {
  queued: { label: 'Queued', icon: '◷', role: 'neutral' },
  running: { label: 'Running', icon: '●', role: 'accent' },
  paused: { label: 'Paused', icon: '‖', role: 'neutralStrong' },
  completed: { label: 'Completed', icon: '✓', role: 'success' },
  stalled: { label: 'Stalled', icon: '⚠︎', role: 'warning' },
  failed: { label: 'Failed', icon: '✕', role: 'danger' },
}

const QUEUED_STATES = new Set([
  'queued', 'pending', 'planned', 'discovered', 'grabbed', 'submitting', 'ready', 'prepared',
  'waiting_for_release', 'awaiting_import',
])
const COMPLETED_STATES = new Set(['imported', 'notified', 'completed', 'complete'])

type QueueInput = Pick<QueueItem, 'state' | 'error' | 'stale'>

// queueStatusKind places an Activity row in the vocabulary. It agrees with
// queueBadge's tones: a Runner hold is waiting (Paused), held past Runner's
// deadline is Stalled, and an error on a row that is not held is Failed.
export function queueStatusKind(item: QueueInput): StatusKind {
  if (item.state === 'held') return item.stale ? 'stalled' : 'paused'
  if (item.error || item.state === 'failed' || item.state === 'import_failed') return 'failed'
  if (COMPLETED_STATES.has(item.state)) return 'completed'
  if (item.stale) return 'stalled'
  if (QUEUED_STATES.has(item.state)) return 'queued'
  return 'running'
}

// stageStatusKind places an item-status state in the vocabulary. "waiting"
// is what the server reports when progress is blocked on something outside
// Curator (no acceptable release yet, a Runner hold, Cinema not confirming);
// it was already shown in the warning colour, so it reads as Stalled.
export function stageStatusKind(state: StatusState): StatusKind {
  return ({ done: 'completed', active: 'running', waiting: 'stalled', failed: 'failed', todo: 'queued' } as const)[state]
}

/** "Running · downloading": the vocabulary label, then the row's own detail when it adds something. */
export function statusText(kind: StatusKind, detail?: string): string {
  const label = STATUS_VOCABULARY[kind].label
  const extra = detail?.trim()
  return extra && extra.toLowerCase() !== label.toLowerCase() ? `${label} · ${extra}` : label
}

/**
 * The fill behind a Badge in a status colour: the palette's 9% wash of it
 * (`18` hex alpha), or none where the palette outlines its badges. Marquee
 * outlines them because its light status colours, chosen for text on the bare
 * surface, fall under 4.5:1 on their own wash.
 */
export function badgeFill(theme: Theme, color: string): string {
  return theme.outlinedBadges ? 'transparent' : `${color}18`
}

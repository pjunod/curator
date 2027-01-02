// Durations Activity shows on a row: how long a hold has left, and how long
// an awaiting_import row has waited for a person (the one state whose exit is
// a person, pipeline contract section 3.1, so it has no deadline).

import { fmtBytes, fmtDuration as fmtSeconds } from './api'

export function fmtDuration(ms: number): string {
  if (ms <= 0) return 'now'
  const m = Math.round(ms / 60000)
  if (m < 60) return `${m}m`
  const h = Math.floor(m / 60)
  return h < 48 ? `${h}h ${m % 60}m` : `${Math.floor(h / 24)}d ${h % 24}h`
}

// How far a measured stage is, and what is left at its current speed. Nothing
// is left to estimate once every byte is there (the disk may still be catching
// up), nor while nothing is moving.
export function measuredText(done: number, total: number, bytesPerSecond = 0): string {
  const size = `${fmtBytes(done)} / ${fmtBytes(total)}`
  if (bytesPerSecond <= 0 || done >= total) return size
  return `${size} · ${fmtBytes(bytesPerSecond)}/s · ${fmtSeconds((total - done) / bytesPerSecond)} remaining`
}

export function awaitingText(stateEnteredAt: string | undefined, now = Date.now()): string {
  const since = stateEnteredAt ? new Date(stateEnteredAt).getTime() : 0
  return since > 0 && Number.isFinite(since) ? `Waiting for your approval for ${fmtDuration(now - since)}` : 'Waiting for your approval'
}

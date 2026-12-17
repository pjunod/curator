import { describe, expect, it } from 'vitest'
import { queueBadge } from './queueState'
import { STATUS_VOCABULARY, queueStatusKind, stageStatusKind, statusText } from './statusVocabulary'

describe('status vocabulary', () => {
  it('gives every status an icon, a label and a colour role', () => {
    expect(Object.keys(STATUS_VOCABULARY)).toEqual(['queued', 'running', 'paused', 'completed', 'stalled', 'failed'])
    for (const entry of Object.values(STATUS_VOCABULARY)) {
      expect(entry.icon.trim()).not.toBe('')
      expect(entry.label.trim()).not.toBe('')
    }
    expect(STATUS_VOCABULARY.running.role).toBe('accent')
    expect(STATUS_VOCABULARY.failed.role).toBe('danger')
  })

  it('places Activity rows from the data they already carry', () => {
    expect(queueStatusKind({ state: 'queued' })).toBe('queued')
    expect(queueStatusKind({ state: 'grabbed' })).toBe('queued')
    expect(queueStatusKind({ state: 'downloading' })).toBe('running')
    expect(queueStatusKind({ state: 'importing' })).toBe('running')
    expect(queueStatusKind({ state: 'held' })).toBe('paused')
    expect(queueStatusKind({ state: 'held', stale: true })).toBe('stalled')
    expect(queueStatusKind({ state: 'held', error: 'waiting on disk space' })).toBe('paused')
    expect(queueStatusKind({ state: 'imported' })).toBe('completed')
    expect(queueStatusKind({ state: 'notified' })).toBe('completed')
    expect(queueStatusKind({ state: 'failed' })).toBe('failed')
    expect(queueStatusKind({ state: 'downloading', error: 'disk full' })).toBe('failed')
  })

  it('never contradicts the existing badge tone', () => {
    const cases = [
      { state: 'held' }, { state: 'held', stale: true }, { state: 'failed' }, { state: 'imported' },
      { state: 'downloading', error: 'x' }, { state: 'downloading' }, { state: 'queued' },
    ]
    const expected = { error: 'failed', ok: 'completed', warning: 'stalled' } as const
    for (const item of cases) {
      const { tone } = queueBadge(item)
      if (tone !== 'neutral') expect(queueStatusKind(item)).toBe(expected[tone])
    }
  })

  it('places item-status states', () => {
    expect(stageStatusKind('done')).toBe('completed')
    expect(stageStatusKind('active')).toBe('running')
    expect(stageStatusKind('waiting')).toBe('stalled')
    expect(stageStatusKind('failed')).toBe('failed')
    expect(stageStatusKind('todo')).toBe('queued')
  })

  it('keeps the row detail only when it adds something', () => {
    expect(statusText('running', 'downloading')).toBe('Running · downloading')
    expect(statusText('failed', 'failed')).toBe('Failed')
    expect(statusText('queued')).toBe('Queued')
  })
})

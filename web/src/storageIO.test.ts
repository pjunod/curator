import { describe, expect, it } from 'vitest'
import { renderToStaticMarkup } from 'react-dom/server'
import { createElement } from 'react'
import {
  claimText, dismissedText, finishedOperations, operationStateText, operationStore, parseSize, progressLabel, progressPercent, storeCapacityLabel,
  storeStateLabel, storeUsedPercent, titleOperationDetail, type StorageOperation, type StorageStoreRow,
} from './storageIO'
import { names } from './AfterWatching'
import { patchFrom } from './LibraryStores'
import { StorageIcon } from './StorageIcons'

const GB = 1024 ** 3
const TB = 1024 ** 4
const store = (over: Partial<StorageStoreRow>): StorageStoreRow => ({
  rootId: 1, name: '20T', path: '/mnt/20t', deviceId: 'fs:1', deviceKind: 'usb', floorBytes: 100 * GB,
  belowFloor: false, state: 'ok', ...over,
})
const op = (over: Partial<StorageOperation>): StorageOperation => ({
  id: 'offload:a', kind: 'offload', title: 'Breaking Bad', action: 'Offload', state: 'complete', stateLabel: 'Complete',
  startedAt: 0, updatedAt: 0, canDismiss: true, canCancel: false, ...over,
})

describe('store rows', () => {
  it('reads capacity the way the mockup does', () => {
    expect(storeCapacityLabel(store({ freeBytes: 215 * GB, totalBytes: 18 * TB }))).toBe('215 GB free of 18 TB')
    expect(storeCapacityLabel(store({ deviceKind: 'raid', freeBytes: 2.2 * TB, totalBytes: 12 * TB }))).toBe('2.2 TB free · RAID')
    expect(storeCapacityLabel(store({ error: 'stat timed out' }))).toBe('Not reachable')
    expect(storeCapacityLabel(store({}))).toBe('Free space unknown')
  })
  it('fills the track by what is used, and says nothing without capacity', () => {
    expect(storeUsedPercent({ freeBytes: 1, totalBytes: 100 })).toBe(99)
    expect(storeUsedPercent({ freeBytes: 1 })).toBeNull()
  })
  it('names the state, with writes when they are worth saying', () => {
    expect(storeStateLabel(store({ state: 'saturated', writeBps: 6 * 1024 ** 2 }))).toEqual({ text: 'Saturated · writes 6 MB/s', warning: true })
    expect(storeStateLabel(store({ state: 'strained' }))).toEqual({ text: 'Strained', warning: true })
    expect(storeStateLabel(store({ state: 'ok' }))).toEqual({ text: 'Idle', warning: false })
    expect(storeStateLabel(store({ state: 'ok', belowFloor: true, floorBytes: 500 * GB }))).toEqual({ text: 'Below 500 GB floor', warning: true })
    expect(storeStateLabel(store({ state: 'unknown' })).text).toBe('Not measured')
  })
})

describe('operation rows', () => {
  it('shows measured progress in one unit', () => {
    expect(progressLabel({ done: 6.9 * GB, total: 7.7 * GB, unit: 'bytes' })).toBe('6.9 of 7.7 GB')
    expect(progressLabel({ done: 4, total: 5, unit: 'files' })).toBe('4 of 5')
    expect(progressLabel({ done: 0, total: 0 })).toBe('')
    expect(progressPercent({ done: 4, total: 5 })).toBe(80)
    expect(progressPercent({})).toBeNull()
  })
  it('drops the state while measured work runs, keeps it otherwise', () => {
    expect(operationStateText(op({ kind: 'cleanup', state: 'running', stateLabel: 'Removing sources', total: 5 }))).toBe('')
    expect(operationStateText(op({ kind: 'import', state: 'waiting', stateLabel: 'Waiting on disk: 20T is saturated', total: 7 }))).toBe('Waiting on disk: 20T is saturated')
  })
  it('names a move by both stores', () => {
    expect(operationStore(op({ kind: 'move', store: '20T', storeTo: '8t-2' }))).toBe('20T → 8t-2')
  })
  it('gives the title page its detail line', () => {
    const started = new Date(2026, 11, 8, 15, 48).getTime()
    const finished = new Date(2026, 11, 8, 16, 3).getTime()
    expect(titleOperationDetail(op({ summary: '67 files · 174 GB freed', store: '20T', startedAt: started, finishedAt: finished })))
      .toBe('67 files · 174 GB freed from 20T · 15:48–16:03')
  })
})

describe('disks and settings', () => {
  it('says who is using a disk', () => {
    expect(claimText({ app: 'cinema', device_id: 'd', class: 'playback', kind: 'stream', title: 'Breaking Bad S01E01', bytes_est: 0, started: '', ttl: 60 }))
      .toBe('Cinema is playing Breaking Bad S01E01')
    expect(claimText({ app: 'curator', device_id: 'd', class: 'scan', kind: 'library_scan', bytes_est: 0, started: '', ttl: 60 })).toBe('Curator is scanning')
  })
  it('reads sizes as typed, blank as automatic', () => {
    expect(parseSize('500 GB')).toBe(500 * GB)
    expect(parseSize('1.5tb')).toBe(1.5 * TB)
    expect(parseSize('200')).toBe(200 * GB)
    expect(parseSize('  ')).toBeNull()
    expect(parseSize('lots')).toBe('invalid')
  })
  it('keeps automatic settings automatic when another one changes', () => {
    expect(patchFrom({ rootId: 1, path: '/a', name: 'a', deviceId: 'fs:9', deviceDeclared: false, deviceKind: 'usb', floorBytes: 100, floorAuto: true,
      importConcurrency: 1, concurrencyAuto: true, checkedAt: '' }))
      .toEqual({ deviceId: '', deviceKind: 'usb', freeFloorBytes: null, importConcurrency: null })
  })
  it('lists people the way a sentence does', () => {
    expect(names(['ana'])).toBe('ana')
    expect(names(['ana', '', 'paul'])).toBe('ana, Unnamed account and paul')
  })
  it('draws icons as decorative svg', () => {
    expect(renderToStaticMarkup(createElement(StorageIcon, { name: 'archive' }))).toContain('aria-hidden="true"')
  })
})

describe('dismiss finished', () => {
  it('counts only finished rows that can be dismissed', () => {
    const ops = [
      op({ id: 'offload:done' }),
      op({ id: 'offload:failed', state: 'failed', stateLabel: 'Failed' }),
      op({ id: 'after_watching:1', kind: 'after_watching', state: 'waiting', stateLabel: 'Waiting' }),
      op({ id: 'move:1', kind: 'move', state: 'queued', stateLabel: 'Queued', canDismiss: false, canCancel: true }),
      op({ id: 'cleanup:1', kind: 'cleanup', state: 'complete', canDismiss: false }),
      op({ id: 'offload:review', state: 'needs_review', stateLabel: 'Needs review' }),
    ]
    expect(finishedOperations(ops).map(o => o.id)).toEqual(['offload:done', 'offload:failed'])
  })
  it('says how many it hid', () => {
    expect(dismissedText(0)).toBe('Nothing finished to dismiss.')
    expect(dismissedText(1)).toBe('1 finished operation dismissed.')
    expect(dismissedText(3)).toBe('3 finished operations dismissed.')
  })
})

import { describe, expect, it } from 'vitest'
import type { ReleaseCandidate } from './api'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { DolbyVisionFacts, probeSummary } from './HDRBadges'

const cand = (bytes?: number): ReleaseCandidate =>
  ({
    title: 't', downloadUrl: 'u', indexer: 'i', protocol: 'usenet', size: 1, seeders: 0, age: '', quality: '',
    score: 0, accepted: true, isUpgrade: false, rejections: [], match: { matched: true } as never, candidateToken: '',
    probe: bytes === undefined ? undefined : { status: 'measured', bytes },
  }) as ReleaseCandidate

describe('probeSummary', () => {
  it('says nothing when no release was probed', () => {
    expect(probeSummary([cand(), cand()])).toBe('')
  })
  it('counts the probed releases and the bytes read', () => {
    expect(probeSummary([cand(3 << 20), cand(1 << 20), cand()])).toMatch(/^3 candidates · top 2 probed · 4(\.0)? MB read in total$/)
  })
})

describe('orderLabels', () => {
  it('merges tiers the device ties, the way the server sentence does', async () => {
    const { orderLabels } = await import('./HDRPreferences')
    const d = {
      hdrOrder: ['dv-p7-fel', 'dv-p7-mel', 'dv-p8', 'hdr10plus', 'hdr10'] as const,
      hdrTies: [['dv-p7-fel', 'dv-p7-mel', 'dv-p8']] as const,
    }
    const options = [
      { tier: 'dv-p7-fel', label: 'DV P7 FEL' }, { tier: 'dv-p7-mel', label: 'DV P7 MEL' },
      { tier: 'dv-p8', label: 'DV P8' }, { tier: 'hdr10plus', label: 'HDR10+' }, { tier: 'hdr10', label: 'HDR10' },
    ] as const
    expect(orderLabels({ hdrOrder: [...d.hdrOrder], hdrTies: d.hdrTies.map((g) => [...g]) }, [...options]).join(' › '))
      .toBe('DV P7 FEL = DV P7 MEL = DV P8 › HDR10+ › HDR10')
  })
})

describe('AV1 Dolby Vision facts', () => {
  const facts = (blCompatId: number, rpuBase?: 'none' | 'compatible') =>
    renderToStaticMarkup(createElement(DolbyVisionFacts, { dv: {
      profile: 10, level: 6, rpu: true, el: false, bl: true, blCompatId, rpuBase,
      source: 'rpu', label: 'DV P10', elType: 'none',
    } }))
  it('shows the compatibility ID from a record', () => {
    expect(facts(1)).toContain('HDR10 (1)')
    expect(facts(0)).toContain('none: no fallback (0)')
  })
  it('distinguishes the inferred base from a recorded compatibility ID', () => {
    expect(facts(0, 'compatible')).toContain('none in the container')
    expect(facts(0, 'compatible')).toContain('compatible (from the RPU)')
    expect(facts(0, 'none')).toContain('none: no fallback')
    expect(facts(0, 'none')).not.toContain('(0)')
  })
})

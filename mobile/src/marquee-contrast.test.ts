import { describe, expect, it, vi } from 'vitest'

vi.mock('react-native', () => ({ useColorScheme: () => null }))
vi.mock('./preferences-context', () => ({ usePreferences: () => ({}) }))

const { paletteTheme } = await import('./theme')
const { badgeFill } = await import('./statusVocabulary')
const { PALETTE_OPTIONS } = await import('./preferences')

// WCAG 2.2 contrast for every Marquee text-on-surface pair the app draws
// (docs/MARQUEE_DESIGN_CONTRACT.md §2). Body text needs 4.5:1; no Marquee
// text is 24 pt or larger, so the 3:1 large-text floor is not used.

type Rgb = [number, number, number]

function parse(color: string): { rgb: Rgb; alpha: number } {
  if (color === 'transparent') return { rgb: [0, 0, 0], alpha: 0 }
  const hex = /^#([0-9a-f]{6})([0-9a-f]{2})?$/i.exec(color)
  if (hex) {
    const n = hex[1] ?? ''
    const a = hex[2] === undefined ? 1 : Number.parseInt(hex[2], 16) / 255
    return { rgb: [0, 2, 4].map((i) => Number.parseInt(n.slice(i, i + 2), 16)) as Rgb, alpha: a }
  }
  const rgba = /^rgba\((\d+), (\d+), (\d+), ([\d.]+)\)$/.exec(color)
  if (!rgba) throw new Error(`unparsed colour ${color}`)
  return { rgb: [Number(rgba[1]), Number(rgba[2]), Number(rgba[3])], alpha: Number(rgba[4]) }
}

/** A translucent colour composited over an opaque one. */
function over(top: string, bottom: string): Rgb {
  const t = parse(top)
  const b = parse(bottom).rgb
  return t.rgb.map((v, i) => v * t.alpha + (b[i] ?? 0) * (1 - t.alpha)) as Rgb
}

function luminance([r, g, b]: Rgb): number {
  const lin = (v: number) => {
    const c = v / 255
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4
  }
  return 0.2126 * lin(r) + 0.7152 * lin(g) + 0.0722 * lin(b)
}

function contrast(a: Rgb, b: Rgb): number {
  const la = luminance(a)
  const lb = luminance(b)
  return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05)
}

const BODY = 4.5

describe('WCAG contrast helper', () => {
  it('matches the published reference values', () => {
    expect(contrast([0, 0, 0], [255, 255, 255])).toBeCloseTo(21, 5)
    expect(contrast([119, 119, 119], [255, 255, 255])).toBeCloseTo(4.48, 2)
  })
})

describe.each(['dark', 'light'] as const)('Marquee %s contrast', (mode) => {
  const t = paletteTheme('marquee', mode)
  const rgb = (c: string) => parse(c).rgb
  // bg is the screen, raised the card and bar surface, hover the selected
  // row and the selected tab pill.
  const surfaces = { bg: t.bg, raised: t.raised, hover: t.hover }
  const texts = {
    text: t.text, muted: t.muted, accent: t.accent, accentText: t.accentText, ok: t.ok, warning: t.warning, error: t.error,
  }
  const pairs: [string, Rgb, Rgb][] = []
  for (const [fg, color] of Object.entries(texts)) {
    for (const [bg, surface] of Object.entries(surfaces)) pairs.push([`${fg} on ${bg}`, rgb(color), rgb(surface)])
  }
  pairs.push(['onAccent on accent (primary button)', rgb(t.onAccent), rgb(t.accent)])
  // A selected chip: the accent label on the accent tint, over the screen
  // and over a card.
  pairs.push(['accent on accentSoft over bg', rgb(t.accent), over(t.accentSoft, t.bg)])
  pairs.push(['accent on accentSoft over raised', rgb(t.accent), over(t.accentSoft, t.raised)])

  // Badge (components/UI.tsx): the status label on whatever fill the palette
  // gives it, on a card and on the bare screen. Any layout can wear this
  // palette, so the fill is the palette's, not the layout's.
  for (const [tone, color] of Object.entries({ ok: t.ok, warning: t.warning, error: t.error, neutral: t.muted })) {
    for (const [bg, surface] of Object.entries({ bg: t.bg, raised: t.raised })) {
      pairs.push([`${tone} badge on its fill over ${bg}`, rgb(color), over(badgeFill(t, color), surface)])
    }
  }

  it.each(pairs)('%s passes 4.5:1', (_name, fg, bg) => {
    expect(contrast(fg, bg)).toBeGreaterThanOrEqual(BODY)
  })

  it('uses the contract values', () => {
    expect(t.dark).toBe(mode === 'dark')
    expect([t.bg, t.raised, t.hover, t.border, t.text, t.muted, t.accent, t.onAccent, t.accentText]).toEqual(mode === 'dark'
      ? ['#0e0f13', '#16181d', '#1f2128', '#2d3039', '#eeeff2', '#b0b3bc', '#3fbfb0', '#0e0f13', '#5fd4c6']
      : ['#f7f8fa', '#ffffff', '#eceef2', '#dcdfe5', '#1b1d23', '#555a66', '#0f766e', '#ffffff', '#0f766e'])
  })
})

describe('accentText elsewhere', () => {
  it('equals the accent, and badges keep their tint, in every existing palette', () => {
    const existing = PALETTE_OPTIONS.map((option) => option.id).filter((id) => id !== 'marquee')
    expect(existing.length).toBe(PALETTE_OPTIONS.length - 1)
    for (const palette of existing) {
      for (const mode of ['dark', 'light'] as const) {
        const t = paletteTheme(palette, mode)
        expect(t.accentText).toBe(t.accent)
        expect(badgeFill(t, t.ok)).toBe(`${t.ok}18`)
      }
    }
  })
})

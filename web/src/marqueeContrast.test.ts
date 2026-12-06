import { describe, expect, it } from 'vitest'
// @ts-expect-error node:fs is available to Vitest but intentionally untyped here.
import { readFileSync } from 'node:fs'

// WCAG 2.2 contrast for every Marquee text-on-surface pair the app draws,
// read from the palette blocks in styles.css so the test measures what ships
// (docs/MARQUEE_DESIGN_CONTRACT.md §2).

const styles = readFileSync(new URL('./styles.css', import.meta.url), 'utf8')

function block(selector: string): Record<string, string> {
  const at = styles.indexOf(`${selector} {`)
  if (at < 0) throw new Error(`missing ${selector}`)
  const body = styles.slice(at, styles.indexOf('}', at))
  const vars: Record<string, string> = {}
  for (const [, name, value] of body.matchAll(/--([a-z0-9-]+):\s*([^;]+);/g)) vars[name] = value.trim()
  return vars
}

const dark = block(":root[data-palette='marquee']")
const light = { ...dark, ...block(":root[data-palette='marquee'][data-mode='light']") }

function resolve(vars: Record<string, string>, name: string): string {
  let value = vars[name]
  for (let i = 0; value?.startsWith('var(') && i < 5; i++) value = vars[value.slice(6, -1)]
  if (!value || !/^#[0-9a-f]{6}$/i.test(value)) throw new Error(`--${name} is not a hex colour: ${value}`)
  return value
}

function luminance(hex: string): number {
  const [r, g, b] = [1, 3, 5].map((i) => {
    const c = parseInt(hex.slice(i, i + 2), 16) / 255
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4
  })
  return 0.2126 * r + 0.7152 * g + 0.0722 * b
}

function contrast(a: string, b: string): number {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x)
  return (hi + 0.05) / (lo + 0.05)
}

// Surfaces: bg (page), bg-raised (surface: cards, tables, sidebar), bg-hover
// (raised: selected rows, hovered items, the active nav pill, accent-soft).
const surfaces = ['bg', 'bg-raised', 'bg-hover', 'accent-soft']
const onEverySurface = ['text', 'text-muted', 'accent', 'accent-text', 'ok', 'warning', 'error', 'info']
type Pair = { text: string; on: string; large?: boolean }
const pairs: Pair[] = [
  ...onEverySurface.flatMap((text) => surfaces.map((on) => ({ text, on }))),
  // Section labels and placeholders sit on the page and on cards only.
  { text: 'text-3', on: 'bg' },
  { text: 'text-3', on: 'bg-raised' },
  // Accent fills: primary buttons, the current step, progress.
  { text: 'on-accent', on: 'accent' },
]

describe('Marquee contrast (WCAG 2.2)', () => {
  for (const [mode, vars] of [['dark', dark], ['light', light]] as const) {
    for (const pair of pairs) {
      const floor = pair.large ? 3 : 4.5
      it(`${mode}: --${pair.text} on --${pair.on} is at least ${floor}:1`, () => {
        const ratio = contrast(resolve(vars, pair.text), resolve(vars, pair.on))
        expect(ratio).toBeGreaterThanOrEqual(floor)
      })
    }
  }

  it('measures a known pair correctly', () => {
    expect(contrast('#000000', '#ffffff')).toBeCloseTo(21, 5)
    expect(contrast('#777777', '#ffffff')).toBeCloseTo(4.48, 2)
  })
})

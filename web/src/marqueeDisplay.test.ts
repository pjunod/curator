import { afterEach, beforeEach, describe, expect, it } from 'vitest'
// Vitest runs this source-contract check in Node; the browser bundle does not
// otherwise need a Node type dependency.
// @ts-expect-error node:fs is available to Vitest but intentionally untyped here.
import { readFileSync } from 'node:fs'
import {
  coerceLayout,
  coercePalette,
  DEFAULT_DISPLAY_SETTINGS,
  LAYOUTS,
  loadDisplaySettings,
  PALETTES,
  resolveDisplayMode,
  saveDisplaySettings,
} from './display'

const index = readFileSync(new URL('../index.html', import.meta.url), 'utf8')

// The display module touches localStorage, the root element and matchMedia;
// Node has none of them, so each test gets small stand-ins.
const g = globalThis as Record<string, unknown>
let saved: Record<string, unknown>

beforeEach(() => {
  saved = { localStorage: g.localStorage, document: g.document, window: g.window }
  const store = new Map<string, string>()
  g.localStorage = {
    getItem: (key: string) => store.get(key) ?? null,
    setItem: (key: string, value: string) => void store.set(key, value),
    removeItem: (key: string) => void store.delete(key),
  }
  g.document = { documentElement: { dataset: {} as Record<string, string>, style: {} as Record<string, string> } }
  g.window = { matchMedia: () => ({ matches: false }) }
})

afterEach(() => {
  for (const [key, value] of Object.entries(saved)) {
    if (value === undefined) delete g[key]
    else g[key] = value
  }
})

const root = () => (g.document as { documentElement: { dataset: Record<string, string> } }).documentElement

describe('Marquee display choice', () => {
  it('is offered as a layout and a palette, labelled Marquee', () => {
    expect(LAYOUTS).toContainEqual({ id: 'marquee', name: 'Marquee' })
    expect(PALETTES).toContainEqual({ id: 'marquee', name: 'Marquee' })
  })

  it('leaves the defaults and the existing choices as they were', () => {
    expect(DEFAULT_DISPLAY_SETTINGS).toEqual({ appearance: 'auto', layout: 'classic', palette: 'classic' })
    expect(LAYOUTS.map((layout) => layout.id)).toEqual(['classic', 'plex', 'theater', 'marquee'])
    expect(PALETTES.map((palette) => palette.id).slice(0, -1)).toEqual([
      'classic', 'terminal', 'noirr', 'amber', 'giallo', 'silver', 'void', 'vhs',
      'paper', 'tide', 'panoptic', 'redline', 'panovic', 'copper',
    ])
    expect(loadDisplaySettings()).toEqual(DEFAULT_DISPLAY_SETTINGS)
  })

  it('coerces marquee to itself and an unknown id to classic', () => {
    expect(coerceLayout('marquee')).toBe('marquee')
    expect(coercePalette('marquee')).toBe('marquee')
    expect(coerceLayout('marquee-2')).toBe('classic')
    expect(coercePalette('Marquee')).toBe('classic')
    expect(coerceLayout(null)).toBe('classic')
  })

  it('has light and dark modes, independent of layout', () => {
    expect(resolveDisplayMode({ appearance: 'light', palette: 'marquee' }, false)).toBe('light')
    expect(resolveDisplayMode({ appearance: 'dark', palette: 'marquee' }, true)).toBe('dark')
    expect(resolveDisplayMode({ appearance: 'auto', palette: 'marquee' }, true)).toBe('light')
  })

  it('persists under the existing keys and applies to the root', () => {
    saveDisplaySettings({ appearance: 'light', layout: 'marquee', palette: 'marquee' })
    expect(localStorage.getItem('monarr-layout')).toBe('marquee')
    expect(localStorage.getItem('monarr-palette')).toBe('marquee')
    expect(root()).toMatchObject({ dataset: { layout: 'marquee', palette: 'marquee', mode: 'light' } })
    expect(loadDisplaySettings()).toEqual({ appearance: 'light', layout: 'marquee', palette: 'marquee' })
  })

  it('switches back completely', () => {
    saveDisplaySettings({ appearance: 'dark', layout: 'marquee', palette: 'marquee' })
    saveDisplaySettings({ appearance: 'auto', layout: 'classic', palette: 'classic' })
    expect(loadDisplaySettings()).toEqual(DEFAULT_DISPLAY_SETTINGS)
    expect(root().dataset).toMatchObject({ layout: 'classic', palette: 'classic' })
  })

  it('falls back to classic when a newer build stored an id this one does not know', () => {
    localStorage.setItem('monarr-layout', 'marquee-next')
    localStorage.setItem('monarr-palette', 'marquee-next')
    expect(loadDisplaySettings()).toMatchObject({ layout: 'classic', palette: 'classic' })
  })

  it('is known to the pre-paint script, so a reload does not flash classic', () => {
    expect(index).toMatch(/var layouts = \[[^\]]*'marquee'/)
    expect(index).toMatch(/var palettes = \[[^\]]*'marquee'/)
    expect(index).not.toMatch(/darkOnly = [^\n]*'marquee'/)
  })
})

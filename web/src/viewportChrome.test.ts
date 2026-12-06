import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { VIEWPORT_CHROME, viewportChromeInsets } from './viewportChrome'

// viewportChromeInsets measures the shell's bars so focus and revealed results
// land clear of them. Node has no DOM, so each bar is a stand-in carrying the
// selectors it matches and the geometry and computed style a browser reports.
type Bar = { selectors: string[]; position: string; width: number; height: number; top?: string; bottom?: string }

const g = globalThis as Record<string, unknown>
let saved: Record<string, unknown>

function shell(bars: Bar[]) {
  const nodes = bars.map((bar) => ({
    bar,
    offsetWidth: bar.width,
    offsetHeight: bar.height,
    matches: (selector: string) => selector.split(',').some((part) => bar.selectors.includes(part.trim())),
  }))
  g.document = {
    querySelectorAll: (selector: string) => {
      expect(selector).toBe(VIEWPORT_CHROME)
      return nodes.filter((node) => VIEWPORT_CHROME.split(',').some((part) => node.bar.selectors.includes(part.trim())))
    },
  }
  g.getComputedStyle = (node: { bar: Bar }) => ({
    position: node.bar.position,
    top: node.bar.top ?? 'auto',
    bottom: node.bar.bottom ?? 'auto',
  })
}

const MARQUEE_NAV = '[data-layout="marquee"] .sidebar nav'

beforeEach(() => {
  saved = { document: g.document, getComputedStyle: g.getComputedStyle }
})

afterEach(() => {
  for (const [key, value] of Object.entries(saved)) {
    if (value === undefined) delete g[key]
    else g[key] = value
  }
})

describe('viewportChromeInsets', () => {
  it('counts the phone shell: top bar above, fixed tabs below', () => {
    shell([
      { selectors: ['.mobile-top'], position: 'sticky', width: 390, height: 52, top: '0px' },
      { selectors: ['.mobile-tabs'], position: 'fixed', width: 390, height: 64, bottom: '0px', top: '780px' },
    ])
    expect(viewportChromeInsets()).toEqual({ top: 52, bottom: 64 })
  })

  it("counts Theater's sticky phone tabs as a top bar", () => {
    shell([{ selectors: ['.mobile-tabs'], position: 'sticky', width: 390, height: 44, top: '0px' }])
    expect(viewportChromeInsets()).toEqual({ top: 44, bottom: 0 })
  })

  it("counts Marquee's 768–839 bottom bar on the bottom edge", () => {
    shell([{ selectors: [MARQUEE_NAV], position: 'fixed', width: 800, height: 65, bottom: '0px', top: '635px' }])
    expect(viewportChromeInsets()).toEqual({ top: 0, bottom: 65 })
  })

  it("ignores Marquee's 840–1199 icon rail, which runs down the side", () => {
    shell([{ selectors: [MARQUEE_NAV], position: 'sticky', width: 88, height: 900, top: '0px' }])
    expect(viewportChromeInsets()).toEqual({ top: 0, bottom: 0 })
  })

  it("ignores Marquee's static sidebar navigation at 1200 and wider", () => {
    shell([{ selectors: [MARQUEE_NAV], position: 'static', width: 200, height: 480 }])
    expect(viewportChromeInsets()).toEqual({ top: 0, bottom: 0 })
  })

  it('keeps counting the Theater top navigation', () => {
    shell([{ selectors: ['[data-layout="theater"] .sidebar'], position: 'sticky', width: 1000, height: 58, top: '0px' }])
    expect(viewportChromeInsets()).toEqual({ top: 58, bottom: 0 })
  })
})

import { describe, expect, it } from 'vitest'
import { DEFAULT_PREFERENCES, LAYOUT_OPTIONS, PALETTE_OPTIONS, libraryGrid, resolveTheme, sanitizePreferences } from './preferences'

describe('app preferences', () => {
  it('keeps the existing item layout as the medium default', () => {
    expect(DEFAULT_PREFERENCES).toEqual({
      theme: 'auto',
      itemSize: 'medium',
      layout: 'classic',
      palette: 'classic',
      libraryPresence: 'all',
    })
    expect(sanitizePreferences(null)).toEqual(DEFAULT_PREFERENCES)
    expect(sanitizePreferences({ theme: 'sepia', itemSize: 'huge' })).toEqual(DEFAULT_PREFERENCES)
  })

  it('accepts each saved appearance choice independently', () => {
    expect(sanitizePreferences({ theme: 'light', itemSize: 'small' })).toEqual({
      theme: 'light',
      itemSize: 'small',
      layout: 'classic',
      palette: 'classic',
      libraryPresence: 'all',
    })
    expect(sanitizePreferences({ theme: 'dark', itemSize: 'large', layout: 'theater', palette: 'tide' })).toEqual({
      theme: 'dark',
      itemSize: 'large',
      layout: 'theater',
      palette: 'tide',
      libraryPresence: 'all',
    })
    // The library filter is remembered, and only the three values are kept.
    expect(sanitizePreferences({ libraryPresence: 'offloaded' }).libraryPresence).toBe('offloaded')
    expect(sanitizePreferences({ libraryPresence: 'missing' }).libraryPresence).toBe('all')
  })

  it('ships the shared display catalogue with Classic as the safe fallback', () => {
    expect(LAYOUT_OPTIONS.map((option) => option.id)).toEqual(['classic', 'plex', 'theater', 'marquee'])
    expect(PALETTE_OPTIONS.map((option) => option.id)).toEqual([
      'classic', 'terminal', 'noirr', 'amber', 'giallo', 'silver', 'void', 'vhs', 'paper', 'tide', 'panoptic', 'redline', 'panovic', 'copper', 'marquee',
    ])
    expect(sanitizePreferences({ layout: 'future', palette: 'missing' })).toEqual(DEFAULT_PREFERENCES)
  })

  it('keeps Marquee as an opt-in choice beside the defaults', () => {
    expect(LAYOUT_OPTIONS.find((option) => option.id === 'marquee')?.name).toBe('Marquee')
    expect(PALETTE_OPTIONS.find((option) => option.id === 'marquee')).toEqual({ id: 'marquee', name: 'Marquee' })
    expect(sanitizePreferences({ layout: 'marquee', palette: 'marquee' })).toMatchObject({ layout: 'marquee', palette: 'marquee' })
    // Switching back is just another choice; nothing of Marquee is kept.
    expect(sanitizePreferences({ layout: 'classic', palette: 'classic' })).toEqual(DEFAULT_PREFERENCES)
    // A newer build's ids fall back to the defaults, one field at a time.
    expect(sanitizePreferences({ layout: 'marquee-2', palette: 'marquee' })).toMatchObject({ layout: 'classic', palette: 'marquee' })
    expect(sanitizePreferences({ layout: 'marquee', palette: 'neon' })).toMatchObject({ layout: 'marquee', palette: 'classic' })
    // Marquee has a light mode, so it follows the theme choice.
    expect(resolveTheme('light', 'dark', 'marquee')).toBe('light')
    expect(resolveTheme('auto', 'light', 'marquee')).toBe('light')
  })

  it('follows the system in auto mode and falls back to dark', () => {
    expect(resolveTheme('auto', 'light')).toBe('light')
    expect(resolveTheme('auto', 'dark')).toBe('dark')
    expect(resolveTheme('auto', 'unspecified')).toBe('dark')
    expect(resolveTheme('auto', null)).toBe('dark')
    expect(resolveTheme('auto', undefined)).toBe('dark')
  })

  it('honors explicit theme overrides', () => {
    expect(resolveTheme('light', 'dark')).toBe('light')
    expect(resolveTheme('dark', 'light')).toBe('dark')
  })

  it('keeps midnight-only palettes dark', () => {
    expect(resolveTheme('light', 'light', 'void')).toBe('dark')
    expect(resolveTheme('auto', 'light', 'vhs')).toBe('dark')
    expect(resolveTheme('light', 'light', 'panoptic')).toBe('dark')
    expect(resolveTheme('auto', 'light', 'redline')).toBe('dark')
    expect(resolveTheme('light', 'light', 'panovic')).toBe('dark')
    expect(resolveTheme('light', 'light', 'copper')).toBe('dark')
  })

  it('keeps medium at the previous column count and scales around it', () => {
    expect(libraryGrid(390, 'small').columns).toBe(3)
    expect(libraryGrid(390, 'medium').columns).toBe(2)
    expect(libraryGrid(390, 'large').columns).toBe(1)
    expect(libraryGrid(390, 'small').cardWidth).toBeLessThan(libraryGrid(390, 'medium').cardWidth)
    expect(libraryGrid(390, 'medium').cardWidth).toBeLessThan(libraryGrid(390, 'large').cardWidth)
    expect(libraryGrid(1366, 'medium')).toMatchObject({ columns: 4, cardWidth: 324 })
  })
})

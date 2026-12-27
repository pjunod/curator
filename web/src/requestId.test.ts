import { afterEach, describe, expect, it, vi } from 'vitest'
import { newRequestId } from './requestId'

afterEach(() => vi.unstubAllGlobals())

describe('newRequestId', () => {
  it('works on a plain-HTTP page, where crypto.randomUUID is undefined', () => {
    const real = globalThis.crypto
    vi.stubGlobal('crypto', { getRandomValues: (a: Uint8Array<ArrayBuffer>) => real.getRandomValues(a) })
    const ids = new Set(Array.from({ length: 100 }, newRequestId))
    expect(ids.size).toBe(100)
    for (const id of ids) {
      expect(id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/)
    }
  })
})

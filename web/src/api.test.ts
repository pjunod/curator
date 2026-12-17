import { describe, expect, it } from 'vitest'
import {
  addIndexer,
  composeHostPort,
  fmtDuration,
  fmtInterval,
  fmtRelative,
  getDiscoverItems,
  pipelineTile,
  publicationHoldText,
  resolvePublicationFile,
  searchReleases,
  testIndexer,
  testIndexerSearch,
  testIndexerSearchById,
} from './api'

describe('fmtDuration', () => {
  it('formats seconds', () => {
    expect(fmtDuration(0)).toBe('0s')
    expect(fmtDuration(59)).toBe('59s')
  })
  it('formats minutes and seconds', () => {
    expect(fmtDuration(61)).toBe('1m 1s')
    expect(fmtDuration(600)).toBe('10m 0s')
  })
  it('formats hours', () => {
    expect(fmtDuration(3661)).toBe('1h 1m 1s')
  })
  it('formats days without seconds', () => {
    expect(fmtDuration(90061)).toBe('1d 1h 1m')
  })
  it('clamps negatives and fractions', () => {
    expect(fmtDuration(-5)).toBe('0s')
    expect(fmtDuration(1.9)).toBe('1s')
  })
})

describe('fmtRelative', () => {
  const now = new Date('2026-07-17T12:00:00Z')
  it('returns a dash for missing timestamps', () => {
    expect(fmtRelative(undefined, now)).toBe('—')
  })
  it('formats past timestamps as ago', () => {
    expect(fmtRelative('2026-07-17T11:59:18Z', now)).toBe('42s ago')
    expect(fmtRelative('2026-07-17T10:59:00Z', now)).toBe('1h 1m ago')
  })
  // At most two units, and the smaller one disappears once it stops
  // mattering: "1h 30m 28s ago" wrapped onto four lines in a table column and
  // set the height of every row beside it.
  it('never spends more than two units', () => {
    expect(fmtRelative('2026-07-17T10:29:32Z', now)).toBe('1h 30m ago')
    expect(fmtRelative('2026-07-17T11:00:00Z', now)).toBe('1h ago')
    expect(fmtRelative('2026-07-17T11:58:00Z', now)).toBe('2m ago')
    expect(fmtRelative('2026-07-15T10:00:00Z', now)).toBe('2d 2h ago')
    expect(fmtRelative('2026-07-15T12:00:00Z', now)).toBe('2d ago')
  })
  it('formats future timestamps as in', () => {
    expect(fmtRelative('2026-07-17T12:00:22Z', now)).toBe('in 22s')
  })
  it('treats sub-second differences as now', () => {
    expect(fmtRelative('2026-07-17T12:00:00.4Z', now)).toBe('now')
  })
})

describe('fmtInterval', () => {
  it('humanizes minutes', () => {
    expect(fmtInterval(60)).toBe('every minute')
    expect(fmtInterval(900)).toBe('every 15m')
  })
  it('humanizes hours', () => {
    expect(fmtInterval(3600)).toBe('every hour')
    expect(fmtInterval(7200)).toBe('every 2h')
  })
  it('falls back to seconds', () => {
    expect(fmtInterval(90)).toBe('every 90s')
  })
})

describe('send tolerates empty success bodies', () => {
  it('resolves on 200 with no body (the /test endpoints)', async () => {
    const orig = globalThis.fetch
    globalThis.fetch = (async () => new Response('', { status: 200 })) as typeof fetch
    try {
      await expect(
        testIndexer({ name: 'x', url: 'http://idx', protocol: 'usenet' }),
      ).resolves.toBeUndefined()
    } finally {
      globalThis.fetch = orig
    }
  })

  it('still surfaces server error messages from JSON bodies', async () => {
    const orig = globalThis.fetch
    globalThis.fetch = (async () =>
      new Response(JSON.stringify({ message: 'indexer unreachable' }), {
        status: 400,
        headers: { 'Content-Type': 'application/json' },
      })) as typeof fetch
    try {
      await expect(
        testIndexer({ name: 'x', url: 'http://idx', protocol: 'usenet' }),
      ).rejects.toThrow('indexer unreachable')
    } finally {
      globalThis.fetch = orig
    }
  })

  it('still parses real JSON success bodies', async () => {
    const orig = globalThis.fetch
    globalThis.fetch = (async () =>
      new Response(JSON.stringify({ id: 7, name: 'x', url: 'http://idx', protocol: 'usenet' }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' },
      })) as typeof fetch
    try {
      const created = await addIndexer({ name: 'x', url: 'http://idx', protocol: 'usenet' })
      expect(created.id).toBe(7)
    } finally {
      globalThis.fetch = orig
    }
  })
})

describe('composeHostPort', () => {
  it('appends the port to a bare host', () => {
    expect(composeHostPort('192.168.4.7', '6789')).toBe('192.168.4.7:6789')
  })
  it('respects an existing port', () => {
    expect(composeHostPort('192.168.4.7:9999', '6789')).toBe('192.168.4.7:9999')
    expect(composeHostPort('http://x.local:8080', '6789')).toBe('http://x.local:8080')
  })
  it('keeps schemes and paths intact', () => {
    expect(composeHostPort('http://nzbget.local', '6789')).toBe('http://nzbget.local:6789')
    expect(composeHostPort('https://box.example/sab', '8080')).toBe('https://box.example:8080/sab')
  })
  it('passes through when host or port is empty', () => {
    expect(composeHostPort('', '6789')).toBe('')
    expect(composeHostPort('192.168.4.7', '')).toBe('192.168.4.7')
  })
})

describe('getDiscoverItems', () => {
  // A list id goes into a query string. The ids we ship are slugs, but the
  // catalogue comes from the server, so encoding it is the difference
  // between a provider being free to name its rows and a broken URL.
  it('encodes the list id and always sends a page', async () => {
    const orig = globalThis.fetch
    const seen: string[] = []
    globalThis.fetch = (async (url: string) => {
      seen.push(url)
      return new Response('[]', { status: 200, headers: { 'Content-Type': 'application/json' } })
    }) as unknown as typeof fetch
    try {
      await getDiscoverItems('tmdb-trending-movies')
      await getDiscoverItems('weird id&page=99', 3)
      expect(seen[0]).toBe('/api/v1/discover/items?list=tmdb-trending-movies&page=1')
      expect(seen[1]).toBe('/api/v1/discover/items?list=weird%20id%26page%3D99&page=3')
    } finally {
      globalThis.fetch = orig
    }
  })
})

describe('indexer search test', () => {
  it('sends the unsaved config with the query, and the saved one by id', async () => {
    const orig = globalThis.fetch
    const seen: { url: string; body: unknown }[] = []
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      seen.push({ url, body: JSON.parse(String(init?.body)) })
      return new Response(JSON.stringify({ query: 'x', count: 0, releases: [], durationMs: 3 }), {
        status: 200, headers: { 'Content-Type': 'application/json' },
      })
    }) as unknown as typeof fetch
    try {
      const indexer = { name: 'x', url: 'http://idx', protocol: 'usenet' as const }
      const result = await testIndexerSearch(indexer, 'dune')
      expect(result.count).toBe(0)
      await testIndexerSearchById(7, '')
      expect(seen).toEqual([
        { url: '/api/v1/indexers/search-test', body: { indexer, query: 'dune' } },
        { url: '/api/v1/indexers/7/search-test', body: { query: '' } },
      ])
    } finally {
      globalThis.fetch = orig
    }
  })
})

describe('book edition release search', () => {
  it('scopes interactive search to the selected edition copy', async () => {
    const orig = globalThis.fetch
    const seen: string[] = []
    globalThis.fetch = (async (url: string) => {
      seen.push(url)
      return new Response('[]', { status: 200, headers: { 'Content-Type': 'application/json' } })
    }) as unknown as typeof fetch
    try {
      await searchReleases(42, undefined, undefined, 9)
      expect(seen).toEqual(['/api/v1/library/42/releases?copyId=9'])
    } finally {
      globalThis.fetch = orig
    }
  })
})

describe('pipelineTile', () => {
  it('says no data yet rather than a zero when nothing has finished', () => {
    const t = pipelineTile({ kind: 'failure_to_next_grab', samples: 0, waiting: 0 })
    expect(t.value).toBe('no data yet')
    expect(t.detail).toBe('none waiting')
  })

  it('shows p50 and p95 with the sample count and the waiting count', () => {
    const t = pipelineTile({
      kind: 'runner_done_to_import',
      samples: 12,
      waiting: 1,
      p50Seconds: 42,
      p95Seconds: 3661,
    })
    expect(t.title).toBe('Download done to imported')
    expect(t.value).toBe('p50 42s · p95 1h 1m 1s')
    expect(t.detail).toBe('12 in last 24 h · 1 waiting')
  })
})

describe('resolvePublicationFile', () => {
  it('posts the file and the decision to the publication resolve route', async () => {
    const orig = globalThis.fetch
    const calls: { url: string; init?: RequestInit }[] = []
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, init })
      return new Response(null, { status: 204 })
    }) as typeof fetch
    try {
      await expect(resolvePublicationFile(7, 3, 'Season 01/x.mkv', 'discard')).resolves.toBeUndefined()
    } finally {
      globalThis.fetch = orig
    }
    expect(calls).toHaveLength(1)
    expect(calls[0].url).toContain('/queue/7/publications/3/files/resolve')
    expect(calls[0].init?.method).toBe('POST')
    expect(JSON.parse(String(calls[0].init?.body))).toEqual({ path: 'Season 01/x.mkv', action: 'discard' })
  })
})

describe('publicationHoldText', () => {
  it('says nothing for a publication that is not held', () => {
    expect(publicationHoldText({ held: false, heldReason: 'x' })).toBeNull()
  })
  it('says why and for how long a held publication waits', () => {
    const now = new Date('2026-11-11T12:00:00Z')
    expect(publicationHoldText({ held: true, heldReason: 'library full', heldSince: '2026-11-11T11:15:00Z' }, now)).toBe('Held 45 min: library full')
    expect(publicationHoldText({ held: true, heldReason: 'storage changed', heldSince: '2026-11-11T02:00:00Z' }, now)).toBe('Held 10 h: storage changed')
    expect(publicationHoldText({ held: true }, now)).toBe('Held: the environment cannot take it now')
  })
})

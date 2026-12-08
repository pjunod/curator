import type { AutoSearchResult, AutoSearchTarget } from './types'
import { fmtNextTry } from './itemStatus'

// Kept in step with web/src/autosearch.ts: the same result must read the
// same way on the phone as in the browser.
//
// describeAutoSearch turns an auto-search result into the one sentence the
// person who pressed the button actually wants.
//
// The old banner said "Searching in the background — grabs appear under
// Activity" every single time, because the endpoint returned 202 and had
// nothing else to say. That sentence is true of a search that grabbed a
// remux, a search that turned down everything it found, and a search that
// never ran — which is how a bug that made auto search a no-op for an item
// went unnoticed. The whole point of this function is that those three now
// read differently.
//
// The funnel is what makes the difference diagnosable: releases seen →
// releases that matched this target → releases the profile would accept.
// Whichever step went to zero first is the answer.
export function describeAutoSearch(res: AutoSearchResult, now: Date = new Date(), formatTime: (ms: number) => string = (ms) => fmtNextTry(ms, now)): string {
  const queued = res.targets.filter(t => t.skipped === 'queued')
  // A season whose comparison just completed with nothing new to want is not
  // compared again; saying "queued" for it would be a button that lies.
  const compared = res.targets.filter(t => t.skipped === 'compared_recently')
  const repeat = compared.length ? ` ${compared.length} other season comparison${compared.length === 1 ? ' was' : 's were'} completed too recently to repeat.` : ''
  // An unticked season with aired episodes missing: the server reports it so
  // the answer names the season instead of "no eligible targets".
  const unticked = res.targets.filter(t => t.skipped === 'unmonitored' && t.wantableId.startsWith('season:'))
  const untickedNote = unticked.length
    ? ` ${unticked.map(t => t.label).join(', ')} ${unticked.length === 1 ? 'has' : 'have'} aired episodes missing but ${unticked.length === 1 ? 'is' : 'are'} not monitored — turn the season on under Seasons, then Auto search again.`
    : ''
  if (queued.length) {
    const fresh = queued.filter(t => !t.alreadyOpen)
    const open = queued.filter(t => t.alreadyOpen)
    const parts = [...(fresh.length ? [queuedSentence(fresh)] : []), ...open.map(t => alreadyOpenSentence(t, formatTime))]
    return `${parts.join(' ')}${repeat}${untickedNote}`
  }
  if (unticked.length && unticked.length === res.targets.length) return `Not searched.${untickedNote}`
  if (compared.length && compared.length + unticked.length === res.targets.length) {
    if (unticked.length) return `Not searched — the monitored seasons were compared moments ago.${untickedNote}`
    return 'Not searched again: this was searched moments ago and nothing has changed. Try again in ten minutes, or use Interactive search.'
  }
  if (res.grabbed > 0) {
    const got = res.targets.filter((t) => t.grabbed)
    const only = got.length === 1 ? got[0] : undefined
    if (only) return `Grabbed ${only.grabbed} — it's in Activity now.`
    return `Grabbed ${res.grabbed} releases — they're in Activity now.`
  }

  const errored = res.targets.filter((t) => t.error)
  const firstError = errored[0]
  if (firstError) {
    return `✕ ${firstError.label}: ${firstError.error}`
  }

  if (res.targets.length === 0) {
    return 'No eligible targets to search. Check monitoring selections and air dates; selected episodes may already meet the quality target.'
  }

  const searched = res.targets.filter((t) => !t.skipped)
  if (searched.length === 0) {
    // Every target was skipped. Which reason is the useful part: one of them
    // means "turn monitoring on", the other means "wait, it's already going".
    const unmonitored = res.targets.filter((t) => t.skipped === 'unmonitored')
    if (unmonitored.length === res.targets.length) {
      return res.targets.length === 1
        ? 'Not searched — this is not monitored. Turn monitoring on and try again.'
        : `Not searched — none of the ${res.targets.length} targets are monitored.`
    }
    const downloading = res.targets.filter((t) => t.skipped === 'downloading')
    if (downloading.length === res.targets.length) {
      return 'Not searched — a download for this is already in progress. See Activity.'
    }
    return `Not searched: ${unmonitored.length} not monitored, ${downloading.length} already downloading.`
  }

  const seen = sum(searched, (t) => t.seen)
  const matched = sum(searched, (t) => t.matched)
  const accepted = sum(searched, (t) => t.accepted)
  const skipped = res.targets.length - searched.length
  const unasked = incomplete(searched, now)
  const partial = unasked.length > 0 ? ` Not every indexer was searched — ${unasked.join('; ')}.` : ''
  const tail = partial + (skipped > 0 ? ` (${skipped} other target(s) skipped.)` : '')

  if (seen === 0) {
    // Nothing seen while an indexer could not be searched is not "there are
    // no releases". Saying so sent someone to interactive search, which
    // listed 138 of them: the request allowance had refused every automatic
    // query before it was sent.
    if (unasked.length > 0) {
      return `Nothing found for ${label(searched)} yet, but that is not a "no" — not every indexer could be searched: ${unasked.join('; ')}.${skipped > 0 ? ` (${skipped} other target(s) skipped.)` : ''}`
    }
    return `No releases came back from any indexer for ${label(searched)}.${tail}`
  }
  if (matched === 0) {
    return `Saw ${seen} release(s), but none of them were ${label(searched)}.${tail}`
  }
  if (accepted === 0) {
    return `Found ${matched} matching release(s); the quality profile turned every one down. Interactive search shows why.${tail}`
  }
  // Accepted something and still grabbed nothing: the grab itself failed and
  // did not surface as an error. Rare, but silence here is what we're fixing.
  return `Accepted ${accepted} release(s) but grabbed none — check the logs.${tail}`
}

// incomplete gathers the distinct "indexer: reason" lines across targets and
// renders any "retry at <UTC timestamp>" in the reader's own clock.
function incomplete(ts: AutoSearchTarget[], now: Date): string[] {
  const lines = new Set<string>()
  for (const t of ts) for (const line of t.incomplete ?? []) lines.add(line)
  return [...lines].map((line) =>
    line.replace(/retry at (\d{4}-\d{2}-\d{2}T[\d:.]+Z)/, (whole, at: string) => {
      const when = new Date(at)
      if (Number.isNaN(when.getTime())) return whole
      const time = when.toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' })
      // An allowance can free up as much as a day out; a bare clock time
      // would then read as already past.
      const sameDay = when.toDateString() === now.toDateString()
      return `retry after ${sameDay ? time : `${when.toLocaleDateString([], { weekday: 'short' })} ${time}`}`
    }),
  )
}

function sum(ts: AutoSearchTarget[], f: (t: AutoSearchTarget) => number): number {
  return ts.reduce((n, t) => n + f(t), 0)
}

// label names what was searched: the target itself when there is one, a count
// when there are several.
function label(ts: AutoSearchTarget[]): string {
  const only = ts.length === 1 ? ts[0] : undefined
  return only ? only.label : `any of the ${ts.length} targets searched`
}

// seasonLabel names a season from its open search ("Season 4", "Specials"),
// falling back to the target's own label when the server sent no search.
function seasonLabel(t: AutoSearchTarget): string {
  if (!t.search) return t.label
  return t.search.season === 0 ? 'Specials' : `Season ${t.search.season}`
}

function queuedSentence(fresh: AutoSearchTarget[]): string {
  const only = fresh.length === 1 ? fresh[0] : undefined
  if (only) return `Queued the ${seasonLabel(only)} search. Follow it under Where it stands, or in Activity → Searches.`
  return `Queued ${fresh.length} season searches. Follow them under Where it stands, or in Activity → Searches.`
}

function alreadyOpenSentence(t: AutoSearchTarget, formatTime: (ms: number) => string): string {
  const name = seasonLabel(t)
  const s = t.search
  if (!s) return `${name} is already being searched.`
  if (s.state === 'comparing') return `${name} is already being searched — comparing releases now.`
  if (s.state === 'queued') return `${name} is already being searched${s.position ? ` — #${s.position} in line` : ' — in line'}.`
  return `${name} is already being searched. It's ${s.detail}${s.nextAt ? `, next try ${formatTime(s.nextAt)}` : ''}.`
}

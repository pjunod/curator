// The years a series aired, for the item page title: "2016 – present",
// "2014 – 2019", or a single year.
//
// Pure presentation over facts the detail response already carries (`year`,
// `releaseDate`, `status`, `ended`, each episode's `airDate`), so it lives in
// the browser beside the other date helpers and is tested against a pinned
// "today". Nothing here touches React or the network.
import type { MediaItemDetail } from './api'

export type AiredYearsInput = Pick<MediaItemDetail, 'kind' | 'year' | 'releaseDate' | 'status' | 'ended' | 'seasons'>

/** airedYears renders the title's year label. `today` is a local
 *  YYYY-MM-DD (calendar.ts `iso`); ISO dates compare as strings.
 *
 *  - Movies and books, an unknown start, or a series that has not premiered
 *    yet: the plain year (or '' when there is none).
 *  - Ended: from the first year to the year of the last regular episode that
 *    has already aired. Specials never move it, and neither does a far-future
 *    placeholder date. One year when both ends agree.
 *  - Still airing: "– present", but only on positive evidence — a known
 *    status that is not ended. An empty status (a manual entry, a provider
 *    that said nothing) shows the start year alone rather than a claim. */
export function airedYears(item: AiredYearsInput, today: string): string {
  const regular: string[] = []
  for (const season of item.kind === 'series' ? item.seasons ?? [] : []) {
    if (season.number <= 0) continue
    for (const e of season.episodes) if (validDate(e.airDate)) regular.push(e.airDate)
  }
  regular.sort()

  const from = item.year > 0 ? item.year : regular.length > 0 ? yearOf(regular[0]) : 0
  if (from <= 0) return ''
  if (item.kind !== 'series') return String(from)

  const premiere = validDate(item.releaseDate) ? item.releaseDate : regular[0]
  if (premiere && premiere > today) return String(from)

  if (item.ended) {
    const aired = regular.filter((d) => d <= today)
    const to = aired.length > 0 ? yearOf(aired[aired.length - 1]) : from
    return to > from ? `${from} – ${to}` : String(from)
  }
  // Older servers and test fixtures can omit status entirely.
  return (item.status ?? '').trim() !== '' ? `${from} – present` : String(from)
}

function validDate(s: string | undefined): s is string {
  return typeof s === 'string' && /^\d{4}-\d{2}-\d{2}/.test(s)
}

function yearOf(s: string): number {
  return Number(s.slice(0, 4))
}

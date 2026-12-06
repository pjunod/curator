import { useEffect, useState } from 'react'

// The one breakpoint: below this the app wears its phone shell (bottom
// tabs + More sheet) and pages swap their cramped layouts (calendar grid
// → agenda). Keep in step with the @media rules in styles.css.
export const MOBILE_QUERY = '(max-width: 767px)'

export function useIsMobile(): boolean {
  const [mobile, setMobile] = useState(() =>
    typeof window !== 'undefined' ? window.matchMedia(MOBILE_QUERY).matches : false,
  )
  useEffect(() => {
    const mq = window.matchMedia(MOBILE_QUERY)
    const onChange = (e: MediaQueryListEvent) => setMobile(e.matches)
    mq.addEventListener('change', onChange)
    return () => mq.removeEventListener('change', onChange)
  }, [])
  return mobile
}

// Marquee puts its bottom bar under 840px (docs/MARQUEE_DESIGN_CONTRACT.md
// §4), above the 768px phone breakpoint every other layout uses. Keep in step
// with the @media rules in marquee.css.
export const MARQUEE_PHONE_QUERY = '(max-width: 839px)'

const marqueeCompact = () =>
  typeof window !== 'undefined' &&
  document.documentElement.dataset.layout === 'marquee' &&
  window.matchMedia(MARQUEE_PHONE_QUERY).matches

/**
 * Which navigation container the app shell wears: the phone shell below the
 * phone breakpoint, and for the Marquee layout also between 768 and 839px.
 * Pages keep using useIsMobile for their own content; only the shell moves.
 */
export function usePhoneShell(): boolean {
  const mobile = useIsMobile()
  const [compact, setCompact] = useState(marqueeCompact)
  useEffect(() => {
    const update = () => setCompact(marqueeCompact())
    const mq = window.matchMedia(MARQUEE_PHONE_QUERY)
    mq.addEventListener('change', update)
    // The layout is a root attribute the display picker changes in place.
    const layout = typeof MutationObserver === 'undefined' ? undefined : new MutationObserver(update)
    layout?.observe(document.documentElement, { attributes: true, attributeFilter: ['data-layout'] })
    update()
    return () => {
      mq.removeEventListener('change', update)
      layout?.disconnect()
    }
  }, [])
  return mobile || compact
}

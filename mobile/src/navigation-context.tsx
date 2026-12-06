import { createContext, useContext, type PropsWithChildren } from 'react'

const TopNavigationContext = createContext(false)

export function TopNavigationProvider({ active, children }: PropsWithChildren<{ active: boolean }>) {
  return <TopNavigationContext.Provider value={active}>{children}</TopNavigationContext.Provider>
}

export function useTopNavigation(): boolean {
  return useContext(TopNavigationContext)
}

// The Marquee layout restyles shared components (status badges, the item
// stepper, panel and button radii) without forking screens. Outside the
// provider, which is every existing layout and every component test, it is
// off, so nothing renders differently unless Marquee is the chosen layout.
const MarqueeContext = createContext(false)

export function MarqueeProvider({ active, children }: PropsWithChildren<{ active: boolean }>) {
  return <MarqueeContext.Provider value={active}>{children}</MarqueeContext.Provider>
}

export function useMarquee(): boolean {
  return useContext(MarqueeContext)
}

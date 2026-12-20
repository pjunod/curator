import {HouseholdPrincipal} from './HouseholdPrincipal'
import {MemberPortal,HouseholdRequestsPage,AccountPage,JoinHouseholdPage} from './Household'
import { parsePreviewKey } from './metadataPreview'
import { useEffect, useState } from 'react'
import {
  Link,
  Outlet,
  RouterProvider,
  createRootRoute,
  createRoute,
  createRouter,
  redirect,
  useRouterState,
} from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { GlobalSearch } from './globalsearch'
import { useIsMobile } from './useIsMobile'
import { useViewportChromeScrollPadding } from './viewportChrome'
import { SystemPage } from './pages/System'
import { LibraryPage } from './pages/Library'
import { AddMediaPage } from './pages/AddMedia'
import { DiscoverPage } from './pages/Discover'
import { MediaDetailPage } from './pages/MediaDetail'
import { SettingsPage } from './pages/Settings'
import { AccessPage } from './pages/Access'
import { ActivityPage } from './pages/Activity'
import { CalendarPage } from './pages/Calendar'
import type { CalendarSearch } from './pages/Calendar'
import { LoginPage } from './pages/Login'
import { WantedPage } from './pages/Wanted'
import { BingesPage, BingeRequestsBadge } from './pages/Binges'
import type { MediaKind } from './api'
import { getHealth, getStatus, getSignInInfo, getCurrentAccount } from './api'
import {
  LAYOUTS,
  PALETTES,
  applyDisplaySettings,
  loadDisplaySettings,
  saveDisplaySettings,
  type Appearance,
  type DisplaySettings,
  type LayoutId,
  type PaletteId,
} from './display'

function DisplayPicker() {
  const [settings, setSettings] = useState<DisplaySettings>(loadDisplaySettings)
  const update = (change: Partial<DisplaySettings>) => {
    const next = { ...settings, ...change }
    setSettings(next)
    saveDisplaySettings(next)
  }

  useEffect(() => {
    applyDisplaySettings(settings)
    if (settings.appearance !== 'auto') return
    const media = window.matchMedia('(prefers-color-scheme: light)')
    const changed = () => applyDisplaySettings(settings)
    media.addEventListener('change', changed)
    return () => media.removeEventListener('change', changed)
  }, [settings])

  const palette = PALETTES.find((candidate) => candidate.id === settings.palette)
  return (
    <details className="display-settings">
      <summary>Display</summary>
      <div className="display-menu">
        <label>
          <span>Layout</span>
          <select value={settings.layout} onChange={(event) => update({ layout: event.target.value as LayoutId })}>
            {LAYOUTS.map((layout) => <option key={layout.id} value={layout.id}>{layout.name}</option>)}
          </select>
        </label>
        <label>
          <span>Color scheme</span>
          <select value={settings.palette} onChange={(event) => update({ palette: event.target.value as PaletteId })}>
            {PALETTES.map((candidate) => <option key={candidate.id} value={candidate.id}>{candidate.name}</option>)}
          </select>
        </label>
        <label>
          <span>Appearance</span>
          <select value={settings.appearance} onChange={(event) => update({ appearance: event.target.value as Appearance })}>
            <option value="auto">Auto (system)</option>
            <option value="light">Light</option>
            <option value="dark">Dark</option>
          </select>
        </label>
        {palette?.darkOnly && <p>{palette.name} is a midnight-only scheme and stays dark.</p>}
      </div>
    </details>
  )
}

// MobileShell: the phone chrome — top bar, bottom tab bar, and a More
// sheet holding everything the desktop sidebar carries.
function MobileShell(props: { overall: string; version: string; children: React.ReactNode }) {
  const [sheet, setSheet] = useState(false)
  // Any navigation closes the sheet.
  const path = useRouterState({ select: (s) => s.location.pathname })
  const [lastPath, setLastPath] = useState(path)
  if (path !== lastPath) {
    setLastPath(path)
    if (sheet) setSheet(false)
  }

  const tab = (to: string, label: string, exact = false) => (
    <Link
      to={to}
      activeOptions={{ exact }}
      activeProps={{ className: 'active' }}
      className="mobile-tab"
    >
      {label}
    </Link>
  )

  return (
    <div className="app-mobile">
      <header className="mobile-top">
        <div className="wordmark">
          noirr<span>_</span><small>curator</small>
        </div>
      </header>
      <main className="content mobile-content">{props.children}</main>

      <nav className="mobile-tabs" aria-label="Primary">
        {tab('/', 'Library', true)}
        {tab('/wanted', 'Wanted')}
        {tab('/discover', 'Discover')}
        {tab('/activity', 'Activity')}
        <button
          className={`mobile-tab${sheet ? ' active' : ''}`}
          aria-label="More"
          aria-expanded={sheet}
          onClick={() => setSheet(!sheet)}
        >
          More
          {props.overall !== 'ok' && <span className={`dot dot-${props.overall}`} aria-label={props.overall} />}
        </button>
      </nav>

      {sheet && (
        <>
          <div className="sheet-backdrop" onClick={() => setSheet(false)} />
          <div className="more-sheet" role="dialog" aria-label="More">
            <GlobalSearch />
            <nav className="sheet-nav"><Link to="/requests">Requests<BingeRequestsBadge /></Link><Link to="/account">Account</Link>
              <Link to="/calendar" activeProps={{ className: 'active' }}>Calendar</Link>
              <Link to="/binges" activeProps={{ className: 'active' }}>Binges</Link>
              <Link to="/system" activeProps={{ className: 'active' }}>
                System
                {props.overall !== 'ok' && <span className={`dot dot-${props.overall}`} aria-label={props.overall} />}
              </Link>
              <Link to="/settings" activeProps={{ className: 'active' }}>
                Settings
              </Link>
              <Link to="/access" activeProps={{ className: 'active' }}>
                Access
              </Link>
              <Link to="/add" activeProps={{ className: 'active' }}>
                + Add media
              </Link>
            </nav>
            <DisplayPicker />
            <div className="muted sheet-foot">v{props.version} · movies · TV · books</div>
          </div>
        </>
      )}
    </div>
  )
}

function Layout(){
 const path=useRouterState({select:s=>s.location.pathname})
 const publicPage=path==='/login'||path==='/join'
 const info=useQuery({queryKey:['sign-in-info'],queryFn:getSignInInfo,enabled:!publicPage,retry:false,refetchInterval:30000})
 const account=useQuery({queryKey:['account'],queryFn:getCurrentAccount,enabled:!publicPage&&info.isSuccess,retry:false,refetchInterval:15000})
 if(publicPage)return <main className="household-shell"><Outlet/></main>
 if(info.isPending||info.data?.required&&account.isPending)return <main className="household-shell" role="status">Checking account access…</main>
 if(info.error||account.error)return <main className="household-shell"><p role="alert">Account access could not be checked.</p><button onClick={()=>{void info.refetch();void account.refetch()}}>Try again</button><Link to="/login">Sign in with a local Curator account</Link></main>
 if(info.data?.required&&!account.data)return <main className="household-shell"><LoginPage/></main>
 const principal=account.data?`${account.data.account.id}:${account.data.method}:${account.data.accessRole}`:'open'
 return <HouseholdPrincipal.Provider key={principal} value={principal}>{account.data&&account.data.accessRole!=='owner'?<MemberPortal identity={account.data}/>:<OwnerLayout/>}</HouseholdPrincipal.Provider>
}
function OwnerLayout() {
  const status = useQuery({ queryKey: ['status'], queryFn: getStatus, refetchInterval: 30_000 })
  const health = useQuery({ queryKey: ['health'], queryFn: getHealth, refetchInterval: 30_000 })
  const overall = health.data?.overall ?? 'ok'
  const isMobile = useIsMobile()
  useViewportChromeScrollPadding(isMobile ? 'phone' : 'desktop')

  if (isMobile) {
    return (
      <MobileShell overall={overall} version={status.data?.version ?? '…'}>
        <Outlet />
      </MobileShell>
    )
  }

  return (
    <div className="app">
      <aside className="sidebar">
        <div className="wordmark">
          noirr<span>_</span><small>curator</small>
        </div>
        <nav>
          <Link
            to="/"
            activeOptions={{ exact: true }}
            activeProps={{ className: 'active' }}
          >
            Library
          </Link>
          <Link to="/discover" activeProps={{ className: 'active' }}>
            Discover
          </Link>
          <Link to="/requests" activeProps={{className:'active'}}>Requests<BingeRequestsBadge /></Link>
          <Link to="/account" activeProps={{className:'active'}}>Account</Link>
          <Link to="/wanted" activeProps={{ className: 'active' }}>
            Wanted
          </Link>
          <Link to="/binges" activeProps={{ className: 'active' }}>
            Binges
          </Link>
          <Link to="/calendar" activeProps={{ className: 'active' }}>
            Calendar
          </Link>
          <Link to="/activity" activeProps={{ className: 'active' }}>
            Activity
          </Link>
          <Link to="/system" activeProps={{ className: 'active' }}>
            System
            {overall !== 'ok' && <span className={`dot dot-${overall}`} aria-label={overall} />}
          </Link>
          <Link to="/settings" activeProps={{ className: 'active' }}>
            Settings
          </Link>
          <Link to="/access" activeProps={{ className: 'active' }}>
            Access
          </Link>
        </nav>
        <GlobalSearch />
        <div className="sidebar-foot">
          <DisplayPicker />
          <div>v{status.data?.version ?? '…'}</div>
          <div className="muted">movies · TV · books</div>
        </div>
      </aside>
      <main className="content">
        <Outlet />
      </main>
    </div>
  )
}

const rootRoute = createRootRoute({ component: Layout })

const libraryRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/',
  component: LibraryPage,
})

interface MediaDetailSearch {
  assignFolder?: boolean
}

const mediaDetailRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/library/$id',
  component: MediaDetailPage,
  validateSearch: (search: Record<string, unknown>): MediaDetailSearch => ({
    assignFolder: search.assignFolder === true || search.assignFolder === 'true' ? true : undefined,
  }),
})

interface AddSearch {
  mode?: 'describe'
  preview?: string
  bookType?: 'ebook' | 'audiobook'
  q?: string
  kind?: MediaKind
  /** binge: open with Binge as the series' monitoring (from the Binges page). */
  monitor?: 'binge'
}

const addRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/add',
  component: AddMediaPage,
  validateSearch: (search: Record<string, unknown>): AddSearch => ({
    mode: search.mode === 'describe' ? 'describe' : undefined,
    preview: parsePreviewKey(search.preview) ? String(search.preview) : undefined,
    bookType: search.bookType === 'ebook' || search.bookType === 'audiobook' ? search.bookType : undefined,
    q: typeof search.q === 'string' ? search.q : undefined,
    monitor: search.monitor === 'binge' ? 'binge' : undefined,
    kind:
      search.kind === 'movie' || search.kind === 'series' || search.kind === 'book'
        ? search.kind
        : undefined,
  }),
})

const discoverRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/discover',
  component: DiscoverPage,
})

const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/login',
  component: LoginPage,
})

const requestsRoute=createRoute({getParentRoute:()=>rootRoute,path:'/requests',component:HouseholdRequestsPage})
const accountRoute=createRoute({getParentRoute:()=>rootRoute,path:'/account',component:AccountPage})
const joinRoute=createRoute({getParentRoute:()=>rootRoute,path:'/join',component:JoinHouseholdPage})

const wantedRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/wanted',
  component: WantedPage,
})

const bingesRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/binges',
  component: BingesPage,
})

const calendarRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/calendar',
  component: CalendarPage,
  // Both params optional: ?view deep-links a view (and beats the stored
  // choice), ?date anchors the month shown / the day the agenda opens at.
  // Anything else is dropped rather than trusted — these end up in a Date
  // constructor and a render branch.
  validateSearch: (search: Record<string, unknown>): CalendarSearch => ({
    view: search.view === 'month' || search.view === 'agenda' ? search.view : undefined,
    date:
      typeof search.date === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(search.date)
        ? search.date
        : undefined,
  }),
})

const activityRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/activity',
  component: ActivityPage,
})

const importsRoute = createRoute({ getParentRoute: () => rootRoute, path: '/imports', beforeLoad: () => { throw redirect({ href: '/activity?scope=imports' }) } })

const systemRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/system',
  component: SystemPage,
})

const settingsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/settings',
  component: SettingsPage,
})

const accessRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: '/access',
  component: AccessPage,
})

const routeTree = rootRoute.addChildren([
  libraryRoute,
  mediaDetailRoute,
  addRoute,
  discoverRoute,
  loginRoute,
  requestsRoute,
  accountRoute,
  joinRoute,
  wantedRoute,
  bingesRoute,
  calendarRoute,
  activityRoute,
  importsRoute,
  systemRoute,
  settingsRoute,
  accessRoute,
])

export const router = createRouter({ routeTree })

declare module '@tanstack/react-router' {
  interface Register {
    router: typeof router
  }
}

export { RouterProvider }

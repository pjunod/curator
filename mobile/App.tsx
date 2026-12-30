import {HouseholdScreen} from './src/screens/HouseholdScreen'
import {useResource} from './src/useResource'
import { useEffect, useMemo, useState } from 'react'
import { ActivityIndicator, BackHandler, Pressable, ScrollView, StyleSheet, Text, useWindowDimensions, View } from 'react-native'
import { StatusBar } from 'expo-status-bar'
import { SafeAreaProvider, SafeAreaView, initialWindowMetrics } from 'react-native-safe-area-context'
import { MonarrClient } from './src/api'
import { PreferencesProvider } from './src/preferences-context'
import { usePreferences } from './src/preferences-context'
import { MarqueeProvider, TopNavigationProvider } from './src/navigation-context'
import { clearConnection, loadConnection, saveConnection } from './src/storage'
import { useTheme } from './src/theme'
import type { Connection, ReleaseSearchScope, SystemStatus } from './src/types'
import { ConnectScreen } from './src/screens/ConnectScreen'
import { LibraryScreen } from './src/screens/LibraryScreen'
import { DiscoverScreen } from './src/screens/DiscoverScreen'
import { WantedScreen } from './src/screens/WantedScreen'
import { ActivityScreen } from './src/screens/ActivityScreen'
import { MoreScreen } from './src/screens/MoreScreen'
import { MediaDetailScreen } from './src/screens/MediaDetailScreen'
import { CalendarScreen } from './src/screens/CalendarScreen'
import { ReleaseSearchScreen } from './src/screens/ReleaseSearchScreen'

type Tab = 'library' | 'discover' | 'wanted' | 'activity' | 'more'
type Overlay = { name:'household';tab:'requests'|'account' } | { name: 'detail'; id: number; assignFolder?: boolean } | { name: 'calendar' } | { name: 'releases'; id: number; scope: ReleaseSearchScope }

export default function App() {
  return (
    <PreferencesProvider>
      <SafeAreaProvider initialMetrics={initialWindowMetrics}>
        <MonarrApp />
      </SafeAreaProvider>
    </PreferencesProvider>
  )
}

function MonarrApp() {
  const theme = useTheme()
  const { layout } = usePreferences()
  const { width } = useWindowDimensions()
  const [booting, setBooting] = useState(true)
  const [connection, setConnection] = useState<Connection | null>(null)
  const [tab, setTab] = useState<Tab>('library')
  const [overlay, setOverlay] = useState<Overlay | null>(null)
  const [libraryVersion, setLibraryVersion] = useState(0)
  const client = useMemo(() => (connection ? new MonarrClient(connection) : null), [connection])
  const account=useResource(()=>client&&connection?.sessionToken?client.getCurrentAccount():Promise.resolve(null),[client,connection?.sessionToken])

  useEffect(() => {
    void loadConnection().then((saved) => {
      setConnection(saved)
      setBooting(false)
    })
  }, [])

  useEffect(() => {
    if (!overlay) return
    const subscription = BackHandler.addEventListener('hardwareBackPress', () => {
      // Interactive search sits on top of the detail page it came from, so
      // Back returns there rather than dropping straight to the tab.
      setOverlay(overlay.name === 'releases' ? { name: 'detail', id: overlay.id } : null)
      return true
    })
    return () => subscription.remove()
  }, [overlay])

  const connected = async (next: Connection, _status?: SystemStatus) => {
    const saved = await saveConnection(next)
    setConnection(saved)
    setTab('library')
  }

  const disconnect = async () => {
    await clearConnection()
    setOverlay(null)
    setConnection(null)
  }

  const openMedia = (id: number, options?: { assignFolder?: boolean }) => setOverlay({ name: 'detail', id, assignFolder: options?.assignFolder })
  const openReleases = (id: number, scope: ReleaseSearchScope) => setOverlay({ name: 'releases', id, scope })

  if (booting) {
    return (
      <View style={[styles.boot, { backgroundColor: theme.bg }]}>
        <StatusBar style={theme.dark ? 'light' : 'dark'} />
        <ActivityIndicator size="large" color={theme.accent} />
      </View>
    )
  }
  if (!connection || !client) {
    return (
      <>
        <StatusBar style={theme.dark ? 'light' : 'dark'} />
        <ConnectScreen initial={connection} onConnected={connected} />
      </>
    )
  }

  if(connection.sessionToken&&account.loading)return <View style={[styles.boot,{backgroundColor:theme.bg}]}><ActivityIndicator color={theme.accent}/><Text style={{color:theme.muted}}>Checking account access…</Text></View>
  if(connection.sessionToken&&(!account.data||account.error))return <SafeAreaView style={[styles.app,{backgroundColor:theme.bg}]}><Text style={{color:theme.text,padding:24}}>{account.error||'Sign in again to your Curator account.'}</Text><ButtonForSession onPress={()=>void disconnect()}/></SafeAreaView>
  const marquee = layout === 'marquee'
  if (account.data && account.data.accessRole !== 'owner') {
    return (
      <MarqueeProvider active={marquee}>
        <HouseholdScreen client={client} identity={account.data} onSignOut={()=>void disconnect()} onAccountChanged={()=>void account.refresh()}/>
      </MarqueeProvider>
    )
  }

  let content
  if(overlay?.name==='household'&&account.data){
    content=<HouseholdScreen client={client} identity={account.data} initial={overlay.tab} onBack={()=>setOverlay(null)} onSignOut={()=>void disconnect()} onAccountChanged={()=>void account.refresh()}/>
  } else if (overlay?.name === 'detail') {
    content = <MediaDetailScreen client={client} id={overlay.id} assignFolder={overlay.assignFolder} onBack={() => setOverlay(null)} onInteractiveSearch={(scope) => openReleases(overlay.id, scope)} onOpenActivity={() => { setOverlay(null); setTab('activity') }} />
  } else if (overlay?.name === 'releases') {
    content = <ReleaseSearchScreen client={client} id={overlay.id} initialScope={overlay.scope} onBack={() => openMedia(overlay.id)} />
  } else if (overlay?.name === 'calendar') {
    content = <CalendarScreen client={client} onBack={() => setOverlay(null)} onOpen={openMedia} />
  } else if (tab === 'library') {
    content = <LibraryScreen client={client} refreshKey={libraryVersion} onOpen={openMedia} />
  } else if (tab === 'discover') {
    content = <DiscoverScreen client={client} onAdded={(id) => { setLibraryVersion((value) => value + 1); openMedia(id) }} />
  } else if (tab === 'wanted') {
    content = <WantedScreen client={client} onOpen={openMedia} />
  } else if (tab === 'activity') {
    content = <ActivityScreen client={client} onOpen={openMedia} />
  } else {
    content = <MoreScreen onHousehold={account.data?.accessRole==='owner'?tab=>setOverlay({name:'household',tab}):undefined} client={client} connection={connection} onCalendar={() => setOverlay({ name: 'calendar' })} onDisconnect={() => void disconnect()} />
  }

  const screen = (
    <MarqueeProvider active={marquee}>
      <TopNavigationProvider active={!overlay && layout === 'theater'}>
        <View style={styles.content}>{content}</View>
      </TopNavigationProvider>
    </MarqueeProvider>
  )
  // Plex and Marquee share the wide-screen path: a side rail from 720 pt.
  const showPlexRail = !overlay && (layout === 'plex' || marquee) && width >= 720

  return (
    <View style={[styles.app, { backgroundColor: theme.bg }]}>
      <StatusBar style={theme.dark ? 'light' : 'dark'} />
      {showPlexRail ? (
        <View style={styles.plexShell}>
          <NavigationBar variant={marquee ? 'marqueeRail' : 'rail'} selected={tab} onSelect={setTab} />
          {screen}
        </View>
      ) : (
        <>
          {!overlay && layout === 'theater' ? <NavigationBar variant="theater" selected={tab} onSelect={setTab} /> : null}
          {screen}
          {!overlay && layout !== 'theater' ? (
            <NavigationBar variant={marquee ? 'marquee' : layout === 'plex' ? 'plex' : 'classic'} selected={tab} onSelect={setTab} />
          ) : null}
        </>
      )}
    </View>
  )
}

type NavigationVariant = 'classic' | 'plex' | 'rail' | 'theater' | 'marquee' | 'marqueeRail'

function NavigationBar({ variant, selected, onSelect }: { variant: NavigationVariant; selected: Tab; onSelect: (tab: Tab) => void }) {
  const theme = useTheme()
  const tabs: { id: Tab; glyph: string; label: string }[] = [
    { id: 'library', glyph: '▦', label: 'Library' },
    { id: 'discover', glyph: '✦', label: 'Discover' },
    { id: 'wanted', glyph: '⌕', label: 'Wanted' },
    { id: 'activity', glyph: '↓', label: 'Activity' },
    { id: 'more', glyph: '•••', label: 'More' },
  ]
  if (variant === 'marquee' || variant === 'marqueeRail') {
    return <MarqueeNavigation rail={variant === 'marqueeRail'} tabs={tabs} selected={selected} onSelect={onSelect} />
  }
  const buttons = tabs.map((item) => {
    const active = item.id === selected
    const rail = variant === 'rail'
    const theater = variant === 'theater'
    const plex = variant === 'plex'
    return (
      <Pressable
        key={item.id}
        accessibilityRole="tab"
        accessibilityState={{ selected: active }}
        onPress={() => onSelect(item.id)}
        style={[
          rail ? styles.railTab : theater ? styles.theaterTab : styles.tab,
          plex && styles.plexTab,
          active && (rail ? styles.railTabActive : theater ? styles.theaterTabActive : plex ? styles.plexTabActive : undefined),
          active && (rail || theater || plex) ? { backgroundColor: theme.accentSoft } : undefined,
        ]}
      >
        {!theater ? <Text style={[rail ? styles.railGlyph : styles.tabGlyph, { color: active ? theme.accent : theme.muted }]}>{item.glyph}</Text> : null}
        <Text style={[rail ? styles.railLabel : theater ? styles.theaterLabel : styles.tabLabel, { color: active ? theme.accent : theme.muted }]}>{item.label}</Text>
      </Pressable>
    )
  })

  if (variant === 'rail') {
    return (
      <SafeAreaView edges={['top', 'bottom', 'left']} style={[styles.railSafe, { backgroundColor: theme.raised, borderRightColor: theme.border }]}>
        <View style={styles.railTabs}>{buttons}</View>
      </SafeAreaView>
    )
  }
  if (variant === 'theater') {
    return (
      <SafeAreaView edges={['top', 'left', 'right']} style={[styles.theaterSafe, { backgroundColor: theme.raised, borderBottomColor: theme.border }]}>
        <View accessibilityRole="tablist" style={styles.theaterTabs}>{buttons}</View>
      </SafeAreaView>
    )
  }
  return (
    <SafeAreaView edges={['bottom', 'left', 'right']} style={[styles.tabSafe, { backgroundColor: theme.raised, borderTopColor: theme.border }]}>
      <View accessibilityRole="tablist" style={styles.tabs}>{buttons}</View>
    </SafeAreaView>
  )
}

// Marquee navigation (contract §4): on phones a floating pill bar, the
// selected tab on the raised surface in the accent text colour; from 720 pt
// the same treatment on a side rail. Same destinations, same order.
function MarqueeNavigation({ rail, tabs, selected, onSelect }: {
  rail: boolean
  tabs: { id: Tab; glyph: string; label: string }[]
  selected: Tab
  onSelect: (tab: Tab) => void
}) {
  const theme = useTheme()
  const buttons = tabs.map((item) => {
    const active = item.id === selected
    const color = active ? theme.accentText : theme.muted
    return (
      <Pressable
        key={item.id}
        accessibilityRole="tab"
        accessibilityLabel={item.label}
        accessibilityState={{ selected: active }}
        onPress={() => onSelect(item.id)}
        style={[rail ? styles.railTab : styles.marqueeTab, active ? { backgroundColor: theme.hover } : undefined]}
      >
        <Text style={[rail ? styles.railGlyph : styles.tabGlyph, { color }]}>{item.glyph}</Text>
        <Text style={[rail ? styles.railLabel : styles.marqueeLabel, { color }]}>{item.label}</Text>
      </Pressable>
    )
  })
  if (rail) {
    return (
      <SafeAreaView edges={['top', 'bottom', 'left']} style={{ backgroundColor: theme.raised }}>
        {/* Keep the left safe inset outside the rail width and allow short landscape windows to scroll. */}
        <ScrollView accessibilityRole="tablist" style={[styles.railSafe, { borderRightColor: theme.border }]}
          contentContainerStyle={[styles.railTabs, { flex: 0 }]}>
          {buttons}
        </ScrollView>
      </SafeAreaView>
    )
  }
  return (
    <SafeAreaView edges={['bottom', 'left', 'right']} style={{ backgroundColor: theme.bg }}>
      <View
        accessibilityRole="tablist"
        style={[styles.marqueeBar, { backgroundColor: theme.raised, borderColor: theme.border, shadowOpacity: theme.dark ? 0.45 : 0.12 }]}
      >
        {buttons}
      </View>
    </SafeAreaView>
  )
}

const styles = StyleSheet.create({
  app: { flex: 1 },
  boot: { flex: 1, alignItems: 'center', justifyContent: 'center' },
  content: { flex: 1 },
  plexShell: { flex: 1, flexDirection: 'row' },
  tabSafe: { borderTopWidth: StyleSheet.hairlineWidth },
  tabs: { height: 58, flexDirection: 'row' },
  tab: { flex: 1, alignItems: 'center', justifyContent: 'center', gap: 1 },
  plexTab: { marginHorizontal: 3, marginVertical: 5, borderRadius: 13 },
  plexTabActive: { marginVertical: 4 },
  tabGlyph: { height: 25, fontSize: 20, lineHeight: 24, fontWeight: '600' },
  tabLabel: { fontSize: 10, fontWeight: '700' },
  railSafe: { width: 92, borderRightWidth: StyleSheet.hairlineWidth },
  railTabs: { flex: 1, paddingHorizontal: 8, paddingVertical: 12, gap: 5 },
  railTab: { minHeight: 62, borderRadius: 14, alignItems: 'center', justifyContent: 'center', gap: 3 },
  railTabActive: { minHeight: 64 },
  railGlyph: { fontSize: 21, lineHeight: 24, fontWeight: '700' },
  railLabel: { fontSize: 10, fontWeight: '800' },
  theaterSafe: { borderBottomWidth: StyleSheet.hairlineWidth },
  theaterTabs: { minHeight: 56, flexDirection: 'row', alignItems: 'center', paddingHorizontal: 8, gap: 4 },
  theaterTab: { flex: 1, minHeight: 36, borderRadius: 18, alignItems: 'center', justifyContent: 'center', paddingHorizontal: 5 },
  theaterTabActive: { minHeight: 38 },
  theaterLabel: { fontSize: 11, fontWeight: '800' },
  marqueeBar: {
    flexDirection: 'row', flexWrap: 'wrap', gap: 4, padding: 5, marginHorizontal: 12, marginTop: 6, marginBottom: 8,
    borderRadius: 999, borderWidth: StyleSheet.hairlineWidth,
    shadowColor: '#000000', shadowOffset: { width: 0, height: 4 }, shadowRadius: 12, elevation: 6,
  },
  // At 320 dp the five tabs get ~54 dp each. Wrap below the target floor.
  marqueeTab: { flex: 1, minWidth: 48, minHeight: 50, borderRadius: 999, alignItems: 'center', justifyContent: 'center', gap: 1, paddingVertical: 4 },
  marqueeLabel: { fontSize: 11, fontWeight: '600' },
})

function ButtonForSession({onPress}:{onPress:()=>void}){return <Pressable accessibilityRole="button" onPress={onPress} style={{padding:20}}><Text>Return to sign-in</Text></Pressable>}

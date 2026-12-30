import { act, create, type ReactTestRenderer } from 'react-test-renderer'
import { afterEach, expect, it, vi } from 'vitest'
import App from '../../App'
import { Button, Chip, Field, Header } from '../components/UI'
import { MoreScreen } from './MoreScreen'

const session = vi.hoisted(() => ({ role: 'member', layout: 'marquee' }))
vi.mock('react-native', () => ({
  Platform: { OS: 'android' }, useColorScheme: () => 'dark',
  useWindowDimensions: () => ({ width: 568, height: 320, scale: 2, fontScale: 2 }),
  ActivityIndicator: 'spinner', ScrollView: 'scroll', Text: 'text', TextInput: 'input',
  View: 'view', Pressable: 'pressable', StyleSheet: { create: (styles: unknown) => styles },
  BackHandler: { addEventListener: () => ({ remove: vi.fn() }) },
}))
vi.mock('react-native-safe-area-context', () => ({
  SafeAreaProvider: 'provider', SafeAreaView: 'safe', initialWindowMetrics: null,
}))
vi.mock('expo-status-bar', () => ({ StatusBar: 'status' }))
vi.mock('../storage', () => ({ loadConnection: async () => ({ sessionToken: 'local' }) }))
vi.mock('../preferences-context', () => ({
  PreferencesProvider: 'preferences',
  usePreferences: () => ({ layout: session.layout, palette: 'marquee', theme: 'auto' }),
}))
vi.mock('../api', () => ({
  MonarrClient: class {
    async getCurrentAccount() {
      return { accessRole: session.role, method: 'local', account: { displayName: 'Alex', role: session.role } }
    }
    async getHouseholdRequests() { return [] }
    async getHouseholdSeeds() { return { items: [], hasMore: false } }
  },
}))
vi.mock('./LibraryScreen', () => ({ LibraryScreen: 'library' }))
vi.mock('./MoreScreen', () => ({ MoreScreen: 'more' }))
vi.mock('./ConnectScreen', () => ({ ConnectScreen: 'connect' }))
vi.mock('./DiscoverScreen', () => ({ DiscoverScreen: 'discover' }))
vi.mock('./WantedScreen', () => ({ WantedScreen: 'wanted' }))
vi.mock('./ActivityScreen', () => ({ ActivityScreen: 'activity' }))
vi.mock('./MediaDetailScreen', () => ({ MediaDetailScreen: 'detail' }))
vi.mock('./CalendarScreen', () => ({ CalendarScreen: 'calendar' }))
vi.mock('./ReleaseSearchScreen', () => ({ ReleaseSearchScreen: 'releases' }))
Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true })

let renderer: ReactTestRenderer | undefined
afterEach(async () => {
  if (renderer) await act(async () => renderer!.unmount())
  renderer = undefined
})

it.each(['owner', 'member'])('keeps scaled Household controls in one scroll pane for the $role path in Marquee', async (role) => {
  session.role = role
  session.layout = 'marquee'
  await act(async () => { renderer = create(<App />) })
  const root = renderer!.root
  if (role === 'owner') {
    await act(async () => { root.findByProps({ accessibilityLabel: 'More' }).props.onPress() })
    await act(async () => { root.findByType(MoreScreen).props.onHousehold('requests') })
  }

  const chip = (label: string) => root.findAllByType(Chip).find(node => node.props.label === label)!
  const tabs = () => Object.assign({}, ...chip('Discover').parent!.props.style)
  const target = () => Object.assign({}, ...chip('Requests').findByType('pressable' as never).props.style)
  for (const [label, action] of [['Discover', 'Search'], ['Requests', 'Refresh requests'], ['Account', 'Save account']] as const) {
    await act(async () => { chip(label).props.onPress() })
    const panes = root.findAllByType('scroll' as never).filter(node => !node.props.horizontal)
    expect(panes).toHaveLength(1)
    const pane = panes[0]!
    expect(pane.findByType(Header).props.title).toBe('Curator')
    expect(pane.findAllByType(Chip)).toContain(chip(label))
    expect(pane.findAllByType(Button).map(node => node.props.label)).toEqual(
      expect.arrayContaining(['Sign out', action, ...(role === 'owner' ? ['Back'] : [])]),
    )
    if (label === 'Discover') {
      expect(Object.assign({}, ...chip('Movies').parent!.props.style).flexWrap).toBe('wrap')
      const search = pane.findByType(Field).findByType('input' as never)
      expect(Object.assign({}, ...search.props.style).minHeight).toBe(48)
    }
    expect(tabs().flexWrap).toBe('wrap')
    expect(target()).toMatchObject({ minHeight: 48, minWidth: 48 })
  }

  session.layout = 'classic'
  await act(async () => renderer!.update(<App />))
  expect(chip('Account').props.selected).toBe(true)
  expect(tabs().flexWrap).toBeUndefined()
  expect(target().minHeight).toBe(34)
  expect(root.findByType('scroll' as never).findAllByType(Header)).toHaveLength(0)
})

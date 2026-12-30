import type { PropsWithChildren, ReactNode } from 'react'
import {
  ActivityIndicator,
  Platform,
  Pressable,
  ScrollView,
  StyleSheet,
  Text,
  TextInput,
  type TextInputProps,
  View,
  type ViewStyle,
} from 'react-native'
import { SafeAreaView } from 'react-native-safe-area-context'
import { PUBLIC_APP_NAME, SHORT_APP_NAME } from '../branding'
import { useMarquee, useTopNavigation } from '../navigation-context'
import { badgeFill } from '../statusVocabulary'
import { useTheme, type Theme } from '../theme'

export function AppScreen({ children, scroll = false, forceTopInset = false }: PropsWithChildren<{ scroll?: boolean; forceTopInset?: boolean }>) {
  const theme = useTheme()
  const topNavigation = useTopNavigation()
  const body = scroll ? (
    <ScrollView contentContainerStyle={styles.scrollContent} keyboardShouldPersistTaps="handled">
      {children}
    </ScrollView>
  ) : (
    children
  )
  return (
    <SafeAreaView edges={forceTopInset || !topNavigation ? ['top', 'left', 'right'] : ['left', 'right']} style={[styles.screen, { backgroundColor: theme.bg }]}>
      {body}
    </SafeAreaView>
  )
}

export function Header({ title, subtitle, left, right }: { title: string; subtitle?: string; left?: ReactNode; right?: ReactNode }) {
  const theme = useTheme()
  const marquee = useMarquee()
  return (
    <View style={[styles.header, marquee && styles.marqueeHeader, { borderBottomColor: theme.border }]}>
      <View style={styles.headerSide}>{left}</View>
      <View style={styles.headerText}>
        <Text numberOfLines={1} style={[styles.headerTitle, { color: theme.text }]}>{title}</Text>
        {subtitle ? <Text numberOfLines={1} style={[styles.headerSubtitle, { color: theme.muted }]}>{subtitle}</Text> : null}
      </View>
      <View style={[styles.headerSide, styles.headerRight]}>{right}</View>
    </View>
  )
}

export function Wordmark({ size = 30 }: { size?: number }) {
  const theme = useTheme()
  const compact = size <= 20
  return (
    <Text
      accessibilityLabel={compact ? SHORT_APP_NAME : PUBLIC_APP_NAME}
      numberOfLines={1}
      style={{ color: theme.text, fontSize: size, fontWeight: '800', letterSpacing: 0.2 }}
    >
      {compact ? 'curator' : (
        <>
          noirr<Text style={{ color: theme.accent }}>_</Text>
          <Text style={{ color: theme.muted, fontSize: size * 0.72 }}> curator</Text>
        </>
      )}
    </Text>
  )
}

// Use the Pressable's own bounds so adjacent and wrapped controls never share a hit area.
function marqueeTarget() {
  const size = Platform.OS === 'android' ? 48 : 44
  return { minWidth: size, minHeight: size }
}

export function Button({
  label,
  onPress,
  disabled = false,
  secondary = false,
  compact = false,
}: {
  label: string
  onPress: () => void
  disabled?: boolean
  secondary?: boolean
  compact?: boolean
}) {
  const theme = useTheme()
  const marquee = useMarquee()
  const target = marquee && marqueeTarget()
  return (
    <Pressable
      accessibilityRole="button"
      disabled={disabled}
      onPress={onPress}
      style={({ pressed }) => [
        styles.button,
        compact && styles.buttonCompact,
        target,
        marquee && (compact ? styles.marqueeButtonCompact : styles.marqueeButton),
        {
          backgroundColor: secondary ? theme.raised : theme.accent,
          borderColor: secondary ? theme.border : theme.accent,
          opacity: disabled ? 0.45 : pressed ? 0.75 : 1,
        },
      ]}
    >
      <Text style={[styles.buttonText, { color: secondary ? theme.text : theme.onAccent }]}>{label}</Text>
    </Pressable>
  )
}

export function IconButton({ label, glyph, onPress }: { label: string; glyph: string; onPress: () => void }) {
  const theme = useTheme()
  const marquee = useMarquee()
  return (
    <Pressable
      accessibilityLabel={label}
      accessibilityRole="button"
      onPress={onPress}
      hitSlop={10}
      style={[styles.iconButtonTarget, marquee && marqueeTarget()]}
    >
      <Text style={[styles.iconButton, { color: theme.accent }]}>{glyph}</Text>
    </Pressable>
  )
}

export function Field(props: TextInputProps) {
  const theme = useTheme()
  const marquee = useMarquee()
  return (
    <TextInput
      {...props}
      placeholderTextColor={theme.muted}
      selectionColor={theme.accent}
      style={[styles.field, { color: theme.text, backgroundColor: theme.raised, borderColor: theme.border }, props.style, marquee && Platform.OS === 'android' && marqueeTarget()]}
    />
  )
}

export function Chip({ label, selected = false, onPress }: { label: string; selected?: boolean; onPress?: () => void }) {
  const theme = useTheme()
  const marquee = useMarquee()
  return (
    <Pressable
      accessibilityRole="button"
      accessibilityState={{ selected }}
      disabled={!onPress}
      onPress={onPress}
      style={[
        styles.chip,
        marquee && marqueeTarget(),
        { backgroundColor: selected ? theme.accentSoft : theme.raised, borderColor: selected ? theme.accent : theme.border },
        // A chip with nothing to do reads as such — the disabled/selected
        // state is otherwise invisible while a long search is running.
        !onPress && !selected && styles.chipInert,
      ]}
    >
      <Text style={[styles.chipText, { color: selected ? theme.accent : theme.muted }]}>{label}</Text>
    </Pressable>
  )
}

export function Badge({ label, tone = 'neutral' }: { label: string; tone?: 'ok' | 'warning' | 'error' | 'neutral' }) {
  const theme = useTheme()
  const color = toneColor(theme, tone)
  // The fill follows the palette (Marquee's is outlined, with no tint, so the
  // label sits on the surface the contrast test measures); the pill shape
  // follows the layout.
  const marquee = useMarquee()
  return (
    <View style={[styles.badge, { borderColor: color, backgroundColor: badgeFill(theme, color) }, marquee && styles.marqueeBadge]}>
      <Text numberOfLines={1} style={[styles.badgeText, { color }]}>{label}</Text>
    </View>
  )
}

export function Panel({ children, style }: PropsWithChildren<{ style?: ViewStyle }>) {
  const theme = useTheme()
  const marquee = useMarquee()
  return <View style={[styles.panel, marquee && styles.marqueePanel, { backgroundColor: theme.raised, borderColor: theme.border }, style]}>{children}</View>
}

export function SectionTitle({ children, action }: PropsWithChildren<{ action?: ReactNode }>) {
  const theme = useTheme()
  const marquee = useMarquee()
  return (
    <View style={[styles.sectionHead, marquee && action != null && styles.marqueeSectionHead]}>
      <Text style={[styles.sectionTitle, { color: theme.text }]}>{children}</Text>
      {action}
    </View>
  )
}

export function LoadingState({ label = 'Loading…' }: { label?: string }) {
  const theme = useTheme()
  return (
    <View style={styles.centerState}>
      <ActivityIndicator color={theme.accent} />
      <Text style={[styles.stateText, { color: theme.muted }]}>{label}</Text>
    </View>
  )
}

export function MessageState({ title, message, retry }: { title: string; message?: string; retry?: () => void }) {
  const theme = useTheme()
  return (
    <View style={styles.centerState}>
      <Text style={[styles.stateTitle, { color: theme.text }]}>{title}</Text>
      {message ? <Text style={[styles.stateText, { color: theme.muted }]}>{message}</Text> : null}
      {retry ? <Button label="Try again" secondary onPress={retry} /> : null}
    </View>
  )
}

export function InlineError({ message }: { message: string }) {
  const theme = useTheme()
  if (!message) return null
  return <Text style={[styles.inlineError, { color: theme.error }]}>{message}</Text>
}

function toneColor(theme: Theme, tone: 'ok' | 'warning' | 'error' | 'neutral') {
  if (tone === 'ok') return theme.ok
  if (tone === 'warning') return theme.warning
  if (tone === 'error') return theme.error
  return theme.muted
}

const styles = StyleSheet.create({
  screen: { flex: 1 },
  scrollContent: { padding: 16, paddingBottom: 40 },
  header: { height: 64, borderBottomWidth: StyleSheet.hairlineWidth, flexDirection: 'row', alignItems: 'center', paddingHorizontal: 14 },
  headerSide: { width: 64, justifyContent: 'center' },
  headerRight: { alignItems: 'flex-end' },
  headerText: { flex: 1, alignItems: 'center' },
  headerTitle: { fontSize: 18, fontWeight: '700' },
  headerSubtitle: { fontSize: 11, marginTop: 2 },
  button: { minHeight: 44, paddingHorizontal: 16, borderRadius: 12, borderWidth: 1, justifyContent: 'center', alignItems: 'center' },
  buttonCompact: { minHeight: 34, borderRadius: 9, paddingHorizontal: 11 },
  buttonText: { fontWeight: '700', fontSize: 14 },
  iconButtonTarget: { minWidth: 44, minHeight: 44, alignItems: 'center', justifyContent: 'center' },
  iconButton: { fontSize: 30, fontWeight: '400', lineHeight: 32 },
  field: { minHeight: 46, borderWidth: 1, borderRadius: 12, paddingHorizontal: 14, fontSize: 16 },
  chip: { minHeight: 34, borderWidth: 1, borderRadius: 17, paddingHorizontal: 12, alignItems: 'center', justifyContent: 'center' },
  chipInert: { opacity: 0.5 },
  chipText: { fontSize: 13, fontWeight: '600' },
  badge: { alignSelf: 'flex-start', maxWidth: '100%', borderWidth: 1, borderRadius: 8, paddingHorizontal: 7, paddingVertical: 3 },
  badgeText: { fontSize: 11, fontWeight: '700' },
  panel: { borderWidth: 1, borderRadius: 16, padding: 14 },
  sectionHead: { marginTop: 22, marginBottom: 10, flexDirection: 'row', justifyContent: 'space-between', alignItems: 'center' },
  marqueeSectionHead: { flexWrap: 'wrap', gap: 8 },
  sectionTitle: { fontSize: 18, fontWeight: '700' },
  centerState: { flex: 1, minHeight: 220, padding: 30, alignItems: 'center', justifyContent: 'center', gap: 12 },
  stateTitle: { fontSize: 18, fontWeight: '700', textAlign: 'center' },
  stateText: { fontSize: 14, lineHeight: 20, textAlign: 'center' },
  inlineError: { fontSize: 13, lineHeight: 19 },
  // A text Close button can wrap in the 64-point header side at larger font scales.
  marqueeHeader: { height: 'auto', minHeight: 64 },
  // Marquee radii (contract §3): 8 buttons, 6 small controls, 12 cards, full for pills.
  marqueeButton: { borderRadius: 8 },
  marqueeButtonCompact: { borderRadius: 6 },
  marqueeBadge: { borderRadius: 999, paddingHorizontal: 9 },
  marqueePanel: { borderRadius: 12 },
})

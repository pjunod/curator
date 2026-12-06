import { StyleSheet, Text, View } from 'react-native'
import { STATUS_VOCABULARY, statusText, type StatusKind, type StatusRole } from '../statusVocabulary'
import { useTheme, type Theme } from '../theme'

export function statusColor(theme: Theme, role: StatusRole): string {
  return {
    neutral: theme.muted,
    accent: theme.accentText,
    neutralStrong: theme.text,
    success: theme.ok,
    warning: theme.warning,
    danger: theme.error,
  }[role]
}

// An outlined pill with icon, label and colour. No tinted fill, so the text
// sits on the card's own surface: the pairs marquee-contrast.test.ts measures.
export function StatusBadge({ kind, detail }: { kind: StatusKind; detail?: string }) {
  const theme = useTheme()
  const entry = STATUS_VOCABULARY[kind]
  const color = statusColor(theme, entry.role)
  const text = statusText(kind, detail)
  return (
    <View accessible accessibilityLabel={text.replace(' · ', ', ')} style={[styles.badge, { borderColor: color }]}>
      <Text numberOfLines={1} style={[styles.text, { color }]}>
        <Text accessibilityElementsHidden importantForAccessibility="no">{entry.icon} </Text>
        {text}
      </Text>
    </View>
  )
}

const styles = StyleSheet.create({
  badge: { alignSelf: 'flex-start', flexShrink: 1, maxWidth: '100%', borderWidth: 1, borderRadius: 999, paddingHorizontal: 9, paddingVertical: 3 },
  text: { fontSize: 12, fontWeight: '600' },
})

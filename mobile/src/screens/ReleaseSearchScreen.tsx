import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Alert, FlatList, Linking, Pressable, StyleSheet, Text, View } from 'react-native'
import { ApiError, type MonarrClient } from '../api'
import { AppScreen, Badge, Button, Chip, Field, Header, IconButton, InlineError, LoadingState, MessageState, Panel } from '../components/UI'
import { formatBytes } from '../format'
import { acceptedCount, candidateKey, filterCandidates, grabbedMessage, scopeLabel, type ReleaseFilter } from '../releaseSearch'
import { useTheme } from '../theme'
import type { MediaItemDetail, ReleaseCandidate, ReleaseSearchResponse, ReleaseSearchScope } from '../types'
import { useResource } from '../useResource'

// The native interactive search. It is the web panel's contract on a phone:
// every candidate the indexers returned is listed, a rejected release keeps
// its reasons instead of disappearing, and Grab sends any row to the client —
// the "would be grabbed" filter narrows the view and never blocks a grab.
//
// On a series the scope is chosen here rather than on the detail page. The
// phone detail page lists seasons, not episodes, so the season chips pick a
// pack and the episode chips narrow to one episode; both re-run the search.

type Preview = { result?: ReleaseSearchResponse; error?: string }
type GrabNotice = { grabbed?: string; error?: string }

function previewKey(scope: ReleaseSearchScope): string {
  return `${scope.copyId ?? 0}:${scope.season ?? -1}:${scope.episode ?? -1}`
}

export function ReleaseSearchScreen({ client, id, initialScope, onBack }: { client: MonarrClient; id: number; initialScope: ReleaseSearchScope; onBack: () => void }) {
  const resource = useResource(() => client.getLibraryItem(id), [client, id])
  const back = <IconButton label="Back" glyph="‹" onPress={onBack} />
  if (resource.loading) {
    return <AppScreen><Header title="Interactive search" left={back} /><LoadingState /></AppScreen>
  }
  if (!resource.data) {
    return <AppScreen><Header title="Interactive search" left={back} /><MessageState title="Title unavailable" message={resource.error} retry={() => void resource.refresh()} /></AppScreen>
  }
  return <ReleaseSearchBody key={id} client={client} item={resource.data} initialScope={initialScope} onBack={onBack} />
}

function ReleaseSearchBody({
  client,
  item,
  initialScope,
  onBack,
}: {
  client: MonarrClient
  item: MediaItemDetail
  initialScope: ReleaseSearchScope
  onBack: () => void
}) {
  const theme = useTheme()
  const [scope, setScope] = useState<ReleaseSearchScope>(initialScope)
  const [previews, setPreviews] = useState<Record<string, Preview>>({})
  const [filter, setFilter] = useState<ReleaseFilter>('all')
  const [query, setQuery] = useState('')
  const [pending, setPending] = useState<Set<string>>(new Set())
  const [grabNotices, setGrabNotices] = useState<Record<string, GrabNotice>>({})
  const requestIds = useRef(new Map<string, string>())
  const activeGrabs = useRef(new Set<string>())
  const activeSearches = useRef(new Set<string>())
  const key = previewKey(scope)
  const preview = previews[key]
  const result = preview?.result
  const searching = !preview && (item.kind !== 'series' || scope.season !== undefined)
  const notice = grabNotices[key]

  useEffect(() => {
    if (!searching || activeSearches.current.has(key)) return
    activeSearches.current.add(key)
    void client.searchReleases(item.id, scope).then(
      (result) => setPreviews((current) => ({ ...current, [key]: { result } })),
      (cause) => setPreviews((current) => ({
        ...current,
        [key]: { error: cause instanceof Error ? cause.message : 'The search failed.' },
      })),
    ).finally(() => activeSearches.current.delete(key))
  }, [client, item.id, key, scope, searching])

  const grab = useCallback(async (candidate: ReleaseCandidate, downloadAnyway = false) => {
    const rowKey = `${key}:${candidateKey(candidate)}`
    if (activeGrabs.current.has(rowKey)) return
    activeGrabs.current.add(rowKey)
    const action = `${rowKey}:${downloadAnyway}`
    let requestId = requestIds.current.get(action)
    if (!requestId) {
      requestId = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}-${Math.random().toString(36).slice(2)}`
      requestIds.current.set(action, requestId)
    }
    setPending(new Set(activeGrabs.current))
    setGrabNotices((current) => ({ ...current, [key]: {} }))
    try {
      await client.grabRelease({
        mediaItemId: item.id,
        copyId: scope.copyId,
        season: scope.season,
        episode: scope.episode,
        title: candidate.title,
        downloadUrl: candidate.downloadUrl,
        indexer: candidate.indexer,
        protocol: candidate.protocol,
        size: candidate.size,
        candidateToken: candidate.candidateToken,
        intent: 'additional_copy',
        requestId,
        downloadAnyway,
      })
      // A completed Add is one request. A subsequent deliberate tap owns a
      // fresh request; failed or uncertain attempts retain their retry ID.
      requestIds.current.delete(action)
      setGrabNotices((current) => ({ ...current, [key]: { grabbed: grabbedMessage(candidate.title) } }))
    } catch (cause) {
      if (cause instanceof ApiError && cause.code === 'blacklist_confirmation_required' && !downloadAnyway) {
        Alert.alert(
          'Release is blacklisted',
          cause.message || candidate.blacklistReason || 'This release was blacklisted. Download it once anyway?',
          [
            { text: 'Cancel', style: 'cancel' },
            { text: 'Download once', onPress: () => void grab(candidate, true) },
          ],
        )
        return
      }
      setGrabNotices((current) => ({
        ...current,
        [key]: { error: cause instanceof Error ? cause.message : 'Could not grab this release.' },
      }))
    } finally {
      activeGrabs.current.delete(rowKey)
      setPending(new Set(activeGrabs.current))
    }
  }, [client, item.id, key, scope])

  const confirmGrab = useCallback((candidate: ReleaseCandidate) => {
    if (candidate.blacklistReason) {
      Alert.alert(
        'Release is blacklisted',
        candidate.blacklistReason,
        [
          { text: 'Cancel', style: 'cancel' },
          { text: 'Download once', onPress: () => void grab(candidate, true) },
        ],
      )
      return
    }
    if (candidate.accepted) {
      void grab(candidate)
      return
    }
    // A rejected release can still be grabbed by hand — the confirmation
    // exists because a thumb on a phone is less deliberate than a click, not
    // because the grab is gated.
    Alert.alert(
      'Grab anyway?',
      `Curator would not pick this release on its own:\n${candidate.rejections.map((rejection) => `• ${rejection.reason}`).join('\n')}`,
      [
        { text: 'Cancel', style: 'cancel' },
        { text: 'Grab anyway', onPress: () => void grab(candidate) },
      ],
    )
  }, [grab])

  const all = useMemo(() => result?.candidates ?? [], [result])
  const accepted = useMemo(() => acceptedCount(all), [all])
  const visible = useMemo(() => filterCandidates(all, filter, query), [all, filter, query])
  const season = scope.season !== undefined ? item.seasons.find((candidate) => candidate.number === scope.season) : undefined
  const copy = scope.copyId ? (item.copies ?? []).find((candidate) => candidate.id === scope.copyId) : undefined
  const copyName = copy ? (copy.bookType === 'audiobook' ? 'Audiobook' : copy.bookType === 'ebook' ? 'Ebook' : copy.name || `Copy #${copy.id}`) : undefined
  const label = scopeLabel(scope, copyName ?? item.kind) + (copyName && scope.season !== undefined ? ` · ${copyName}` : '')

  const renderRow = useCallback(({ item: candidate }: { item: ReleaseCandidate }) => (
    <ReleaseRow candidate={candidate} grabbing={pending.has(`${key}:${candidateKey(candidate)}`)} onGrab={confirmGrab} />
  ), [key, pending, confirmGrab])

  const header = (
    <View style={styles.headerBlock}>
      {item.kind === 'series' && item.seasons.length === 0 ? (
        <Text style={[styles.hint, { color: theme.muted }]}>No seasons are known for this series yet, so there is nothing to search. Refresh its metadata from the web interface.</Text>
      ) : null}
      {item.kind === 'series' && item.seasons.length > 0 ? (
        <Panel style={styles.scopePanel}>
          <Text style={[styles.scopeLabel, { color: theme.text }]}>Season</Text>
          <View style={styles.chips}>
            {item.seasons.map((candidate) => (
              <Chip
                key={candidate.number}
                label={candidate.number === 0 ? 'Specials' : `S${candidate.number}`}
                selected={candidate.number === scope.season}
                onPress={() => setScope({ copyId: scope.copyId, season: candidate.number })}
              />
            ))}
          </View>
          {season ? (
            <>
              <Text style={[styles.scopeLabel, { color: theme.text }]}>Episode</Text>
              <View style={styles.chips}>
                <Chip label="Whole pack" selected={scope.episode === undefined} onPress={() => setScope({ copyId: scope.copyId, season: season.number })} />
                {season.episodes.map((episode) => (
                  <Chip
                    key={episode.id}
                    label={`E${episode.episodeNumber}${episode.hasFile ? ' ✓' : ''}`}
                    selected={scope.episode === episode.episodeNumber}
                    onPress={() => setScope({ copyId: scope.copyId, season: season.number, episode: episode.episodeNumber })}
                  />
                ))}
              </View>
            </>
          ) : null}
        </Panel>
      ) : null}

      {searching ? <LoadingState label="Searching indexers…" /> : null}
      {result?.partial ? (
        <Text style={[styles.banner, { color: theme.warning, borderColor: theme.warning }]}>Results are incomplete{result.reason ? `: ${result.reason}` : '.'}</Text>
      ) : null}
      {preview?.error ? (
        <>
          <InlineError message={preview.error} />
          <Button compact secondary label="Retry search" onPress={() => setPreviews(({ [key]: _failed, ...current }) => current)} />
        </>
      ) : null}
      <InlineError message={notice?.error ?? ''} />
      {notice?.grabbed ? <Text style={[styles.success, { color: theme.ok }]}>{notice.grabbed}</Text> : null}

      {!searching && result && all.length === 0 ? (
        <Text style={[styles.hint, { color: theme.muted }]}>No releases found on any enabled indexer.</Text>
      ) : null}

      {all.length > 0 ? (
        <View style={styles.toolbar}>
          <Field placeholder="Filter by name…" value={query} onChangeText={setQuery} autoCapitalize="none" autoCorrect={false} clearButtonMode="while-editing" />
          <View style={styles.chips}>
            <Chip label={`Everything (${all.length})`} selected={filter === 'all'} onPress={() => setFilter('all')} />
            <Chip label={`Would be grabbed (${accepted})`} selected={filter === 'accepted'} onPress={() => setFilter('accepted')} />
          </View>
          {visible.length === 0 ? (
            <Text style={[styles.hint, { color: theme.muted }]}>
              Nothing matches that filter.{accepted === 0 ? ' No release here passes the profile — switch to "Everything" to see why each was declined.' : ''}
            </Text>
          ) : null}
        </View>
      ) : null}
    </View>
  )

  return (
    <AppScreen>
      <Header title="Interactive search" subtitle={`${item.title} · ${label}`} left={<IconButton label="Back" glyph="‹" onPress={onBack} />} />
      <FlatList
        data={visible}
        keyExtractor={candidateKey}
        keyboardShouldPersistTaps="handled"
        contentContainerStyle={styles.content}
        ListHeaderComponent={header}
        renderItem={renderRow}
      />
    </AppScreen>
  )
}

/**
 * One release. The first rejection shows and the rest expand on tap, so the
 * reason a search "found nothing useful" is one glance away without turning
 * every row into a paragraph.
 */
export const ReleaseRow = memo(function ReleaseRow({ candidate, grabbing, onGrab }: { candidate: ReleaseCandidate; grabbing: boolean; onGrab: (candidate: ReleaseCandidate) => void }) {
  const theme = useTheme()
  const [expanded, setExpanded] = useState(false)
  const [first, ...rest] = candidate.rejections
  // Marquee keeps a rejected release at full strength: fading takes its text
  // under 4.5:1, and the Rejected badge already says it.
  const faded = !candidate.accepted && !theme.outlinedBadges

  return (
    <Panel style={faded ? styles.rowRejected : styles.row}>
      <Pressable
        accessibilityRole={candidate.infoUrl ? 'link' : 'text'}
        disabled={!candidate.infoUrl}
        onPress={candidate.infoUrl ? () => void Linking.openURL(candidate.infoUrl!) : undefined}
      >
        <Text style={[styles.title, { color: candidate.infoUrl ? theme.accent : theme.text }]}>{candidate.title}</Text>
      </Pressable>
      <View style={styles.badges}>
        <Badge label={candidate.quality} />
        {candidate.score !== 0 ? <Badge label={`score ${candidate.score > 0 ? '+' : ''}${candidate.score}`} /> : null}
        {candidate.isUpgrade ? <Badge label="upgrade" tone="ok" /> : null}
        {candidate.accepted ? <Badge label="Would grab" tone="ok" /> : <Badge label="Rejected" tone="warning" />}
      </View>
      <Text style={[styles.meta, { color: theme.muted }]}>
        {[formatBytes(candidate.size), candidate.age || '', candidate.protocol === 'torrent' ? `${candidate.seeders} seeders` : candidate.protocol, candidate.indexer].filter(Boolean).join(' · ')}
      </Text>
      {candidate.match.matched ? <Text style={[styles.meta, { color: theme.ok }]}>✓ {candidate.match.reason}</Text> : null}
      {candidate.warning ? <Text style={[styles.meta, { color: theme.warning }]}>⚠ {candidate.warning}</Text> : null}
      {first ? (
        <Pressable accessibilityRole="button" disabled={rest.length === 0} onPress={() => setExpanded((value) => !value)}>
          <Text style={[styles.meta, { color: theme.error }]}>
            ✕ {first.reason}
            {rest.length > 0 ? <Text style={{ color: theme.accent }}>{expanded ? '  less' : `  +${rest.length} more`}</Text> : null}
          </Text>
        </Pressable>
      ) : null}
      {expanded
        ? rest.map((rejection) => (
            <Text key={rejection.code} style={[styles.meta, { color: theme.error }]}>✕ {rejection.reason}</Text>
          ))
        : null}
      <View style={styles.actions}>
        <Button compact secondary={!candidate.accepted} label={grabbing ? 'Grabbing…' : candidate.accepted ? 'Grab' : 'Grab anyway'} disabled={grabbing} onPress={() => onGrab(candidate)} />
      </View>
    </Panel>
  )
})

const styles = StyleSheet.create({
  content: { padding: 16, paddingBottom: 42, gap: 10 },
  headerBlock: { gap: 12, marginBottom: 2 },
  scopePanel: { gap: 8 },
  scopeLabel: { fontSize: 13, fontWeight: '700' },
  chips: { flexDirection: 'row', flexWrap: 'wrap', gap: 7 },
  toolbar: { gap: 10 },
  banner: { borderWidth: 1, borderRadius: 12, padding: 12, fontSize: 13, lineHeight: 19 },
  success: { fontSize: 13, lineHeight: 19 },
  hint: { fontSize: 13, lineHeight: 19 },
  row: { gap: 8 },
  rowRejected: { gap: 8, opacity: 0.82 },
  title: { fontSize: 13, lineHeight: 18, fontWeight: '700' },
  badges: { flexDirection: 'row', flexWrap: 'wrap', gap: 5 },
  meta: { fontSize: 12, lineHeight: 17 },
  actions: { flexDirection: 'row', justifyContent: 'flex-end' },
})

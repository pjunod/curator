import { DolbyVisionFacts } from '../HDRBadges'
import { AvailabilityBadge } from '../AvailabilityBadge'
import { ADDABLE_MONITOR_MODES, SERIES_MONITOR_MODES, monitorLabel, type SeriesMonitorMode } from '../monitoring'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import type { MouseEvent } from 'react'
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useParams, useSearch, useLocation } from '@tanstack/react-router'
import {
  ACTIVE_DOWNLOAD_STATES,
  addLibraryAlias,
  addMediaCopy,
  autoSearchItem,
  completeness,
  deleteLibraryItem,
  deleteLibraryAlias,
  deleteMediaCopy,
  fmtBytes,
  fmtRatingValue,
  getLibraryLifecycleReview,
  getLibraryItem,
  getLibraryPlacementSuggestion,
  getProfiles,
  getQueue,
  getRootFolders,
  getSettings,
  listLanguages,
  posterUrl,
  RATING_SOURCE_LABELS,
  refreshLibraryItem,
  searchMetadata,
  removeLibraryFile,
  resolveLibraryReviewFlag,
  ApiError,
  createReplacementOperation,
  getReplacementOperation,
  getReplacementFileObservation,
  reportLibraryFile,
  startReplacementFileObservation,
  reprobeLibraryItem,
  rescanManualEntry,
  setEpisodeMonitored,
  setSeasonMonitored,
  getItemStatus,
  reacquire,
  updateLibraryItem,
  updateMediaCopy,
} from '../api'
import type { BookType, MediaFileInfo, MediaItemDetail, OffloadOperation, OffloadRequest, QualityProfile } from '../api'
import { describeAutoSearch } from '../autosearch'
import { audioUndeterminedNote } from '../language'
import { DOWNLOAD_PRIORITIES, downloadPriorityLabel } from '../downloadPriority'
import { ActionDialog, ActionNotice, focusActionTrigger } from '../ActionDialog'
import { ImportFileDialog } from '../ImportFileDialog'
import { RematchDialog } from '../RematchDialog'
import { OffloadDialog, OffloadOperations } from '../OffloadDialog'
import { TitleStorageActivity } from '../StorageActivity'
import { AfterWatchingPanel } from '../AfterWatching'
import { ItemStatusPanel } from '../ItemStatusPanel'
import { seasonOffload } from '../libraryPresence'
import { statusPollMs } from '../itemStatus'
import { airedYears } from '../airedYears'
import { iso } from '../calendar'
import { ReleaseSearch } from './ReleaseSearch'
import { Pager, PageSizePicker, clampPage, sliceForPage } from '../Pager'
import { mapReplacementObservationsByFileID } from '../replacementObservations'

const lifecycleRequestIds = new Map<string, string>()
const lifecycleRevisions = new Map<string, number>()

function lifecycleRevisionKey(body: unknown): string {
  return `monarr.lifecycle.observe.revision.${JSON.stringify(body)}`
}

function currentLifecycleRevision(body: unknown): number {
  const key = lifecycleRevisionKey(body)
  const cached = lifecycleRevisions.get(key)
  if (cached !== undefined) return cached
  try {
    const stored = Number(localStorage.getItem(key))
    if (Number.isSafeInteger(stored) && stored >= 0) {
      lifecycleRevisions.set(key, stored)
      return stored
    }
  } catch { /* private browsing or storage policy */ }
  return 0
}

function advanceLifecycleRevision(body: unknown): void {
  const key = lifecycleRevisionKey(body)
  const revision = currentLifecycleRevision(body) + 1
  lifecycleRevisions.set(key, revision)
  try { localStorage.setItem(key, String(revision)) } catch { /* retain in-memory refresh for this page lifetime */ }
}

function stableLifecycleRequestId(kind: string, body: unknown, revision = 0): string {
  const fingerprint = JSON.stringify(body)
  const key = `monarr.lifecycle.${kind}.${revision}.${fingerprint}`
  const memoryValue = lifecycleRequestIds.get(key)
  if (memoryValue) return memoryValue
  let existing: string | null = null
  try { existing = localStorage.getItem(key) } catch { /* private browsing or storage policy */ }
  if (existing) return existing
  const requestId = crypto.randomUUID()
  lifecycleRequestIds.set(key, requestId)
  try { localStorage.setItem(key, requestId) } catch { /* keep retries stable for this page lifetime */ }
  return requestId
}

function IdentityPanel({ item }: { item: MediaItemDetail }) {
  const qc = useQueryClient()
  const [title, setTitle] = useState('')
  const [searchable, setSearchable] = useState(false)
  const [message, setMessage] = useState('')
  const [noticeRevision, setNoticeRevision] = useState(0)
  const say = (text: string) => {
    setMessage(text)
    setNoticeRevision((r) => r + 1)
  }
  const aliases = item.aliases ?? []
  const [aliasesOpen, setAliasesOpen] = useState(() => aliases.length <= 3)
  const aliasUserToggle = useRef(false)
  const sources = item.identitySources ?? []
  const add = useMutation({
    mutationFn: () => addLibraryAlias(item.id, title.trim(), searchable),
    // The result is revealed once the refreshed alias list has rendered:
    // revealed earlier, the list growing above it pushed it back out of the
    // viewport (CLAUDE.md §5).
    onSuccess: async () => {
      setTitle('')
      setSearchable(false)
      await qc.invalidateQueries({ queryKey: ['library-item', String(item.id)] })
      say('Alias added.')
    },
    onError: (error) => say(`✕ ${(error as Error).message}`),
  })
  const remove = useMutation({
    mutationFn: (aliasId: number) => deleteLibraryAlias(item.id, aliasId),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ['library-item', String(item.id)] })
      say('Alias removed.')
    },
    onError: (error) => say(`✕ ${(error as Error).message}`),
  })

  return (
    <section className="panel">
      <h2>Identity</h2>
      <p className="muted">
        Release matching uses these verified IDs, aliases, and country facts. Provider aliases are read-only;
        manual aliases can be matching-only or explicitly included in indexer searches.
      </p>
      <div className="fact-grid">
        <div className="fact-label">Provider</div><div>{item.source || 'unknown'}</div>
        <div className="fact-label">IDs</div>
        <div className="fact-pills">
          {item.ids.tmdb ? <span className="pill pill-neutral">TMDB {item.ids.tmdb}</span> : null}
          {item.ids.tvdb ? <span className="pill pill-neutral">TVDB {item.ids.tvdb}</span> : null}
          {item.ids.imdb ? <span className="pill pill-neutral">IMDb {item.ids.imdb}</span> : null}
        </div>
        <div className="fact-label">Country evidence</div>
        <div>{(item.countries ?? []).length > 0 ? item.countries.map((c) => `${c.code} (${c.basis}, ${c.source})`).join(' · ') : <span className="muted">none known</span>}</div>
        <div className="fact-label">Refresh</div>
        <div>{sources.length > 0 ? sources.map((s) => `${s.source}: ${s.fetchedAt ? new Date(s.fetchedAt).toLocaleString() : s.lastError ? `failed — ${s.lastError}` : 'pending'}`).join(' · ') : <span className="muted">identity enrichment pending</span>}</div>
      </div>
      {aliases.length > 0 && (
        <details open={aliasesOpen} onToggle={(event) => {
          const node=event.currentTarget;setAliasesOpen(node.open)
          if(aliasUserToggle.current&&node.open)requestAnimationFrame(()=>node.scrollIntoView({block:'start',behavior:'instant'}))
          aliasUserToggle.current=false
        }}>
          <summary onClick={()=>{aliasUserToggle.current=true}}>Alternate names ({aliases.length})</summary>
          <ul className="result-list">
            {aliases.map((alias) => (
              <li key={alias.id} className="result-note">
                <strong>{alias.title}</strong>{' '}
                <span className="muted">{alias.role} · {alias.source}{alias.marketCountry ? ` · ${alias.marketCountry}` : ''}{alias.searchable ? ' · searchable' : ''}</span>{' '}
                {alias.role === 'manual' && <button disabled={remove.isPending} onClick={() => remove.mutate(alias.id)}>Remove</button>}
              </li>
            ))}
          </ul>
        </details>
      )}
      <div className="form-row">
        <input aria-label="Manual title alias" value={title} maxLength={256} placeholder="Alternate release title" onChange={(event) => setTitle(event.target.value)} />
        <label className="inline"><input type="checkbox" checked={searchable} onChange={(event) => setSearchable(event.target.checked)} /> Include in indexer searches</label>
        <button disabled={!title.trim() || add.isPending} onClick={() => add.mutate()}>{add.isPending ? 'Adding…' : 'Add alias'}</button>
      </div>
      {/* Revealed, not just appended: the result must land in the viewport
          wherever Identity sits on the page (CLAUDE.md §5). */}
      {message && <ActionNotice warning={message.startsWith('✕')} revision={noticeRevision}>{message}</ActionNotice>}
    </section>
  )
}

// CopiesPanel: additional quality targets — the same item kept at a second
// quality, each copy with its own profile, location, and automation.
function CopiesPanel(props: { item: MediaItemDetail }) {
  const { item } = props
  const qc = useQueryClient()
  const profiles = useQuery({ queryKey: ['profiles'], queryFn: getProfiles })
  const roots = useQuery({ queryKey: ['rootfolders'], queryFn: getRootFolders })

  const [profileId, setProfileId] = useState<number | ''>('')
  const [rootId, setRootId] = useState(0)
  const [name, setName] = useState('')
  const [msg, setMsg] = useState('')

  const refreshCache = (detail: MediaItemDetail) => {
    qc.setQueryData(['library-item', String(item.id)], detail)
    void qc.invalidateQueries({ queryKey: ['wanted'] })
  }
  const add = useMutation({
    mutationFn: () =>
      addMediaCopy(item.id, {
        qualityProfileId: Number(profileId),
        rootFolderId: rootId || undefined,
        name: name.trim() || undefined,
      }),
    onSuccess: (detail) => {
      refreshCache(detail)
      setProfileId('')
      setName('')
      setMsg('Copy added — the loops hunt it like any other wanted item.')
    },
    onError: (e) => setMsg(`✕ ${(e as Error).message}`),
  })
  const toggle = useMutation({
    mutationFn: (v: { copyId: number; monitored: boolean }) =>
      updateMediaCopy(item.id, v.copyId, { monitored: v.monitored }),
    onSuccess: refreshCache,
  })
  const del = useMutation({
    mutationFn: (copyId: number) => deleteMediaCopy(item.id, copyId),
    onSuccess: (detail) => {
      refreshCache(detail)
      setMsg('Copy removed — its files on disk were kept.')
    },
  })

  const profileName = (id: number) => profiles.data?.find((p) => p.id === id)?.name ?? `#${id}`
  const copyFiles = (copyId: number) => item.files.filter((f) => (f.copyId ?? 0) === copyId).length

  return (
    <section className="panel" id="copies">
      <h2>Quality copies</h2>
      <p className="muted">
        Keep this {item.kind} at more than one quality — e.g. the main copy at 4K plus a 720p
        copy for someone else. Each copy has its own profile and is hunted, imported, and
        upgraded independently. A copy either shares this folder (filenames carry the quality)
        or lives in its own folder under a different root.
      </p>

      {item.copies.length > 0 && (
        <table>
          <thead>
            <tr>
              <th></th>
              <th>Copy</th>
              <th>Profile</th>
              <th>Location</th>
              <th>Files</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {item.copies.map((c) => (
              <tr key={c.id} className={c.monitored ? '' : 'row-unmonitored'}>
                <td>
                  <input
                    type="checkbox"
                    className="monitor-box"
                    aria-label={`Monitor copy ${c.name || c.id}`}
                    checked={c.monitored}
                    disabled={toggle.isPending}
                    onChange={(e) => toggle.mutate({ copyId: c.id, monitored: e.target.checked })}
                  />
                </td>
                <td>{c.name || <span className="muted">unnamed</span>}</td>
                <td>{profileName(c.qualityProfileId)}</td>
                <td>
                  {c.path ? (
                    <code className="path-chip">{c.path}</code>
                  ) : (
                    <span className="muted">same folder as the main copy</span>
                  )}
                </td>
                <td className="muted">{copyFiles(c.id)}</td>
                <td>
                  <button onClick={() => del.mutate(c.id)} disabled={del.isPending}>
                    Remove
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      <div className="form-row">
        <select
          aria-label="Copy quality profile"
          value={profileId}
          onChange={(e) => setProfileId(e.target.value ? Number(e.target.value) : '')}
        >
          <option value="">(profile…)</option>
          {profiles.data?.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name}
            </option>
          ))}
        </select>
        <select
          aria-label="Copy location"
          value={rootId}
          onChange={(e) => setRootId(Number(e.target.value))}
        >
          <option value={0}>Same folder as the main copy</option>
          {roots.data?.map((rf) => (
            <option key={rf.id} value={rf.id}>
              Own folder under {rf.path}
            </option>
          ))}
        </select>
        <input
          placeholder="Name (optional, e.g. 720p for dad)"
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
        <button
          className="btn-accent"
          disabled={profileId === '' || add.isPending}
          onClick={() => add.mutate()}
        >
          Add copy
        </button>
      </div>
      {msg && <p className={msg.startsWith('✕') ? 'error-text' : 'ok-text'}>{msg}</p>}
    </section>
  )
}

const EBOOK_SOURCES = new Set(['pdf', 'mobi', 'azw3', 'epub'])
const AUDIOBOOK_SOURCES = new Set(['mp3', 'wma', 'aac', 'ogg', 'opus', 'm4a', 'm4b', 'flac', 'wav'])
const bookTypeForSource = (source: string): BookType | undefined => {
  if (EBOOK_SOURCES.has(source)) return 'ebook'
  if (AUDIOBOOK_SOURCES.has(source)) return 'audiobook'
  return undefined
}

// BookEditionsPanel makes medium a first-class target. Ebook and audiobook
// are peers with their own profiles, files, search buttons, and automation;
// neither is presented as a quality setting for the other.
function BookEditionsPanel(props: {
  item: MediaItemDetail
  onSearch: (copyId: number, bookType: BookType) => void
}) {
  const { item } = props
  const qc = useQueryClient()
  const profiles = useQuery({ queryKey: ['profiles'], queryFn: getProfiles })
  const settings = useQuery({ queryKey: ['settings'], queryFn: getSettings })
  const [addingType, setAddingType] = useState<BookType | null>(null)
  const [profileId, setProfileId] = useState<number | ''>('')
  const [msg, setMsg] = useState('')

  const refreshCache = (detail: MediaItemDetail) => {
    qc.setQueryData(['library-item', String(item.id)], detail)
    void qc.invalidateQueries({ queryKey: ['library'] })
    void qc.invalidateQueries({ queryKey: ['wanted'] })
  }
  const eligibleProfiles = (profiles.data ?? []).filter(
    (profile) => addingType && bookTypeForSource(profile.target.source) === addingType,
  )
  const defaultProfileId = addingType === 'audiobook'
    ? settings.data?.defaultProfiles?.audiobook
    : settings.data?.defaultProfiles?.book
  const chosenProfileId = profileId === '' ? defaultProfileId : Number(profileId)

  const add = useMutation({
    mutationFn: () => {
      if (!addingType || !chosenProfileId) throw new Error('Choose a profile for this edition.')
      return addMediaCopy(item.id, {
        bookType: addingType,
        qualityProfileId: chosenProfileId,
      })
    },
    onSuccess: (detail) => {
      refreshCache(detail)
      setMsg(`${addingType === 'audiobook' ? 'Audiobook' : 'Ebook'} added — it now has its own search and files.`)
      setAddingType(null)
      setProfileId('')
    },
    onError: (e) => setMsg(`✕ ${(e as Error).message}`),
  })
  const toggle = useMutation({
    mutationFn: (v: { copyId: number; monitored: boolean }) =>
      updateMediaCopy(item.id, v.copyId, { monitored: v.monitored }),
    onSuccess: refreshCache,
  })
  const changeProfile = useMutation({
    mutationFn: (v: { copyId: number; profileId: number }) =>
      updateMediaCopy(item.id, v.copyId, { qualityProfileId: v.profileId }),
    onSuccess: (detail) => {
      refreshCache(detail)
      setMsg('Edition profile updated.')
    },
    onError: (e) => setMsg(`✕ ${(e as Error).message}`),
  })
  const del = useMutation({
    mutationFn: (copyId: number) => deleteMediaCopy(item.id, copyId),
    onSuccess: (detail) => {
      refreshCache(detail)
      setMsg('Edition removed from curation; files on disk were kept.')
    },
  })

  const primaryType = item.bookType ?? 'ebook'
  const editions = [
    {
      bookType: primaryType,
      copyId: 0,
      profileId: item.qualityProfileId,
      monitored: item.monitored,
      path: item.path,
    },
    ...item.copies
      .filter((copy): copy is typeof copy & { bookType: BookType } => Boolean(copy.bookType))
      .map((copy) => ({
        bookType: copy.bookType,
        copyId: copy.id,
        profileId: copy.qualityProfileId,
        monitored: copy.monitored,
        path: copy.path || item.path,
      })),
  ]
  const owned = new Set(editions.map((edition) => edition.bookType))
  const missing = (['ebook', 'audiobook'] as const).filter((bookType) => !owned.has(bookType))
  const profileName = (id: number) => profiles.data?.find((profile) => profile.id === id)?.name ?? `#${id}`
  const fileCount = (copyId: number) => item.files.filter((file) => (file.copyId ?? 0) === copyId).length

  return (
    <section className="panel" id="book-editions">
      <h2>Editions</h2>
      <p className="muted">
        Ebook and audiobook are separate editions of this work. Each is searched, downloaded,
        imported, and upgraded independently; the profile only chooses formats within that edition.
      </p>
      <table>
        <thead>
          <tr><th>Edition</th><th>Profile</th><th>Status</th><th>Files</th><th>Location</th><th></th></tr>
        </thead>
        <tbody>
          {editions.map((edition) => (
            <tr key={edition.bookType} className={edition.monitored ? '' : 'row-unmonitored'}>
              <td><strong>{edition.bookType === 'audiobook' ? 'Audiobook' : 'Ebook'}</strong></td>
              <td>
                {edition.copyId === 0 ? profileName(edition.profileId) : (
                  <select
                    aria-label={`${edition.bookType} profile`}
                    value={edition.profileId}
                    disabled={changeProfile.isPending}
                    onChange={(event) => changeProfile.mutate({
                      copyId: edition.copyId,
                      profileId: Number(event.target.value),
                    })}
                  >
                    {(profiles.data ?? [])
                      .filter((profile) => bookTypeForSource(profile.target.source) === edition.bookType)
                      .map((profile) => <option key={profile.id} value={profile.id}>{profile.name}</option>)}
                  </select>
                )}
              </td>
              <td>
                {edition.copyId === 0 ? (
                  <span className={`pill ${edition.monitored ? 'pill-ok' : 'pill-neutral'}`}>
                    {edition.monitored ? 'monitored' : 'unmonitored'}
                  </span>
                ) : (
                  <label className="inline">
                    <input
                      type="checkbox"
                      checked={edition.monitored}
                      disabled={toggle.isPending}
                      onChange={(event) => toggle.mutate({ copyId: edition.copyId, monitored: event.target.checked })}
                    /> monitored
                  </label>
                )}
              </td>
              <td>{fileCount(edition.copyId)}</td>
              <td><code className="path-chip">{edition.path || 'no folder assigned'}</code></td>
              <td>
                <button onClickCapture={focusActionTrigger} onClick={() => props.onSearch(edition.copyId, edition.bookType)}>Search</button>{' '}
                {edition.copyId !== 0 && (
                  <button disabled={del.isPending} onClick={() => del.mutate(edition.copyId)}>Remove</button>
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>

      {missing.map((bookType) => (
        <div className="form-row" key={bookType}>
          {addingType !== bookType ? (
            <button className="btn-accent" onClick={() => { setAddingType(bookType); setProfileId(''); setMsg('') }}>
              + Add {bookType === 'audiobook' ? 'audiobook' : 'ebook'} edition
            </button>
          ) : (
            <>
              <strong>Add {bookType === 'audiobook' ? 'audiobook' : 'ebook'}</strong>
              <select
                aria-label={`${bookType} profile`}
                value={profileId}
                onChange={(event) => setProfileId(event.target.value ? Number(event.target.value) : '')}
              >
                <option value="">
                  {defaultProfileId ? `Server default — ${profileName(defaultProfileId)}` : 'Server default'}
                </option>
                {eligibleProfiles.map((profile) => <option key={profile.id} value={profile.id}>{profile.name}</option>)}
              </select>
              <button className="btn-accent" disabled={!chosenProfileId || add.isPending} onClick={() => add.mutate()}>
                {add.isPending ? 'Adding…' : 'Add edition'}
              </button>
              <button onClick={() => setAddingType(null)}>Cancel</button>
            </>
          )}
        </div>
      ))}
      {msg && <p className={msg.startsWith('✕') ? 'error-text' : 'ok-text'}>{msg}</p>}
    </section>
  )
}

// externalLinks builds the provider pages for an item — always new-tab.
function externalLinks(m: MediaItemDetail): { label: string; href: string }[] {
  const out: { label: string; href: string }[] = []
  if (m.ids.imdb) out.push({ label: 'IMDb', href: `https://www.imdb.com/title/${m.ids.imdb}/` })
  if (m.ids.tmdb) {
    const kind = m.kind === 'series' ? 'tv' : 'movie'
    if (m.kind !== 'book')
      out.push({ label: 'TMDB', href: `https://www.themoviedb.org/${kind}/${m.ids.tmdb}` })
  }
  if (m.ids.tvdb)
    out.push({ label: 'TVDB', href: `https://thetvdb.com/dereferrer/series/${m.ids.tvdb}` })
  if (m.ids.olid)
    out.push({ label: 'Open Library', href: `https://openlibrary.org/works/${m.ids.olid}` })
  return out
}

// EditPanel: per-item edits — monitoring, quality profile, and location.
function EditPanel(props: {
  item: MediaItemDetail
  onClose: () => void
  onSaved?: (message: string) => void
  repairLocation?: boolean
}) {
  const { item } = props
  const qc = useQueryClient()
  const profiles = useQuery({ queryKey: ['profiles'], queryFn: getProfiles })
  const roots = useQuery({ queryKey: ['rootfolders'], queryFn: getRootFolders })
  const suggestion = useQuery({
    queryKey: ['library-placement-suggestion', item.id],
    queryFn: () => getLibraryPlacementSuggestion(item.id),
    enabled: props.repairLocation === true && item.path === '',
    retry: false,
  })

  const [monitored, setMonitored] = useState(item.monitored)
  const [monitor, setMonitor] = useState<SeriesMonitorMode | ''>('')
  const [profileId, setProfileId] = useState(item.qualityProfileId)
  const [downloadPriority, setDownloadPriority] = useState(
    item.downloadPriorityOverride === null ? 'inherit' : String(item.downloadPriorityOverride),
  )
  const [rootId, setRootId] = useState<number>(item.rootFolderId)
  const [path, setPath] = useState(item.path)

  useEffect(() => {
    if (item.path === '' && path === '' && suggestion.data) {
      setRootId(suggestion.data.rootFolderId)
      setPath(suggestion.data.path)
    }
  }, [item.path, path, suggestion.data])

  const profileChanged = profileId !== item.qualityProfileId
  const save = useMutation({
    mutationFn: () => {
      const req: Parameters<typeof updateLibraryItem>[1] = {
        monitored,
        qualityProfileId: profileId,
      }
      if (monitor) req.monitor = monitor
      if (rootId !== item.rootFolderId) req.rootFolderId = rootId
      const originalPriority =
        item.downloadPriorityOverride === null ? 'inherit' : String(item.downloadPriorityOverride)
      if (downloadPriority !== originalPriority) {
        if (downloadPriority === 'inherit') req.inheritDownloadPriority = true
        else req.downloadPriority = Number(downloadPriority)
      }
      // An explicit path edit wins over the root-folder recompute.
      if (path !== item.path) req.path = path
      return updateLibraryItem(item.id, req)
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['library-item', String(item.id)] })
      void qc.invalidateQueries({ queryKey: ['library'] })
      void qc.invalidateQueries({ queryKey: ['wanted'] })
      // A profile change starts a search server-side. Saying so is the whole
      // difference between "Curator is working on it" and "nothing happened".
      if (profileChanged && monitored) {
        props.onSaved?.('Profile changed — searching for the new target in the background.')
      } else if (item.path === '' && path !== '') {
        props.onSaved?.('Folder assigned — affected imports were queued automatically.')
      }
      props.onClose()
    },
  })

  return (
    <ActionDialog title="Edit" onClose={props.onClose}>
      {save.isError && <ActionNotice warning>{String((save.error as Error).message)}</ActionNotice>}
      {suggestion.isError && props.repairLocation && (
        <ActionNotice warning>{String((suggestion.error as Error).message)}</ActionNotice>
      )}
      <div className="form-grid">
        <label>
          Monitored
          <input
            type="checkbox"
            checked={monitored}
            disabled={item.kind === 'movie' && Boolean(item.offloaded)}
            title={item.kind === 'movie' && item.offloaded ? 'Offloaded — use Re-acquire on the item page to get it back' : undefined}
            onChange={(e) => setMonitored(e.target.checked)}
          />
        </label>
        {item.kind === 'series' && (
          <label>
            Episode monitoring
            <select aria-label="Episode monitoring" value={monitor} onChange={(e) => setMonitor(e.target.value as SeriesMonitorMode | '')}>
              <option value="">Keep selections — {monitorLabel(item.monitor)}</option>
              {/* Binge plan is only ever set by a plan; a show in it keeps it through "Keep selections". */}
              {ADDABLE_MONITOR_MODES.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}
            </select>
            <small>{monitor ? SERIES_MONITOR_MODES.find((option) => option.value === monitor)?.description : 'Keep your season and episode checkboxes.'} {monitor && 'Saving reapplies this choice to existing selections. Specials start unselected.'}</small>
          </label>
        )}
        <label>
          Quality profile
          <select
            aria-label="Quality profile"
            value={profileId}
            onChange={(e) => setProfileId(Number(e.target.value))}
          >
            {profiles.data?.filter((p) => {
              const profileBookType = bookTypeForSource(p.target.source)
              return item.kind === 'book'
                ? profileBookType === (item.bookType ?? 'ebook')
                : profileBookType === undefined
            }).map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </select>
        </label>
        <label>
          Download priority
          <select
            aria-label="Download priority"
            value={downloadPriority}
            onChange={(e) => setDownloadPriority(e.target.value)}
          >
            <option value="inherit">
              Profile default — {downloadPriorityLabel(
                profiles.data?.find((p) => p.id === profileId)?.downloadPriority ?? 0,
              )}
            </option>
            {DOWNLOAD_PRIORITIES.map((priority) => (
              <option key={priority.value} value={priority.value}>
                {priority.label}
              </option>
            ))}
          </select>
        </label>
        <label>
          Root folder
          <select
            value={rootId}
            onChange={(e) => {
              const id = Number(e.target.value)
              setRootId(id)
              // Recomputing happens server-side; clear the manual path so
              // the root choice takes effect unless the user retypes one.
              if (id !== item.rootFolderId) setPath('')
            }}
          >
            <option value={0}>(none)</option>
            {roots.data?.map((rf) => (
              <option key={rf.id} value={rf.id}>
                {rf.path}
              </option>
            ))}
          </select>
        </label>
        <label>
          Folder path
          <input
            type="text"
            placeholder={rootId !== item.rootFolderId ? '(recomputed from root folder)' : ''}
            value={path}
            onChange={(e) => setPath(e.target.value)}
          />
        </label>
      </div>
      <p className="muted">Files already on disk are never moved by an edit.</p>
      <div className="head-actions">
        <button className="btn-accent" disabled={save.isPending} onClick={() => save.mutate()}>
          Save
        </button>
        <button onClick={props.onClose}>Cancel</button>
      </div>
    </ActionDialog>
  )
}

// QualityFacts: what is on disk, how we know, and whether anything more is
// being sought.
//
// The target deliberately is NOT here. Shown on this row it was an orphan
// number — "TARGET 1080p" next to a profile named "Any" reads as arriving
// from nowhere, and the honest question it prompts is "where did that come
// from?". It sits on the Profile row, beside the thing that sets it, so the
// number appears exactly once and next to its source.
//
// Labelling is the whole design. The first version read
// "Remux 2160p / at the target (WEB-DL 1080p)", which puts two resolutions
// next to each other with nothing saying which is which, and the parenthetical
// reads as a correction: it looked like a 2160p file being described as 1080p.
// "on disk" and "target" in front of each pill costs two words and removes the
// ambiguity entirely.
//
// The state word never restates a number, for the same reason.
function QualityFacts({ m, profile }: { m: MediaItemDetail; profile?: QualityProfile }) {
  const target = m.qualityTarget
  // The vocabulary for naming what the profile requires (ADR 0022); one
  // cached GET, and the local fallback map covers the wait.
  const languages = useQuery({ queryKey: ['languages'], queryFn: listLanguages, staleTime: Infinity })
  // "Is the required language here?" can have no answer: a track that never
  // declared a language, or a file never measured. Curator will not replace a
  // file it cannot judge, so the row has to say the question is open rather
  // than let "at or above the target" read as settled.
  const undetermined = audioUndeterminedNote(
    profile?.audioLanguages,
    m.audioLanguages,
    m.upgrade,
    languages.data,
  )
  // Whether the SOURCE half of what is on disk was measured or merely guessed
  // changes what "met" means, so it changes what this row says (ADR 0013).
  const unverified = m.quality ? m.qualityVerified === false : false
  const state: Record<string, { word: string; cls: string; why: string }> = {
    met: {
      word: unverified
        ? `at target (source unverified)`
        : `at or above ${target || 'the target'}`,
      cls: 'qf-met',
      why: unverified
        ? `The resolution on disk matches ${target || 'the target'}, but Curator could only guess at the source. Rather than replace a file that may already be perfect on a guess, it stops here. Interactive search still lets you grab anything you like.`
        : `What is on disk is at or above ${target || 'the target'}, so nothing better will be sought.`,
    },
    // Seeking for a reason the target does not explain — today, the audio
    // language rule (ADR 0022): a German-only file under a profile that
    // requires English is not done at ANY quality, and "upgrading to 1080p"
    // beside a 1080p file would read as nonsense. The server renders the
    // reason; this row just says it.
    seeking: m.upgradeReason
      ? {
          word: `upgrading · ${m.upgradeReason}`,
          cls: 'qf-seeking',
          why: `${m.upgradeReason}. The profile requires it, and Curator is still looking — a release in the right language replaces this file even at the same or a lower quality.`,
        }
      : {
          word: `upgrading to ${target || 'better'}`,
          cls: 'qf-seeking',
          why: `Below ${target || 'the target'}, and the profile allows upgrades — Curator is still looking for better.`,
        },
    capped: {
      word: `below ${target || 'the target'} · upgrades off`,
      cls: 'qf-capped',
      why: `Below ${target || 'the target'} and staying there: this profile has upgrades switched off.`,
    },
  }
  const s = m.upgrade ? state[m.upgrade] : undefined

  // "Nothing on disk" is a fact about FILES. Reading it off an empty quality
  // string made this row contradict the Files table two panels down: an
  // adopted file whose name carries no quality tag has nothing recorded, and
  // that is not the same as not existing.
  if (m.upgrade === 'missing') {
    return (
      <div className="quality-facts">
        <span className="muted">nothing on disk yet</span>
      </div>
    )
  }

  // Count files, not episodes: a single file can contain several episodes.
  const measuredFiles = m.files.filter((f) => !f.copyId && f.facts)
  const facts = new Map<string, number>()
  for (const f of measuredFiles) facts.set(f.facts!, (facts.get(f.facts!) ?? 0) + 1)
  const foldMeasurements = m.kind === 'series' && measuredFiles.length > 1

  return (
    <div className="quality-facts">
      <span className="qf-pair">
        <span className="qf-label">on disk</span>
        {m.quality ? (
          <span
            className="pill pill-neutral"
            title="The weakest quality among this item's files — the one that decides whether it is still being hunted"
          >
            {m.quality}
          </span>
        ) : (
          <span
            className="muted"
            title="The file is on disk; Curator could not read it. That is not the same as the file being missing, and nothing here guesses."
          >
            on disk — Curator could not read this file
          </span>
        )}
      </span>

      {!foldMeasurements && facts.size > 0 && (
        <span className="qf-facts" title="Measured from the file itself, not from its name">
          {Array.from(facts.keys()).join('  ·  ')}
        </span>
      )}

      {m.discEnhancementLayer && (
        <span
          className="hdr-badge claim disc-master"
          data-testid="disc-master"
          title="What measurement has shown about this title's Dolby Vision disc master. Remux searches expect it, and a release that measures otherwise is flagged as a different master."
        >
          {m.discEnhancementLayer.toUpperCase()} on disc
        </span>
      )}

      {s && (
        <span className={`qf-state ${s.cls}`} title={s.why}>
          {s.word}
          {undetermined && (
            <span className="qf-undetermined" title={undetermined.why}>
              {' '}· {undetermined.word}
            </span>
          )}
        </span>
      )}
      {!s && undetermined && (
        <span className="qf-state qf-capped qf-undetermined" title={undetermined.why}>
          {undetermined.word}
        </span>
      )}
      {foldMeasurements && (
        <details className="qf-details">
          <summary>Measured details <span className="muted">· {measuredFiles.length} files</span></summary>
          <ul className="qf-measurements" tabIndex={0} aria-label="Measured file details">
            {Array.from(facts, ([fact, count]) => (
              <li key={fact}>
                <span>{fact}</span>
                <span className="qf-file-count">{count} {count === 1 ? 'file' : 'files'}</span>
              </li>
            ))}
          </ul>
        </details>
      )}
    </div>
  )
}

// ProvenanceBadge says where a file's recorded quality came from. A quality
// with no provenance is exactly the ambiguity ADR 0013 set out to remove, so
// every file row carries one.
function ProvenanceBadge({ f }: { f: MediaFileInfo }) {
  if (!f.provenanceLabel) return <span className="muted">—</span>
  const titles: Record<string, string> = {
    probe: 'Measured from the file itself.',
    filename: "Taken from the file's name, which nothing measured contradicted.",
    release: "Taken from the grabbed release's name, which nothing measured contradicted.",
    manual: 'Set by hand.',
    failed: 'Curator could not read this file. It is on disk; its quality is unknown.',
    implausible:
      "Curator read this file and what it says about itself cannot be true. It is not counted toward this item being satisfied, so the search continues.",
  }
  const cls =
    f.provenance === 'probe'
      ? 'prov-measured'
      : f.provenance === 'implausible'
        ? 'prov-implausible'
        : f.provenance === 'failed'
          ? 'prov-failed'
          : 'prov-claimed'
  return (
    <span className={`prov-badge ${cls}`} title={titles[f.provenance ?? ''] ?? ''}>
      {f.provenanceLabel}
    </span>
  )
}

function FileActions({ item, file, onDone, onDeleted }: { item: MediaItemDetail; file: MediaFileInfo; onDone: () => void; onDeleted: (message: string) => void }) {
  const qc = useQueryClient()
  const [dialog, setDialog] = useState<'delete' | 'report' | 'replace_bad' | 'replace_quality' | null>(null)
  const [moving, setMoving] = useState(false)
  const [reason, setReason] = useState('Reported by user')
  const [reasonCode, setReasonCode] = useState('user_reported_bad')
  const [blacklist, setBlacklist] = useState<boolean | null>(null)
  const [selectedEpisodes, setSelectedEpisodes] = useState<number[]>([])
  const [observationIds, setObservationIds] = useState<Record<number, string>>({})
  const [operation, setOperation] = useState<{ operationId: string; state: string } | null>(null)
  const [focusRevision, setFocusRevision] = useState(0)
  const generation = file.fileGeneration ?? ''
  const scopeFiles = item.files.filter((candidate) => {
    if ((candidate.copyId ?? 0) !== (file.copyId ?? 0)) return false
    if (item.kind === 'series') return selectedEpisodes.length > 0 && candidate.episodeIds.some((id) => selectedEpisodes.includes(id))
    if (!file.sourceGeneration && !file.sourceTransfer) return candidate.id === file.id
    return candidate.sourceGeneration === file.sourceGeneration && candidate.sourceTransfer === file.sourceTransfer
  })
  const observationEntries = Object.entries(observationIds)
  const observationQueries = useQueries({ queries: observationEntries.map(([, observationId]) => ({
    queryKey: ['replacement-observation', observationId],
    queryFn: () => getReplacementFileObservation(observationId),
    refetchInterval: (query: { state: { data?: { state?: string } } }) => query.state.data?.state === 'pending' ? 1000 : false,
  })) })
  const observationQueriesByFileID = mapReplacementObservationsByFileID(observationEntries, observationQueries)
  const observationsReady = scopeFiles.length > 0 && scopeFiles.every((candidate) => {
    const observationId = observationIds[candidate.id]
    if (!observationId) return false
    const state = observationQueriesByFileID.get(candidate.id)?.data?.state
    return state === 'ready' || (dialog === 'replace_bad' && state === 'absent')
  })
  const operationStatus = useQuery({
    queryKey: ['replacement-operation', operation?.operationId],
    queryFn: () => getReplacementOperation(operation!.operationId),
    enabled: Boolean(operation?.operationId),
    refetchInterval: (query) => ['complete', 'cancelled', 'failed'].includes(query.state.data?.state ?? '') ? false : 3000,
  })
  const markedStaleObservations = useRef(new Set<string>())
  useEffect(() => {
    for (const candidate of scopeFiles) {
      const observation = observationQueriesByFileID.get(candidate.id)?.data
      if (!observation || (observation.state !== 'stale' && observation.state !== 'failed') || markedStaleObservations.current.has(observation.observationId)) continue
      markedStaleObservations.current.add(observation.observationId)
      advanceLifecycleRevision({ item: item.id, file: candidate.id, generation: candidate.fileGeneration })
    }
  }, [scopeFiles, observationQueriesByFileID, item.id])
  const remove = useMutation({
    mutationFn: () => removeLibraryFile(item.id, file.id, { fromDisk: true }),
    onSuccess: (result) => { setDialog(null); onDeleted(result.note ?? 'File removed.'); onDone() },
  })
  const observe = useMutation({
    mutationFn: async () => Promise.all(scopeFiles.map((candidate) => {
      const reviewIdentity = { item: item.id, file: candidate.id, generation: candidate.fileGeneration }
      return startReplacementFileObservation(item.id, candidate.id, {
        requestId: stableLifecycleRequestId('observe', reviewIdentity, currentLifecycleRevision(reviewIdentity)),
        fileGeneration: candidate.fileGeneration ?? '',
      })
    })),
    onSuccess: (results) => setObservationIds(Object.fromEntries(scopeFiles.map((candidate, index) => [candidate.id, results[index].observationId]))),
    onError: (error) => {
      if (error instanceof ApiError && error.status === 409) {
        for (const candidate of scopeFiles) advanceLifecycleRevision({ item: item.id, file: candidate.id, generation: candidate.fileGeneration })
      }
    },
  })
  const report = useMutation({
    mutationFn: () => reportLibraryFile(item.id, file.id, { fileGeneration: generation, reasonCode, reason: reason.trim() }),
    onSuccess: () => { setFocusRevision((revision) => revision + 1); onDone(); void qc.invalidateQueries({ queryKey: ['library-lifecycle-review', item.id] }) },
  })
  const replace = useMutation({
    mutationFn: () => createReplacementOperation(item.id, {
      requestId: stableLifecycleRequestId('replace', { item: item.id, file: file.id, copy: file.copyId ?? 0, scope: item.kind === 'series' ? 'episodes' : 'download', episodes: [...selectedEpisodes].sort(), intent: dialog, blacklist, reasonCode, reason: reason.trim(), observations: scopeFiles.map((candidate) => [candidate.id, candidate.fileGeneration, observationIds[candidate.id]]) }),
      sourceGeneration: file.sourceGeneration || undefined, sourceTransfer: file.sourceTransfer,
      scope: item.kind === 'series' ? 'episodes' : 'download', copyId: file.copyId ?? 0,
      sourceFileId: file.id,
      episodeIds: item.kind === 'series' ? selectedEpisodes : undefined,
      intent: dialog === 'replace_quality' ? 'replace_quality' : 'replace_bad', blacklistSourceRelease: blacklist ?? false,
      reasonCode: dialog === 'replace_quality' ? 'quality_preference' : reasonCode, reason: reason.trim(),
      observedFiles: scopeFiles.map((candidate) => ({ id: candidate.id, fileGeneration: candidate.fileGeneration ?? '', observationId: observationIds[candidate.id] ?? '' })),
    }),
    onSuccess: (result) => {
      setOperation(result)
      setFocusRevision((revision) => revision + 1)
      void qc.invalidateQueries({ queryKey: ['library-item', String(item.id)] })
      void qc.invalidateQueries({ queryKey: ['library-lifecycle-review', item.id] })
    },
    onError: (error) => {
      if (error instanceof ApiError && error.status === 409) {
        for (const candidate of scopeFiles) advanceLifecycleRevision({ item: item.id, file: candidate.id, generation: candidate.fileGeneration })
      }
    },
  })
  const needsFreshObservation = observationQueries.some((query) => query.data?.state === 'stale' || query.data?.state === 'failed') ||
    (observe.isError && observe.error instanceof ApiError && observe.error.status === 409) ||
    (replace.isError && replace.error instanceof ApiError && replace.error.status === 409)
  useLayoutEffect(() => {
    if (focusRevision) document.querySelector<HTMLHeadingElement>('.action-dialog h2')?.focus({ preventScroll: true })
  }, [focusRevision])
  const begin = (kind: 'report' | 'replace_bad' | 'replace_quality', event: MouseEvent<HTMLButtonElement>) => {
    focusActionTrigger(event)
    setDialog(kind); setReason(kind === 'replace_quality' ? 'Upgrade quality' : 'Reported by user')
    setReasonCode(kind === 'replace_quality' ? 'quality_preference' : 'user_reported_bad')
    setBlacklist(null); setSelectedEpisodes([]); setObservationIds({}); setOperation(null)
    observe.reset(); replace.reset(); report.reset()
  }
  const refreshObservation = () => {
    for (const candidate of scopeFiles) advanceLifecycleRevision({ item: item.id, file: candidate.id, generation: candidate.fileGeneration })
    setObservationIds({})
    observe.reset(); replace.reset()
  }
  const episodeLabel = (id: number) => {
    for (const season of item.seasons) {
      const episode = season.episodes.find((candidate) => candidate.id === id)
      if (episode) return `S${String(season.number).padStart(2, '0')}E${String(episode.episodeNumber).padStart(2, '0')} · ${episode.title}`
    }
    return `Episode ${id}`
  }
  const stableSource = Boolean(file.sourceGuid && file.sourceIndexerId)
  const name = file.path.split('/').pop() || file.path

  return <>
    <div className="row-actions">
      <button onClick={(event) => begin('report', event)}>Report</button>
      <button onClick={(event) => begin('replace_bad', event)}>Mark bad &amp; replace</button>
      <button onClick={(event) => begin('replace_quality', event)}>Replace quality</button>
      <button onClick={(event) => { focusActionTrigger(event); setMoving(true) }}>Move to…</button>
      <button onClick={(event) => { focusActionTrigger(event); setDialog('delete') }}>Delete…</button>
    </div>
    {moving && <RematchDialog item={item} file={file} onClose={() => { setMoving(false); onDone() }} />}
    {dialog && <ActionDialog title={dialog === 'report' ? 'Report library file' : dialog === 'delete' ? 'Delete library file' : operation ? 'Replacement started' : 'Review replacement'} onClose={() => setDialog(null)}>
      <p className="mono">{name}</p>
      {dialog === 'delete' ? <>
        <p>Delete this file from disk and from the library?</p>
        <div className="row-actions"><button className="btn-danger" disabled={remove.isPending} onClick={() => remove.mutate()}>{remove.isPending ? 'Deleting…' : 'Delete file'}</button><button onClick={() => setDialog(null)}>Cancel</button></div>
        {remove.isError && <p className="error-text">{(remove.error as Error).message}</p>}
      </> : dialog === 'report' ? report.isSuccess ? <><ActionNotice>Report saved for review.</ActionNotice><button onClick={() => setDialog(null)}>Done</button></> : <>
        <p className="muted">A report creates a review flag only. It does not change quality, remove this file, or start a download.</p>
        <label>Reason code<select value={reasonCode} onChange={(event) => setReasonCode(event.target.value)}><option value="user_reported_bad">User reported a problem</option><option value="corrupt_media">Corrupt media</option><option value="wrong_content">Wrong content</option><option value="incomplete_media">Incomplete media</option></select></label>
        <label className="replacement-reason-field">What did you notice?<textarea value={reason} onChange={(event) => setReason(event.target.value)} /></label>
        <div className="row-actions"><button disabled={!reason.trim() || report.isPending} onClick={() => report.mutate()}>{report.isPending ? 'Saving…' : 'Save report'}</button><button onClick={() => setDialog(null)}>Cancel</button></div>
        {report.isError && <ActionNotice warning>{(report.error as Error).message}</ActionNotice>}
      </> : operation ? <>
        <p>Operation <code>{operation.operationId}</code> is {operationStatus.data?.state ?? operation.state}. It continues after this dialog closes.</p>
        {operationStatus.data && <p className="muted">Saved source blacklist choice: {operationStatus.data.blacklistSourceRelease ? 'yes' : 'no'}</p>}
        {operationStatus.data?.retryAttempts !== undefined && <p className="muted">Retry attempts: {operationStatus.data.retryAttempts}{operationStatus.data.nextAttemptAt ? ` · next retry ${new Date(operationStatus.data.nextAttemptAt).toLocaleString()}` : ''}</p>}
        {operationStatus.data?.blockedWarning && <ActionNotice warning>This operation has been blocked for more than 30 minutes.</ActionNotice>}
        {(operationStatus.data?.lastError || operationStatus.isError) && <ActionNotice warning>{operationStatus.data?.lastError || (operationStatus.error as Error).message}</ActionNotice>}
        <button onClick={() => setDialog(null)}>Done</button>
      </> : <>
        <p className="muted">Curator hashes the current file in the background. Confirm only after the exact file observation is ready.</p>
        {!observationsReady ? <>
          {item.kind === 'series' && <fieldset><legend>Episodes to replace</legend>{file.episodeIds.map((id) => <label key={id} className="inline"><input type="checkbox" checked={selectedEpisodes.includes(id)} onChange={(event) => { setSelectedEpisodes((current) => event.target.checked ? [...current, id] : current.filter((value) => value !== id)); setObservationIds({}) }} />{episodeLabel(id)}</label>)}</fieldset>}
          <p className="muted">This review covers {scopeFiles.length} current source file{scopeFiles.length === 1 ? '' : 's'} in the selected scope.</p>
          <button disabled={observe.isPending || scopeFiles.length === 0 || (item.kind === 'series' && selectedEpisodes.length === 0)} onClick={() => observe.mutate()}>{observe.isPending ? 'Preparing review…' : scopeFiles.length === 0 ? 'Choose episodes first' : `Prepare ${scopeFiles.length} file review${scopeFiles.length === 1 ? '' : 's'}`}</button>
          {needsFreshObservation && <button onClick={refreshObservation}>Prepare a fresh file review</button>}
          {observe.isError && <p className="error-text">{(observe.error as Error).message}</p>}
          {observationQueries.map((query, index) => query.data && query.data.state !== 'pending' && query.data.state !== 'ready' ? <p className="error-text" key={index}>{query.data.error || 'A reviewed file changed; refresh and prepare the source scope again.'}</p> : null)}
        </> : <>
          <p>Reviewed all {scopeFiles.length} files in the selected source scope.</p>
          {observationQueries.some((query) => query.data?.state === 'absent') && <ActionNotice warning>One selected library file is absent on storage whose identity was verified by an earlier present-file observation. Marking it bad will remove only its stale library record and continue within the selected scope.</ActionNotice>}
          <fieldset><legend>Also blacklist this whole source release?</legend>
            <label className="inline"><input type="radio" name={`blacklist-${file.id}`} checked={blacklist === false} onChange={() => setBlacklist(false)} />No, exclude it only from this request</label>
            <label className="inline"><input type="radio" name={`blacklist-${file.id}`} checked={blacklist === true} disabled={!stableSource} onChange={() => setBlacklist(true)} />Yes, blacklist the exact source release</label>
          </fieldset>
          {!stableSource && <p className="muted">No stable indexer release ID is recorded, so global blacklisting is unavailable.</p>}
          <label className="replacement-reason-field">Reason<textarea value={reason} onChange={(event) => setReason(event.target.value)} /></label>
          <div className="row-actions"><button disabled={replace.isPending || !reason.trim() || blacklist === null || (item.kind === 'series' && selectedEpisodes.length === 0)} onClick={() => replace.mutate()}>{replace.isPending ? 'Starting…' : dialog === 'replace_quality' ? 'Start quality replacement' : 'Confirm bad & replace'}</button><button onClick={() => setDialog(null)}>Cancel</button></div>
          {replace.isError && <ActionNotice warning>{(replace.error as Error).message}</ActionNotice>}
        </>}
      </>}
    </ActionDialog>}
  </>
}

function LifecycleReviewPanel({ item }: { item: MediaItemDetail }) {
  const qc = useQueryClient()
  const review = useQuery({
    queryKey: ['library-lifecycle-review', item.id],
    queryFn: () => getLibraryLifecycleReview(item.id),
    refetchInterval: (query) => query.state.data?.operations.some((op) => !['complete', 'cancelled', 'failed'].includes(op.state)) ? 5000 : false,
  })
  const resolve = useMutation({
    mutationFn: ({ flagId, generation }: { flagId: number; generation: string }) => resolveLibraryReviewFlag(item.id, flagId, generation),
    onSuccess: () => { void qc.invalidateQueries({ queryKey: ['library-lifecycle-review', item.id] }) },
  })
  const operations = review.data?.operations ?? []
  const reports = review.data?.openReports ?? []
  if (review.isLoading || (!operations.length && !reports.length && !review.isError)) return null
  return <section className="panel item-lifecycle-review" aria-labelledby="lifecycle-review-title">
    <h2 id="lifecycle-review-title">Replacement activity and reports</h2>
    {review.isError && <p className="error-text">Could not load lifecycle review: {(review.error as Error).message}</p>}
    {operations.length > 0 && <div>
      <h3>Replacement operations</h3>
      <ul className="result-list">{operations.map((op) => <li className="result-note" key={op.operationId}>
        <strong>{op.intent === 'replace_bad' ? 'Bad-source replacement' : 'Quality replacement'} · {op.state.replaceAll('_', ' ')}</strong>
        <div className="muted">Operation {op.operationId} · {op.scope}{op.copyId ? ` · copy ${op.copyId}` : ''}{op.episodeIds?.length ? ` · episodes ${op.episodeIds.join(', ')}` : ''}</div>
        <div className="muted">Saved source blacklist choice: {op.blacklistSourceRelease ? 'yes' : 'no'}</div>
        {op.retryAttempts ? <div className="muted">Retry attempts: {op.retryAttempts}{op.nextAttemptAt ? ` · next attempt ${new Date(op.nextAttemptAt).toLocaleString()}` : ''}</div> : null}
        {op.blockedWarning ? <div className="error-text">This operation has been blocked for more than 30 minutes.</div> : null}
        {op.lastError ? <div className="error-text">{op.lastError}</div> : null}
      </li>)}</ul>
    </div>}
    {reports.length > 0 && <div>
      <h3>Open file reports</h3>
      <ul className="result-list">{reports.map((flag) => {
        const file = item.files.find((candidate) => candidate.id === flag.mediaFileId && candidate.fileGeneration === flag.fileGeneration)
        return <li className="result-note" key={flag.id}>
          <strong>{file?.path ?? `Removed or changed file ${flag.mediaFileId}`} · {flag.reasonCode.replaceAll('_', ' ')}</strong>
          <div>{flag.reason}</div>
          <div className="muted">Reported {new Date(flag.createdAt).toLocaleString()}{!file ? ' · the original file generation is no longer current' : ''}</div>
          <button disabled={resolve.isPending}
            onClick={() => resolve.mutate({ flagId: flag.id, generation: flag.fileGeneration })}>Resolve report</button>
        </li>
      })}</ul>
      {resolve.isError && <p className="error-text">{(resolve.error as Error).message}</p>}
    </div>}
  </section>
}

// Keep pagination local to the item. Refreshes preserve the viewer's page;
// shrinking the list clamps it, and switching items remounts this panel.
function FilesPanel({ item: m, onChanged }: { item: MediaItemDetail; onChanged: () => void }) {
  const [deletedNotice, setDeletedNotice] = useState('')
  const filesSummary = useRef<HTMLElement>(null)
  const [page, setPage] = useState(0)
  const [pageSize, setPageSize] = useState(25)
  const [navigation, setNavigation] = useState(0)
  const pageControls = useRef<HTMLDivElement>(null)
  const currentPage = clampPage(page, m.files.length, pageSize)
  const visibleFiles = sliceForPage(m.files, currentPage, pageSize)
  useEffect(() => { setPage(currentPage) }, [currentPage])
  // Only explicit pagination moves the viewport; query refreshes never do.
  useLayoutEffect(() => {
    if (navigation === 0) return
    pageControls.current?.focus({ preventScroll: true })
    pageControls.current?.scrollIntoView({ block: 'center', behavior: 'instant' })
  }, [navigation])
  const changePage = (next: number) => {
    setPage(next)
    setNavigation((revision) => revision + 1)
  }

  return (
    <section className="panel item-files">
      {deletedNotice && <ActionDialog title="File deletion result" returnFocus={filesSummary} onClose={() => setDeletedNotice('')}><p role="status">{deletedNotice}</p></ActionDialog>}
      <LifecycleReviewPanel item={m} />
      <details>
        <summary ref={filesSummary} className="item-section-summary"><h2>Files <span className="muted">({m.files.length})</span></h2></summary>
        {m.files.length === 0 ? (
          <p className="muted">
            No files on disk yet. Run a disk scan from the Library page once the folder has
            content.
          </p>
        ) : (
          <>
            <div className="lib-pager-bar" ref={pageControls} tabIndex={-1} role="group" aria-label="File pagination">
              <PageSizePicker size={pageSize} label="Files per page" onChange={(size) => {
                setPageSize(size)
                changePage(0)
              }} />
              <Pager page={currentPage} size={pageSize} total={m.files.length} onPage={changePage} />
            </div>
            <div className="item-files-table">
              <table>
                <thead>
                  <tr>
                    <th>Path</th>
                    <th>Quality</th>
                    <th>How we know</th>
                    <th>Size</th>
                    <th>Episodes</th>
                    {m.copies.length > 0 && <th>Copy</th>}
                    <th></th>
                  </tr>
                </thead>
                <tbody>
                  {visibleFiles.map((f) => (
                    <tr key={f.id} className={f.implausible ? 'row-implausible' : ''}>
                      <td className="mono">
                        {f.path}
                        {f.facts ? <div className="file-facts">{f.facts}</div> : null}
                        {f.dolbyVision ? (
                          <details className="file-dovi">
                            <summary>Dolby Vision · {f.dolbyVision.label}</summary>
                            <div className="probe-evidence">
                              <DolbyVisionFacts dv={f.dolbyVision} />
                            </div>
                          </details>
                        ) : null}
                        {/* The reason goes next to the file, not in a tooltip. A
                            badge saying "does not add up" without the arithmetic
                            is just a shrug with better typography. */}
                        {f.implausible ? (
                          <div className="error-text">✕ {f.implausible}</div>
                        ) : null}
                      </td>
                      <td>
                        {f.quality ? (
                          <span className="pill pill-neutral">{f.quality}</span>
                        ) : (
                          <span className="muted">unknown</span>
                        )}
                      </td>
                      <td>
                        <ProvenanceBadge f={f} />
                      </td>
                      <td className="muted">{fmtBytes(f.size)}</td>
                      <td className="muted">{f.episodeIds.length || '—'}</td>
                      {m.copies.length > 0 && (
                        <td className="muted">
                          {f.copyId
                            ? (m.copies.find((c) => c.id === f.copyId)?.name || `copy ${f.copyId}`)
                            : 'main'}
                        </td>
                      )}
                      <td>
                        <FileActions
                          item={m}
                          file={f}
                          onDone={onChanged}
                          onDeleted={setDeletedNotice}
                        />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            {pageSize > 0 && m.files.length > pageSize && (
              <div className="lib-pager-bar">
                <Pager page={currentPage} size={pageSize} total={m.files.length} onPage={changePage} />
              </div>
            )}
          </>
        )}
      </details>
    </section>
  )
}

export function MediaDetailPage() {
  const { id } = useParams({ from: '/library/$id' })
  const location=useLocation()
  const search = useSearch({ from: '/library/$id' })
  const navigate = useNavigate()
  const qc = useQueryClient()
  const [confirming, setConfirming] = useState(false)
  const [editing, setEditing] = useState(search.assignFolder === true)
  const [importing, setImporting] = useState(false)
  const [rematching, setRematching] = useState(false)
  const [matchQuery, setMatchQuery] = useState<string | null>(null)
  const [matchSearch, setMatchSearch] = useState('')
  const matches = useQuery({
    queryKey: ['movie-match', matchSearch],
    queryFn: () => searchMetadata('movie', matchSearch),
    enabled: matchQuery !== null && !!matchSearch,
  })
  const correctMatch = useMutation({
    mutationFn: (match: {previousTmdbId: number; tmdbId: number}) => refreshLibraryItem(Number(id), match),
    onSuccess: () => {
      setMatchQuery(null)
      void qc.invalidateQueries({queryKey: ['library-item', id]})
      void qc.invalidateQueries({queryKey: ['library']})
      void qc.invalidateQueries({queryKey: ['pipeline']})
      setAutoMsg('Metadata match updated.')
    },
  })
  // Offload… target: the title, one season or one episode.
  const [offloading, setOffloading] = useState<{ request: OffloadRequest; label: string; operation?: OffloadOperation } | null>(null)
  // Interactive search target: null = closed. copyId selects an additional
  // quality copy or book edition; zero/absent is the primary target.
  const [searching, setSearching] = useState<{
    season?: number
    episode?: number
    copyId?: number
    label?: string
  } | null>(null)
  // Season disclosure state. Season 1 opens by default; anything the user
  // toggles is remembered for the life of the page.
  const [openSeasons, setOpenSeasons] = useState<Record<number, boolean>>({})

  const item = useQuery({
    queryKey: ['library-item', id],
    queryFn: () => getLibraryItem(Number(id)),
  })
  // The status panel's own query (same key, one request): which unticked
  // seasons the series' mode selects but that have aired episodes missing.
  // The server decides that, so the Seasons list and the panel agree.
  const itemStatus = useQuery({
    queryKey: ['item-status', Number(id)],
    queryFn: () => getItemStatus(Number(id)),
    refetchInterval: (q) => statusPollMs(q.state.data),
    enabled: item.data?.kind === 'series',
  })
  const seasonMatch=/^#?season-(\d+)$/.exec(location.hash)
  const requestedSeason=seasonMatch?Number(seasonMatch[1]):undefined
  const seasonReady=requestedSeason!==undefined&&item.data?.seasons.some(season=>season.number===requestedSeason)
  useLayoutEffect(()=>{
    if(!seasonReady||requestedSeason===undefined)return
    setOpenSeasons(previous=>({...previous,[requestedSeason]:true}))
    const node=document.getElementById(`season-${requestedSeason}`)
    const disclosure=node?.closest('details');if(disclosure)disclosure.open=true
    const frame=requestAnimationFrame(()=>{node?.scrollIntoView({block:'start'});node?.querySelector<HTMLButtonElement>('.season-toggle')?.focus({preventScroll:true})})
    return()=>cancelAnimationFrame(frame)
  },[id,location.hash,seasonReady,requestedSeason])
  const profiles = useQuery({ queryKey: ['profiles'], queryFn: getProfiles })
  const queue = useQuery({ queryKey: ['queue'], queryFn: getQueue, refetchInterval: 15_000 })

  const del = useMutation({
    mutationFn: () => deleteLibraryItem(Number(id)),
    onSuccess: () => navigate({ to: '/' }),
  })
  const [autoNotice, setAutoNotice] = useState({ message: '', revision: 0 })
  const setAutoMsg = (message: string) => setAutoNotice((previous) => ({ message, revision: previous.revision + 1 }))
  const auto = useMutation({
    mutationFn: () => autoSearchItem(Number(id)),
    onSuccess: (res) => {
      setAutoMsg(describeAutoSearch(res))
      // A grab changes the queue and the item's wanted state; both are on
      // screen, so neither should wait for the next poll to catch up.
      if (res.grabbed > 0) {
        void qc.invalidateQueries({ queryKey: ['library-item', id] })
        void qc.invalidateQueries({ queryKey: ['queue'] })
      }
    },
    onError: (e) => setAutoMsg(`✕ ${(e as Error).message}`),
  })
  // Re-measure the files. The scan's already-probed cache is right for a
  // routine sweep, but it leaves no way back for a file whose probe failed
  // for a reason outside the file — a permission since fixed, a mount that
  // was not up. "Try again" has to be something a person can ask for.
  const reprobe = useMutation({
    mutationFn: () => reprobeLibraryItem(Number(id)),
    onSuccess: (res) => {
      setAutoMsg(
        res.files === 0
          ? 'No files to measure yet — run a disk scan first.'
          : `Measuring ${res.files} file(s) in the background; the Files table updates as they land.`,
      )
      void qc.invalidateQueries({ queryKey: ['library-item', id] })
    },
    onError: (e) => setAutoMsg(`✕ ${(e as Error).message}`),
  })
  const rescan = useMutation({
    mutationFn: () => rescanManualEntry(Number(id)),
    onSuccess: (item) => {
      void qc.invalidateQueries({ queryKey: ['library-item', id] })
      void qc.invalidateQueries({ queryKey: ['library'] })
      const eps = item.seasons.reduce((n, s) => n + s.episodes.length, 0)
      setAutoMsg(`Folder re-read — ${eps} episode${eps === 1 ? '' : 's'} known.`)
    },
  })
  const refresh = useMutation({
    mutationFn: () => refreshLibraryItem(Number(id)),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['library-item', id] })
      void qc.invalidateQueries({ queryKey: ['library'] })
      setAutoMsg('Metadata refreshed from the provider.')
    },
    onError: (e) => setAutoMsg(`✕ ${(e as Error).message}`),
  })

  // Granular monitoring. These checkboxes are OPTIMISTIC on purpose: they are
  // controlled by server state, so without this the box does not move until a
  // round-trip completes, and a control that does not respond to a click reads
  // as a control that does not work. The old version also swallowed errors
  // entirely — a failed request left the box exactly where it started with no
  // message, which is indistinguishable from "this feature is missing".
  const monitorSeason = useMutation({
    mutationFn: (v: { season: number; monitored: boolean }) =>
      setSeasonMonitored(Number(id), v.season, v.monitored),
    onMutate: async (v) => {
      const key = ['library-item', id]
      // Cancel in-flight refetches first: one landing after this write would
      // overwrite the optimistic value with the state we are changing away
      // from, and the box would visibly snap back.
      await qc.cancelQueries({ queryKey: key })
      const previous = qc.getQueryData<MediaItemDetail>(key)
      if (previous) {
        qc.setQueryData<MediaItemDetail>(key, {
          ...previous,
          seasons: previous.seasons.map((s) =>
            s.number === v.season
              ? {
                  ...s,
                  monitored: v.monitored,
                  // Unmonitoring a season cascades to its episodes server-side;
                  // show that immediately rather than half a state.
                  episodes: s.episodes.map((e) => ({ ...e, monitored: v.monitored })),
                }
              : s,
          ),
        })
      }
      return { previous }
    },
    onSuccess: (detail) => {
      qc.setQueryData(['library-item', id], detail)
      void qc.invalidateQueries({ queryKey: ['wanted'] })
      void qc.invalidateQueries({ queryKey: ['library'] })
    },
    onError: (e, _v, ctx) => {
      if (ctx?.previous) qc.setQueryData(['library-item', id], ctx.previous)
      setAutoMsg(`✕ could not change season monitoring: ${(e as Error).message}`)
    },
  })
  const monitorEpisode = useMutation({
    mutationFn: (v: { episodeId: number; monitored: boolean }) =>
      setEpisodeMonitored(Number(id), v.episodeId, v.monitored),
    onMutate: async (v) => {
      const key = ['library-item', id]
      // Cancel in-flight refetches first: one landing after this write would
      // overwrite the optimistic value with the state we are changing away
      // from, and the box would visibly snap back.
      await qc.cancelQueries({ queryKey: key })
      const previous = qc.getQueryData<MediaItemDetail>(key)
      if (previous) {
        qc.setQueryData<MediaItemDetail>(key, {
          ...previous,
          seasons: previous.seasons.map((s) => ({
            ...s,
            episodes: s.episodes.map((e) =>
              e.id === v.episodeId ? { ...e, monitored: v.monitored } : e,
            ),
          })),
        })
      }
      return { previous }
    },
    onSuccess: (detail) => {
      qc.setQueryData(['library-item', id], detail)
      void qc.invalidateQueries({ queryKey: ['wanted'] })
      void qc.invalidateQueries({ queryKey: ['library'] })
    },
    onError: (e, _v, ctx) => {
      if (ctx?.previous) qc.setQueryData(['library-item', id], ctx.previous)
      setAutoMsg(`✕ could not change episode monitoring: ${(e as Error).message}`)
    },
  })

  // An unmonitored season that should be acquired — a later season under First
  // season only, or any unticked season with aired episodes missing.
  // "Monitor and search" ticks it and searches, in one click, and says what
  // happened.
  const monitorAndSearch = useMutation({
    mutationFn: async (v: { season: number; label: string }) => {
      await setSeasonMonitored(Number(id), v.season, true)
      return autoSearchItem(Number(id))
    },
    onSuccess: (res, v) => {
      setAutoMsg(`${v.label} monitored. ${describeAutoSearch(res)}`)
      void qc.invalidateQueries({ queryKey: ['library-item', id] })
      void qc.invalidateQueries({ queryKey: ['item-status'] })
      void qc.invalidateQueries({ queryKey: ['library'] })
      void qc.invalidateQueries({ queryKey: ['wanted'] })
    },
    onError: (e, v) => setAutoMsg(`✕ could not monitor and search ${v.label}: ${(e as Error).message}`),
  })

  // Re-acquire: clears Offloaded inside the scope, monitors it and searches at
  // the current profile. The answer is on screen at once (the page notice).
  const reacq = useMutation({
    mutationFn: (v: { request: OffloadRequest; label: string }) => reacquire(Number(id), v.request),
    onSuccess: (res, v) => {
      setAutoMsg(res.cleared
        ? `Re-acquire of ${v.label}: ${res.state === 'searching' ? 'searching at the current profile' : res.state.replace('_', ' ')}.`
        : `${v.label} is not offloaded: ${res.state.replace('_', ' ')}.`)
      void qc.invalidateQueries({ queryKey: ['library-item', id] })
      void qc.invalidateQueries({ queryKey: ['library'] })
      void qc.invalidateQueries({ queryKey: ['wanted'] })
      void qc.invalidateQueries({ queryKey: ['item-status'] })
    },
    onError: (e, v) => setAutoMsg(`✕ could not re-acquire ${v.label}: ${(e as Error).message}`),
  })

  if (item.isLoading) return <p className="muted">Loading…</p>
  if (item.isError || !item.data) return <div className="banner warning">Item not found.</div>

  const m = item.data
  const fileCount = m.files.length
  const profile = profiles.data?.find((p) => p.id === m.qualityProfileId)
  const profileName = profile?.name
  const profileSentence = profile?.sentence
  const inFlight =
    queue.data?.filter(
      (q) => q.mediaItemId === m.id && ACTIVE_DOWNLOAD_STATES.includes(q.state),
    ).length ?? 0
  const links = externalLinks(m)

  // Completeness: for series count monitored episodes aired to date.
  const today = new Date().toISOString().slice(0, 10)
  let epAired = 0
  let epHave = 0
  for (const season of m.seasons) {
    for (const e of season.episodes) {
      if (e.monitored && e.airDate && e.airDate <= today) {
        epAired++
        if (e.hasFile) epHave++
      }
    }
  }
  const comp = completeness(m.kind, epHave, epAired, fileCount)
  let offloadedEpisodes = 0
  let allEpisodes = 0
  for (const season of m.seasons) {
    for (const e of season.episodes) {
      allEpisodes++
      if (e.offloaded) offloadedEpisodes++
    }
  }
  const canOffload = (m.kind === 'movie' || m.kind === 'series') && (!m.offloaded || m.files.length > 0 || offloadedEpisodes < allEpisodes)

  return (
    <>
      <p style={{ marginTop: 0 }}>
        <Link to="/" className="muted">
          ← Library
        </Link>
      </p>
      <div className="detail-head">
        {m.posterPath ? (
          <img className="detail-poster" src={posterUrl(m.posterPath)} alt="" />
        ) : (
          <div className="poster-fallback detail-poster">{m.title.slice(0, 1)}</div>
        )}
        <div className="detail-info">
          <h1>
            {m.title} <span className="muted title-years">({airedYears(m, iso(new Date())) || '—'})</span>
          </h1>
          <div className="detail-facts muted">
            <span className="pill pill-neutral">
              {m.kind === 'book'
                ? (m.bookTypes ?? [m.bookType ?? 'ebook']).join(' + ')
                : m.kind}
            </span>
            {m.author && <span>by {m.author}</span>}
            {m.status && <span>{m.status}</span>}
            {m.runtime > 0 && <span>{m.runtime} min</span>}
            {m.genres.length > 0 && <span>{m.genres.join(', ')}</span>}
          </div>
          <AvailabilityBadge value={m.availability} checked />
          <p className="muted small">Availability covers the primary copy and known aired regular episodes.</p>
          <p className="detail-overview">{m.overview}</p>

          <div className="fact-grid">
            <div className="fact-label">Location</div>
            <div>
              {m.path ? (
                <code className="path-chip" title="The folder this item's files live in (or will land in on import)">
                  {m.path}
                </code>
              ) : (
                <span className="muted">no folder assigned — set one via Edit</span>
              )}
            </div>

            <div className="fact-label">Status</div>
            <div className="fact-pills">
              <span className={`pill ${m.monitored ? 'pill-ok' : 'pill-neutral'}`}>
                {m.monitored ? 'monitored' : 'unmonitored'}
              </span>
              {m.kind === 'movie' && m.offloaded && <span className="pill pill-warning" title="Files deleted on purpose; the title is kept. Re-acquire to get it back.">offloaded</span>}
              {m.kind === 'series' && offloadedEpisodes > 0 && (
                <span className="pill pill-warning" title="Files deleted on purpose; the titles are kept. Re-acquire to get them back.">
                  {offloadedEpisodes === allEpisodes ? 'offloaded' : `${offloadedEpisodes} episode${offloadedEpisodes === 1 ? '' : 's'} offloaded`}
                </span>
              )}
              {m.kind === 'series' && <span className="muted">{monitorLabel(m.monitor)}</span>}
              <span
                className={`pill ${comp.cls}`}
                title={
                  m.kind === 'series'
                    ? 'Monitored episodes aired to date that are on disk'
                    : 'Whether the item is on disk'
                }
              >
                {comp.total === 0 ? 'nothing aired yet' : `${comp.have}/${comp.total} on disk`}
              </span>
              {inFlight > 0 && (
                <Link to="/activity" className="pill pill-info" title="Downloads in flight for this item">
                  ↓ {inFlight} downloading
                </Link>
              )}
            </div>

            <div className="fact-label">Quality</div>
            <QualityFacts m={m} profile={profile} />

            <div className="fact-label">Profile</div>
            <div>
              {profileName ?? `#${m.qualityProfileId}`}
              {/* The sentence comes from the server, rendered from the profile
                  itself (ADR 0014). The old model needed an apology here —
                  a profile called "Any" that stopped upgrading at 1080p had to
                  be explained — and a model the UI has to apologise for is the
                  wrong model. Deleting the apology was part of the fix. */}
              {profileSentence ? <span className="muted"> — {profileSentence}</span> : null}
            </div>

            <div className="fact-label">Download priority</div>
            <div>
              {downloadPriorityLabel(m.downloadPriority)}{' '}
              <span className="muted">
                {m.downloadPriorityOverride === null ? '(from profile)' : '(item override)'}
              </span>
            </div>

            {(m.ratings.length > 0 || m.ratingVotes > 0) && (
              <>
                <div className="fact-label">Ratings</div>
                <div className="fact-pills">
                  {(m.ratings.length > 0
                    ? m.ratings
                    : [{ source: m.kind === 'book' ? 'openlibrary' : 'tmdb', value: m.rating, votes: m.ratingVotes, scale: m.kind === 'book' ? 5 : 10 }]
                  ).map((r) => (
                    <span
                      key={r.source}
                      className="rating-chip"
                      title={r.votes ? `${r.votes.toLocaleString()} votes` : undefined}
                    >
                      <span className="rating-source">{RATING_SOURCE_LABELS[r.source] ?? r.source}</span>{' '}
                      ★ {fmtRatingValue(r)}
                      {r.votes ? <span className="muted"> ({r.votes.toLocaleString()})</span> : null}
                    </span>
                  ))}
                </div>
              </>
            )}

            {(links.length > 0 || m.ids.isbn13) && (
              <>
                <div className="fact-label">Links</div>
                <div className="fact-pills">
                  {links.map((l) => (
                    <a key={l.label} href={l.href} target="_blank" rel="noreferrer">
                      {l.label} ↗
                    </a>
                  ))}
                  {m.ids.isbn13 && <span className="muted mono">ISBN {m.ids.isbn13}</span>}
                </div>
              </>
            )}
          </div>

          <div className="detail-actions">
            <button
              className="btn-accent"
              title="Search all indexers and grab the best accepted release automatically"
              disabled={auto.isPending}
              onClick={() => auto.mutate()}
            >
              {auto.isPending ? 'Searching…' : 'Auto search'}
            </button>
            {m.kind === 'movie' && (
              <button onClickCapture={focusActionTrigger} onClick={() => setSearching({})}>Interactive search</button>
            )}
            <button onClickCapture={focusActionTrigger} onClick={() => setImporting(true)}>Import file…</button>
            {m.files.length > 0 && <button onClickCapture={focusActionTrigger} onClick={() => setRematching(true)}>Re-match…</button>}
            {m.kind === 'movie' && m.source === 'tmdb' && !m.files.length && <button onClickCapture={focusActionTrigger} onClick={() => {
              correctMatch.reset(); setMatchQuery(m.title); setMatchSearch(m.title)
            }}>Correct metadata match…</button>}
            {canOffload && (
              <button onClickCapture={focusActionTrigger} title="Delete the files and keep the title; Re-acquire gets it back"
                onClick={() => setOffloading({ request: { scope: 'item' }, label: m.title })}>Offload…</button>
            )}
            {((m.kind === 'movie' && m.offloaded) || (m.kind === 'series' && offloadedEpisodes > 0)) && (
              <button className="btn-accent" disabled={reacq.isPending} title="Clear Offloaded, monitor it again and search at the current profile"
                onClick={() => reacq.mutate({ request: { scope: 'item' }, label: m.title })}>
                {reacq.isPending ? 'Re-acquiring…' : 'Re-acquire'}
              </button>
            )}
            <button onClickCapture={focusActionTrigger} onClick={() => setEditing(true)}>Edit</button>
            {m.kind !== 'book' && (
              <button
                title="Read the files again and record what is actually in them — resolution, codec, HDR, audio. Use this after fixing a permission or a mount that made a probe fail."
                disabled={reprobe.isPending}
                onClick={() => reprobe.mutate()}
              >
                {reprobe.isPending ? 'Measuring…' : 'Re-measure files'}
              </button>
            )}
            {/* A manual entry has no provider to refresh against (ADR 0012
                §3), so the button is absent rather than present-and-failing.
                What replaces it for a series is a folder rescan: for a record
                with no metadata, the files are the metadata. */}
            {m.source === 'manual' ? (
              m.kind === 'series' && (
                <button
                  title="Re-read this folder for episodes that have appeared. Never removes any — a missing file is the normal state of a monitored episode."
                  disabled={rescan.isPending}
                  onClick={() => rescan.mutate()}
                >
                  {rescan.isPending ? 'Rescanning…' : 'Rescan folder'}
                </button>
              )
            ) : (
              <button
                title="Re-fetch metadata from the provider (new episodes, poster, rating, …)"
                disabled={refresh.isPending}
                onClick={() => refresh.mutate()}
              >
                {refresh.isPending ? 'Refreshing…' : 'Refresh metadata'}
              </button>
            )}
            {!confirming ? (
              <button onClick={() => setConfirming(true)}>Remove from library</button>
            ) : (
              <>
                <button className="btn-danger" onClick={() => del.mutate()} disabled={del.isPending}>
                  Confirm remove (files on disk are kept)
                </button>
                <button onClick={() => setConfirming(false)}>Cancel</button>
              </>
            )}
          </div>
        </div>
      </div>

      {autoNotice.message && <ActionNotice revision={autoNotice.revision}>{autoNotice.message}</ActionNotice>}

      {editing && (
        <EditPanel
          item={m}
          repairLocation={search.assignFolder === true}
          onClose={() => setEditing(false)}
          onSaved={setAutoMsg}
        />
      )}

      <ItemStatusPanel
        key={`status-${m.id}`}
        itemId={m.id}
        kind={m.kind}
        onInteractiveSearch={(t) => setSearching(t)}
      />

      {m.kind !== 'book' && <IdentityPanel key={m.id} item={m} />}

      {m.kind === 'book' ? (
        <BookEditionsPanel
          item={m}
          onSearch={(copyId, bookType) => setSearching({
            copyId: copyId || undefined,
            label: bookType === 'audiobook' ? 'audiobook' : 'ebook',
          })}
        />
      ) : (
        <CopiesPanel item={m} />
      )}

      {importing && <ImportFileDialog item={m} onClose={() => setImporting(false)} />}
      {matchQuery !== null && <ActionDialog title={`Correct metadata match for ${m.title}`} onClose={() => setMatchQuery(null)}>
        <p>Current TMDB movie ID {m.ids.tmdb}. Choose the movie to associate with this library entry.</p>
        <form onSubmit={e => { e.preventDefault(); setMatchSearch(matchQuery.trim()) }}>
          <label>Movie title <input value={matchQuery} onChange={e => setMatchQuery(e.target.value)} /></label>
          <button disabled={!matchQuery.trim()}>Search TMDB</button>
        </form>
        {matches.isFetching && <p role="status">Searching…</p>}
        {matches.error && <p role="alert">{matches.error.message}</p>}
        {matches.data?.length === 0 && <p>No matching movies.</p>}
        <ul>{matches.data?.filter(r => r.tmdbId > 0).map(r => <li key={r.tmdbId}>
          {r.title} {r.year || ''} · TMDB {r.tmdbId}{' '}
          <button disabled={r.inLibrary || r.tmdbId === m.ids.tmdb || correctMatch.isPending} onClick={() => correctMatch.mutate({previousTmdbId: m.ids.tmdb, tmdbId: r.tmdbId})}>{r.inLibrary ? 'In library' : 'Use this match'}</button>
        </li>)}</ul>
        {correctMatch.error && <p role="alert">{correctMatch.error.message}</p>}
      </ActionDialog>}
      {rematching && <RematchDialog item={m} onClose={() => setRematching(false)} />}
      <OffloadOperations itemId={m.id} onOpen={(op) => setOffloading({
        request: { scope: op.scope, season: op.season, episodeId: op.episodeId },
        label: op.label ?? m.title,
        operation: op,
      })} />
      {offloading && <OffloadDialog itemId={m.id} title={offloading.label} request={offloading.request} initialOperation={offloading.operation} onClose={() => setOffloading(null)} />}

      {searching && (
        <ReleaseSearch
          mediaItemId={m.id}
          season={searching.season}
          episode={searching.episode}
          copyId={searching.copyId}
          label={searching.label}
          seasons={m.kind === 'series' ? m.seasons : undefined}
          onScopeChange={(scope) => setSearching({ ...scope, copyId: searching.copyId })}
          onClose={() => setSearching(null)}
        />
      )}

      <TitleStorageActivity itemId={m.id} reacquiring={reacq.isPending}
        onReacquire={(request, label) => reacq.mutate({ request, label })} />
      {m.kind === 'series' && (
        <section className="panel item-seasons">
          <details key={m.id}>
            <summary className="item-section-summary"><h2>Seasons <span className="muted">({m.seasons.length})</span></h2></summary>
            {/* Deliberately NOT <details>/<summary>. The season row carries two
                controls — the monitor checkbox and Search pack — and interactive
                content inside a <summary> is invalid HTML (a <summary> is
                exposed as a button, and you cannot nest a checkbox in a button).
                Chromium tolerated it; WebKit does not, so on Safari the season
                monitor toggle simply could not be clicked. A disclosure we own
                behaves the same everywhere. */}
            {m.seasons.map((s) => {
              const have = s.episodes.filter((e) => e.hasFile).length
              const open = openSeasons[s.number] ?? false
              const label = s.number === 0 ? 'Specials' : `Season ${s.number}`
              // The season flag only means "new episodes inherit it"; what is offloaded is
              // each episode's own flag (a re-acquired episode of a flagged season is wanted).
              const { episodes: episodesOffloaded, fully: seasonOffloaded } = seasonOffload(s)
              // An unticked season with aired episodes missing is never acquired;
              // offer the one-click fix instead of leaving it to be noticed.
              const missingAired = s.monitored ? 0 : itemStatus.data?.seasons?.find((st) => st.season === s.number)?.notMonitored ?? 0
              return (
                <div key={s.number} className="season" id={`season-${s.number}`} style={{scrollMarginTop:100}}>
                  <div className="season-head">
                    <input
                      type="checkbox"
                      className="monitor-box"
                      title={
                        seasonOffloaded
                          ? 'Offloaded — Re-acquire to get it back'
                          : s.monitored
                            ? 'Monitored — untick to stop wanting this season'
                            : 'Unmonitored — tick to want this season'
                      }
                      aria-label={`Monitor ${label}`}
                      checked={s.monitored}
                      disabled={seasonOffloaded}
                      onChange={(e) =>
                        monitorSeason.mutate({ season: s.number, monitored: e.target.checked })
                      }
                    />
                    <button
                      type="button"
                      className="season-toggle"
                      aria-expanded={open}
                      onClick={() => setOpenSeasons((prev) => ({ ...prev, [s.number]: !open }))}
                    >
                      <span className="season-caret" aria-hidden="true">
                        {open ? '▾' : '▸'}
                      </span>{' '}
                      {label}{' '}
                      <span className="muted">
                        {have}/{s.episodes.length} on disk{s.monitored ? '' : missingAired > 0 ? ` · unmonitored, ${missingAired} aired missing` : ' · unmonitored'}
                      </span>
                      {seasonOffloaded && <> <span className="pill pill-warning">offloaded</span></>}
                    </button>
                    {seasonOffloaded ? (
                      <button className="btn-accent" disabled={reacq.isPending} onClick={() => reacq.mutate({ request: { scope: 'season', season: s.number }, label })}>Re-acquire</button>
                    ) : (
                      <>
                        {!s.monitored && s.number > 0 && (m.monitor === 'first_season' || missingAired > 0) && (
                          <button className="btn-accent" disabled={monitorAndSearch.isPending} title="Monitor this season and search for it now"
                            onClick={() => monitorAndSearch.mutate({ season: s.number, label })}>
                            {monitorAndSearch.isPending ? 'Searching…' : 'Monitor and search'}
                          </button>
                        )}
                        <button onClickCapture={focusActionTrigger} onClick={() => setSearching({ season: s.number })}>Search pack</button>
                        <button onClickCapture={focusActionTrigger} onClick={() => setOffloading({ request: { scope: 'season', season: s.number }, label: `${m.title} · ${label}` })}>Offload…</button>
                        {episodesOffloaded > 0 && <button className="btn-accent" disabled={reacq.isPending} onClick={() => reacq.mutate({ request: { scope: 'season', season: s.number }, label })}>Re-acquire {episodesOffloaded}</button>}
                      </>
                    )}
                  </div>
                  {open && (
                    <table>
                      <thead>
                        <tr>
                          <th></th>
                          <th>#</th>
                          <th>Title</th>
                          <th>Air date</th>
                          <th>File</th>
                          <th></th>
                        </tr>
                      </thead>
                      <tbody>
                        {s.episodes.map((e) => (
                          <tr key={e.id} className={e.monitored ? '' : 'row-unmonitored'}>
                            <td>
                              <input
                                type="checkbox"
                                className="monitor-box"
                                title={e.offloaded ? 'Offloaded — Re-acquire to get it back' : e.monitored ? 'Monitored' : 'Unmonitored'}
                                aria-label={`Monitor episode ${e.seasonNumber}x${e.episodeNumber}`}
                                checked={e.monitored}
                                disabled={Boolean(e.offloaded)}
                                onChange={(ev) =>
                                  monitorEpisode.mutate({
                                    episodeId: e.id,
                                    monitored: ev.target.checked,
                                  })
                                }
                              />
                            </td>
                            <td className="mono">
                              {e.seasonNumber}x{String(e.episodeNumber).padStart(2, '0')}
                            </td>
                            <td>{e.title || <span className="muted">TBA</span>}</td>
                            <td className="muted">{e.airDate || '—'}</td>
                            <td>
                              {e.hasFile ? (
                                <span className="pill pill-ok">✓</span>
                              ) : e.offloaded ? (
                                <span className="pill pill-warning">offloaded</span>
                              ) : (
                                <span className="muted">—</span>
                              )}
                            </td>
                            <td>
                              {e.offloaded ? (
                                <button className="btn-accent" disabled={reacq.isPending}
                                  onClick={() => reacq.mutate({ request: { scope: 'episode', episodeId: e.id }, label: `${e.seasonNumber}x${String(e.episodeNumber).padStart(2, '0')}` })}>Re-acquire</button>
                              ) : (
                                <>
                                  <button
                                    onClickCapture={focusActionTrigger}
                                    onClick={() =>
                                      setSearching({ season: e.seasonNumber, episode: e.episodeNumber })
                                    }
                                  >
                                    Search
                                  </button>
                                  <button onClickCapture={focusActionTrigger}
                                      onClick={() => setOffloading({ request: { scope: 'episode', episodeId: e.id }, label: `${m.title} · ${e.seasonNumber}x${String(e.episodeNumber).padStart(2, '0')}` })}>
                                    Offload…
                                  </button>
                                </>
                              )}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  )}
                </div>
              )
            })}
          </details>
        </section>
      )}
      {m.kind === 'series' && <AfterWatchingPanel key={`after-watching-${m.id}`} itemId={m.id} title={m.title} />}

      <FilesPanel key={`files-${m.id}`} item={m} onChanged={() => {
        void qc.invalidateQueries({ queryKey: ['library-item', id] })
        void qc.invalidateQueries({ queryKey: ['queue'] })
      }} />
    </>
  )
}

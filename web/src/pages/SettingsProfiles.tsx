import { ActionDialog, ActionNotice, focusActionTrigger } from '../ActionDialog'
import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import type { DefaultProfiles, HDRTierOption, LanguageOption, ProfileInput, QualityProfile } from '../api'
import {
  createProfile,
  deleteProfile,
  getProfiles,
  getSettings,
  listHDRTiers,
  listLanguages,
  updateProfile,
  updateSettings,
} from '../api'
import { DOWNLOAD_PRIORITIES, downloadPriorityLabel } from '../downloadPriority'
import { buildProfileSentence } from '../profileSentence'
import { HDRPreferences, labelOf, orderLabels, type HDRDraft } from '../HDRPreferences'

// The quality vocabulary, worst to best on each axis. Kept here rather than
// fetched because it is a property of the model, not of the deployment — and
// a picker that cannot render until a request lands is a picker that flickers.
const VIDEO_SOURCES = [
  { value: 'hdtv', label: 'HDTV' },
  { value: 'webrip', label: 'WEBRip' },
  { value: 'webdl', label: 'WEB-DL' },
  { value: 'bluray', label: 'Bluray' },
  { value: 'remux', label: 'Remux' },
]
const RESOLUTIONS = [
  { value: 480, label: '480p' },
  { value: 720, label: '720p' },
  { value: 1080, label: '1080p' },
  { value: 2160, label: '2160p (4K)' },
]
const EBOOK_FORMATS = [
  { value: 'pdf', label: 'PDF' },
  { value: 'mobi', label: 'MOBI' },
  { value: 'azw3', label: 'AZW3' },
  { value: 'epub', label: 'EPUB' },
]
const AUDIOBOOK_FORMATS = [
  { value: 'mp3', label: 'MP3' },
  { value: 'wma', label: 'WMA' },
  { value: 'aac', label: 'AAC' },
  { value: 'ogg', label: 'OGG' },
  { value: 'opus', label: 'Opus' },
  { value: 'm4a', label: 'M4A' },
  { value: 'm4b', label: 'M4B' },
  { value: 'flac', label: 'FLAC' },
  { value: 'wav', label: 'WAV' },
]

type Axis = 'video' | 'ebook' | 'audiobook'

function axisOf(source: string): Axis {
  if (EBOOK_FORMATS.some((f) => f.value === source)) return 'ebook'
  if (AUDIOBOOK_FORMATS.some((f) => f.value === source)) return 'audiobook'
  return 'video'
}

function sourcesFor(axis: Axis) {
  if (axis === 'ebook') return EBOOK_FORMATS
  if (axis === 'audiobook') return AUDIOBOOK_FORMATS
  return VIDEO_SOURCES
}

// blankDraft is a new profile before anyone has typed: a 1080p target, which
// is what most people want and what the seeded default already says.
const blankDraft = (): Draft => ({
  name: '',
  axis: 'video',
  targetSource: 'webdl',
  targetResolution: 1080,
  hasFloor: false,
  floorSource: 'hdtv',
  floorResolution: 1080,
  upgradesAllowed: true,
  downloadPriority: 0,
  audioLanguages: [],
  hdr: { hdrOrder: [], hdrReject: [], hdrTies: [], preflight: {} },
})

interface Draft {
  name: string
  axis: Axis
  targetSource: string
  targetResolution: number
  hasFloor: boolean
  floorSource: string
  floorResolution: number
  upgradesAllowed: boolean
  downloadPriority: number
  /** Required audio languages, canonical codes; empty = no requirement (ADR 0022). */
  audioLanguages: string[]
  /** HDR order, refusals and pre-flight policy (ADR 0031); video only. */
  hdr: HDRDraft
}

function draftOf(p: QualityProfile): Draft {
  const axis = axisOf(p.target.source)
  return {
    name: p.name,
    axis,
    targetSource: p.target.source,
    targetResolution: p.target.resolution,
    hasFloor: !!p.floor,
    floorSource: p.floor?.source ?? p.target.source,
    floorResolution: p.floor?.resolution ?? p.target.resolution,
    upgradesAllowed: p.upgradesAllowed,
    downloadPriority: p.downloadPriority,
    audioLanguages: p.audioLanguages ?? [],
    hdr: { hdrOrder: p.hdrOrder ?? [], hdrReject: p.hdrReject ?? [], hdrTies: p.hdrTies ?? [], preflight: p.preflight ?? {} },
  }
}

function toInput(d: Draft): ProfileInput {
  const res = d.axis === 'video' ? d.targetResolution : 0
  const body: ProfileInput = {
    name: d.name.trim(),
    target: { source: d.targetSource, resolution: res },
    upgradesAllowed: d.upgradesAllowed,
    downloadPriority: d.downloadPriority,
    // Only video has soundtracks to require; a draft that switched kind must
    // not carry a stale requirement across.
    audioLanguages: d.axis === 'video' ? d.audioLanguages : [],
    // A book has no picture: the same reasoning, for HDR.
    hdrOrder: d.axis === 'video' ? d.hdr.hdrOrder : [],
    hdrReject: d.axis === 'video' ? d.hdr.hdrReject : [],
    hdrTies: d.axis === 'video' ? d.hdr.hdrTies : [],
    preflight: d.axis === 'video' ? d.hdr.preflight : {},
  }
  if (d.hasFloor) {
    body.floor = {
      source: d.floorSource,
      resolution: d.axis === 'video' ? d.floorResolution : 0,
    }
  }
  return body
}

// previewSentence mirrors the server's Profile.Sentence so the editor can show
// what a profile will say about itself BEFORE it is saved. The server remains
// the authority — every saved profile renders the sentence the server sent —
// but a picker whose consequence you only learn after saving is a guessing
// game, and guessing games are how "Any" happened.
function previewSentence(d: Draft, languages?: LanguageOption[], tiers?: HDRTierOption[]): string {
  const label = (source: string, resolution: number) => {
    const name = sourcesFor(d.axis).find((s) => s.value === source)?.label ?? source
    return resolution > 0 ? `${name} ${resolution}p` : name
  }
  const res = d.axis === 'video' ? d.targetResolution : 0
  return buildProfileSentence(
    {
      target: label(d.targetSource, res),
      floor: d.hasFloor
        ? label(d.floorSource, d.axis === 'video' ? d.floorResolution : 0)
        : undefined,
      upgradesAllowed: d.upgradesAllowed,
      audioLanguages: d.axis === 'video' ? d.audioLanguages : [],
      hdrOrder: d.axis === 'video' ? orderLabels(d.hdr, tiers) : [],
      hdrReject: d.axis === 'video' ? d.hdr.hdrReject.map((t) => labelOf(tiers, t)) : [],
    },
    languages,
  )
}

// How many languages the picker shows before "more…". English and the usual
// suspects are enough for nearly everyone; the long tail is one click away
// rather than forty checkboxes on every profile form.
const VISIBLE_LANGUAGES = 8

/**
 * AudioLanguagePicker: which audio languages a profile requires (ADR 0022).
 *
 * A row of checkbox pills rather than a multi-select, because "any one of
 * these satisfies" is a set of independent yes/no answers and a <select
 * multiple> hides which ones are on. Whatever is already required is always
 * shown, even if it sits in the long tail, so an edit never hides the thing
 * it is about to change.
 */
function AudioLanguagePicker(props: {
  value: string[]
  options: LanguageOption[]
  onChange: (codes: string[]) => void
}) {
  const [showAll, setShowAll] = useState(false)
  const { value, options, onChange } = props
  const selected = new Set(value)
  const shown = showAll
    ? options
    : options.filter((o, i) => i < VISIBLE_LANGUAGES || selected.has(o.code))
  const hidden = options.length - shown.length

  const toggle = (code: string, on: boolean) => {
    const next = new Set(value)
    if (on) next.add(code)
    else next.delete(code)
    // Keep the vocabulary's order, so the pills never reshuffle as you click.
    onChange(options.map((o) => o.code).filter((c) => next.has(c)))
  }

  return (
    <fieldset className="lang-picker" aria-label="Required audio languages">
      <legend>Required audio languages</legend>
      <div className="lang-pills">
        {shown.map((o) => (
          <label key={o.code} className={`lang-pill${selected.has(o.code) ? ' on' : ''}`}>
            <input
              type="checkbox"
              aria-label={`Require ${o.name} audio`}
              checked={selected.has(o.code)}
              onChange={(e) => toggle(o.code, e.target.checked)}
            />
            {o.name}
          </label>
        ))}
        {hidden > 0 && (
          <button type="button" className="link-button" onClick={() => setShowAll(true)}>
            {hidden} more…
          </button>
        )}
        {showAll && options.length > VISIBLE_LANGUAGES && (
          <button type="button" className="link-button" onClick={() => setShowAll(false)}>
            fewer
          </button>
        )}
      </div>
      <span className="muted">
        Any one of these satisfies. A file without them stays wanted at any quality; releases in
        other languages are skipped.
      </span>
    </fieldset>
  )
}

// The three kinds a default can be set for, in the order the library lists
// them. Books share one setting: a book item is one kind, and whether it wants
// EPUB or M4B is exactly what choosing a profile decides.
const DEFAULT_KINDS: { key: keyof DefaultProfiles; label: string; axis: Axis }[] = [
  { key: 'movie', label: 'Movies', axis: 'video' },
  { key: 'series', label: 'Series', axis: 'video' },
  { key: 'book', label: 'Ebooks', axis: 'ebook' },
  { key: 'audiobook', label: 'Audiobooks', axis: 'audiobook' },
]

/**
 * DefaultProfileSettings: what a newly added item gets when the add form does
 * not name one.
 *
 * This was a constant in the server — profile 1, or Ebook for books — with no
 * UI anywhere. Anyone who wanted 4K films had to open every title they added
 * and change it by hand, and nothing on screen ever said what was about to
 * happen. One default per kind rather than one global one, because a book
 * cannot use a video profile at all and wanting 4K films beside 1080p
 * television is the ordinary case.
 */
function DefaultProfileSettings(props: { profiles: QualityProfile[] }) {
  const qc = useQueryClient()
  const settings = useQuery({ queryKey: ['settings'], queryFn: getSettings })
  const [error, setError] = useState('')

  const save = useMutation({
    mutationFn: (patch: Partial<DefaultProfiles>) => updateSettings({ defaultProfiles: patch }),
    onSuccess: () => {
      setError('')
      void qc.invalidateQueries({ queryKey: ['settings'] })
    },
    onError: (e) => setError((e as Error).message),
  })

  const defaults = settings.data?.defaultProfiles
  if (!defaults) return null

  return (
    <div className="profile-defaults" data-testid="profile-defaults">
      <h3>Defaults for new items</h3>
      <p className="muted">
        What an item gets when you add it without picking a profile. Changing this does not
        touch anything already in the library.
      </p>
      <div className="form-row">
        {DEFAULT_KINDS.map(({ key, label, axis }) => {
          // Only same-axis profiles are offered: format families never
          // compete, so a book on a video profile would sit wanted forever
          // with nothing able to satisfy it.
          const eligible = props.profiles.filter((p) => axisOf(p.target.source) === axis)
          return (
            <label key={key}>
              {label}
              <select
                aria-label={`Default profile for ${label}`}
                value={defaults[key]}
                disabled={save.isPending || eligible.length === 0}
                onChange={(e) => save.mutate({ [key]: Number(e.target.value) })}
              >
                {eligible.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </select>
            </label>
          )
        })}
      </div>
      {error && <p className="error-text">✕ {error}</p>}
    </div>
  )
}

function ProfileForm(props: {
  draft: Draft
  onChange: (d: Draft) => void
  onSubmit: () => void
  onCancel?: () => void
  busy: boolean
  submitLabel: string
  error?: string
}) {
  const { draft: d, onChange } = props
  const set = (patch: Partial<Draft>) => onChange({ ...d, ...patch })
  const sources = sourcesFor(d.axis)
  // The vocabulary is the server's (ADR 0022), fetched once and kept: it is a
  // property of the build, not of anything the user can change.
  const languages = useQuery({ queryKey: ['languages'], queryFn: listLanguages, staleTime: Infinity })
  const hdrTiers = useQuery({ queryKey: ['hdr-tiers'], queryFn: listHDRTiers, staleTime: Infinity })

  return (
    <div className="profile-form">
      <div className="form-row">
        <label>
          Name
          <input
            aria-label="Profile name"
            value={d.name}
            placeholder="1080p"
            onChange={(e) => set({ name: e.target.value })}
          />
        </label>
        <label>
          Kind
          <select
            value={d.axis}
            onChange={(e) => {
              const axis = e.target.value as Axis
              const first = sourcesFor(axis)
              set({
                axis,
                targetSource: axis === 'video' ? 'webdl' : first[first.length - 1].value,
                floorSource: first[0].value,
              })
            }}
          >
            <option value="video">Film &amp; TV</option>
            <option value="ebook">Ebook</option>
            <option value="audiobook">Audiobook</option>
          </select>
        </label>
      </div>

      <div className="form-row">
        <label>
          Target
          <select
            aria-label="Target source"
            value={d.targetSource}
            onChange={(e) => set({ targetSource: e.target.value })}
          >
            {sources.map((s) => (
              <option key={s.value} value={s.value}>
                {s.label}
              </option>
            ))}
          </select>
        </label>
        {d.axis === 'video' && (
          <label>
            Resolution
            <select
              aria-label="Target resolution"
              value={d.targetResolution}
              onChange={(e) => set({ targetResolution: Number(e.target.value) })}
            >
              {RESOLUTIONS.map((r) => (
                <option key={r.value} value={r.value}>
                  {r.label}
                </option>
              ))}
            </select>
          </label>
        )}
      </div>

      <label className="checkbox-row">
        <input
          type="checkbox"
          checked={d.hasFloor}
          onChange={(e) => set({ hasFloor: e.target.checked })}
        />
        Set a floor — below this, do not grab at all
      </label>

      <label>
        Download priority
        <select
          aria-label="Download priority"
          value={d.downloadPriority}
          onChange={(e) => set({ downloadPriority: Number(e.target.value) })}
        >
          {DOWNLOAD_PRIORITIES.map((priority) => (
            <option key={priority.value} value={priority.value}>
              {priority.label}
            </option>
          ))}
        </select>
        <span className="muted"> Applied when an item does not have its own override.</span>
      </label>
      {d.hasFloor && (
        <div className="form-row">
          <label>
            Floor
            <select
              aria-label="Floor source"
              value={d.floorSource}
              onChange={(e) => set({ floorSource: e.target.value })}
            >
              {sources.map((s) => (
                <option key={s.value} value={s.value}>
                  {s.label}
                </option>
              ))}
            </select>
          </label>
          {d.axis === 'video' && (
            <label>
              Floor resolution
              <select
                aria-label="Floor resolution"
                value={d.floorResolution}
                onChange={(e) => set({ floorResolution: Number(e.target.value) })}
              >
                {RESOLUTIONS.map((r) => (
                  <option key={r.value} value={r.value}>
                    {r.label}
                  </option>
                ))}
              </select>
            </label>
          )}
        </div>
      )}

      <label className="checkbox-row">
        <input
          type="checkbox"
          checked={d.upgradesAllowed}
          onChange={(e) => set({ upgradesAllowed: e.target.checked })}
        />
        Keep looking for better until the target is met
      </label>

      {/* Audio language is a video concern: a book has no soundtrack to
          require, and an audiobook's language is the edition, not a track. */}
      {d.axis === 'video' && languages.data && (
        <AudioLanguagePicker
          value={d.audioLanguages}
          options={languages.data}
          onChange={(audioLanguages) => set({ audioLanguages })}
        />
      )}

      {d.axis === 'video' && hdrTiers.data && (
        <HDRPreferences value={d.hdr} options={hdrTiers.data} onChange={(hdr) => set({ hdr })} />
      )}

      <p className="profile-sentence" data-testid="profile-preview">
        <strong>{d.name.trim() || 'This profile'}</strong> — {previewSentence(d, languages.data, hdrTiers.data)}
      </p>

      <div className="form-actions">
        <button onClick={props.onSubmit} disabled={props.busy || !d.name.trim()}>
          {props.submitLabel}
        </button>
        {props.onCancel && <button onClick={props.onCancel}>Cancel</button>}
        {props.error && <ActionNotice warning>{props.error}</ActionNotice>}
      </div>
    </div>
  )
}

/**
 * QualityProfileSettings: the editor that should have existed from the start.
 *
 * A model users cannot see or change is how "Any" happened — five seeded rows
 * were the only profiles that had ever existed, so nobody ever had to make the
 * old allowed-list-plus-cutoff shape express an intent, and nobody noticed it
 * could not (ADR 0014 §5).
 */
export function QualityProfileSettings() {
  const qc = useQueryClient()
  const profiles = useQuery({ queryKey: ['profiles'], queryFn: getProfiles })
  const settings = useQuery({ queryKey: ['settings'], queryFn: getSettings })
  const [creating, setCreating] = useState(false)
  const [draft, setDraft] = useState<Draft>(blankDraft())
  const [editingId, setEditingId] = useState<number | null>(null)
  const [editDraft, setEditDraft] = useState<Draft>(blankDraft())
  const [error, setError] = useState('')

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ['profiles'] })
    void qc.invalidateQueries({ queryKey: ['library'] })
    void qc.invalidateQueries({ queryKey: ['settings'] })
  }

  // Which kinds start on this profile. Shown in the table because "which one
  // is the default" is the question the settings screen exists to answer, and
  // a picker further down the page answers it only if you scroll to it.
  const defaultFor = (id: number) => {
    const d = settings.data?.defaultProfiles
    if (!d) return []
    return DEFAULT_KINDS.filter((k) => d[k.key] === id).map((k) => k.label)
  }

  const create = useMutation({
    mutationFn: () => createProfile(toInput(draft)),
    onSuccess: () => {
      setCreating(false)
      setDraft(blankDraft())
      setError('')
      refresh()
    },
    onError: (e) => setError((e as Error).message),
  })
  const save = useMutation({
    mutationFn: () => updateProfile(editingId as number, toInput(editDraft)),
    onSuccess: () => {
      setEditingId(null)
      setError('')
      refresh()
    },
    onError: (e) => setError((e as Error).message),
  })
  const remove = useMutation({
    mutationFn: deleteProfile,
    onSuccess: () => {
      setError('')
      refresh()
    },
    onError: (e) => setError((e as Error).message),
  })

  return (
    <section className="panel" id="profiles">
      <h2>Quality profiles</h2>
      <p className="muted">
        A profile is a target: hunt the best release at or below the target&apos;s resolution,
        keep looking while what&apos;s on disk is below it, and stop once it&apos;s met. An
        optional floor says what&apos;s not worth grabbing at all.
      </p>

      {profiles.data && profiles.data.length > 0 && (
        <div className="table-scroll">
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>What it does</th>
                <th>Priority</th>
                <th>Default for</th>
                <th>In use</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {profiles.data.map((p) => {
                const isDefaultFor = defaultFor(p.id)
                return (
                  <tr key={p.id}>
                    <td>
                      <strong>{p.name}</strong>
                    </td>
                    <td className="muted">{p.sentence}</td>
                    <td>{downloadPriorityLabel(p.downloadPriority)}</td>
                    <td>
                      {isDefaultFor.length === 0 ? (
                        <span className="muted">—</span>
                      ) : (
                        isDefaultFor.map((label) => (
                          <span key={label} className="default-badge">
                            {label}
                          </span>
                        ))
                      )}
                    </td>
                    <td className="muted">{p.inUse ? `${p.inUse}` : '—'}</td>
                    <td>
                      <button
                        onClickCapture={focusActionTrigger}
                        onClick={() => {
                          setEditingId(p.id)
                          setEditDraft(draftOf(p))
                          setError('')
                        }}
                      >
                        Edit
                      </button>{' '}
                      <button
                        onClick={() => remove.mutate(p.id)}
                        disabled={remove.isPending || !!p.inUse || isDefaultFor.length > 0}
                        title={
                          isDefaultFor.length > 0
                            ? `New ${isDefaultFor.join(' and ')} use this profile — pick a different default first`
                            : p.inUse
                              ? `${p.inUse} item(s), cop(ies) or import list(s) still use this profile`
                              : undefined
                        }
                      >
                        Delete
                      </button>
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
      )}

      {profiles.data && profiles.data.length > 0 && (
        <DefaultProfileSettings profiles={profiles.data} />
      )}

      {editingId !== null && (
        <ActionDialog title="Edit profile" onClose={() => { setEditingId(null); setError('') }}>
          <ProfileForm
            draft={editDraft}
            onChange={setEditDraft}
            onSubmit={() => save.mutate()}
            onCancel={() => {
              setEditingId(null)
              setError('')
            }}
            busy={save.isPending}
            submitLabel="Save"
            error={error}
          />
        </ActionDialog>
      )}

      {creating && (
        <ActionDialog title="New profile" onClose={() => { setCreating(false); setError('') }}>
          <ProfileForm
            draft={draft}
            onChange={setDraft}
            onSubmit={() => create.mutate()}
            onCancel={() => {
              setCreating(false)
              setError('')
            }}
            busy={create.isPending}
            submitLabel="Create"
            error={error}
          />
        </ActionDialog>
      )}
      <p>
        <button
          onClickCapture={focusActionTrigger}
          onClick={() => {
            setCreating(true)
            setEditingId(null)
            setError('')
          }}
        >
          New profile
        </button>
        {error && !editingId && !creating && <span className="error-text"> ✕ {error}</span>}
      </p>
    </section>
  )
}

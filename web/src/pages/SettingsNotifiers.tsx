import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import type { Notifier, NotifierInput, NotifierType } from '../api'
import {
  addNotifier,
  deleteNotifier,
  getNotifiers,
  testNotifier,
  testNotifierByID,
  testPassed,
  updateNotifier,
} from '../api'
import { CinemaConnectionFeatures } from './CinemaFeatures'
import { NotifierDeliveries } from './NotifierDeliveries'

const TYPE_FIELDS: Record<NotifierType, { key: string; label: string }[]> = {
  webhook: [{ key: 'url', label: 'Webhook URL' }],
  discord: [{ key: 'url', label: 'Discord webhook URL' }],
  plex: [
    { key: 'url', label: 'Plex server URL' },
    { key: 'token', label: 'X-Plex-Token' },
  ],
  jellyfin: [
    { key: 'url', label: 'Jellyfin server URL' },
    { key: 'apiKey', label: 'API key' },
  ],
  plurx: [
    { key: 'url', label: 'plurx server URL' },
    { key: 'apiKey', label: 'Scoped key (plx_…, scan:trigger)' },
  ],
}

// The types that act on a media server rather than talk to a person. They
// fire on imports only, so the per-event checkboxes do not apply to them.
const MEDIA_SERVER: NotifierType[] = ['plex', 'jellyfin', 'plurx']

// RowTest probes a SAVED notifier, which is a different question from the one
// the add form's Test answers.
//
// The add form tests what is typed into its boxes. What runs after an import
// is what is stored, and the two are identical only until somebody edits one
// of them. Without this, checking a saved notifier meant retyping its settings
// into the add form and trusting you retyped them identically — which tests
// your typing. Download clients and indexers have had a per-row test since the
// beginning; this closes the gap.
function RowTest({ id }: { id: number }) {
  const qc = useQueryClient()
  const [msg, setMsg] = useState('')
  const run = useMutation({
    mutationFn: () => testNotifierByID(id),
    onSuccess: (r) => { setMsg(testPassed(r)); void qc.invalidateQueries({ queryKey: ['notifiers'] }) },
    onError: (e: Error) => setMsg(`✗ ${e.message}`),
  })
  return (
    <>
      <button
        onClick={() => {
          setMsg('')
          run.mutate()
        }}
        disabled={run.isPending}
      >
        {run.isPending ? 'Testing…' : 'Test'}
      </button>
      {msg && <TestResult text={msg} className={msg.startsWith('✓') ? 'ok-text' : 'error-text'} />}
    </>
  )
}

// TestResult is a Test's answer, revealed where it lands (CLAUDE.md section
// 5). The notifier table scrolls sideways inside its panel on a phone, so the
// row's actions column — and the answer under its Test button — can sit past
// the panel's visible edge: scroll every scrolling ancestor until it is in
// view (the root's scroll padding keeps it clear of the fixed bars) and move
// focus to it, so keyboard and screen-reader users land on it too.
function TestResult({ text, className }: { text: string; className: string }) {
  const ref = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const el = ref.current
    if (!el) return
    el.scrollIntoView?.({ block: 'nearest', inline: 'nearest' })
    el.focus({ preventScroll: true })
  }, [text])
  return (
    <div ref={ref} role="status" tabIndex={-1} className={className}>
      {text}
    </div>
  )
}

// NotifierSettings manages notification targets (Phase 3): webhooks,
// Discord, the Plex/Jellyfin library-refresh pokes, and plurx — which is
// not a poke: it is told exactly which paths landed and what they are.
export function NotifierSettings() {
  const qc = useQueryClient()
  const notifiers = useQuery({ queryKey: ['notifiers'], queryFn: getNotifiers })

  const [type, setType] = useState<NotifierType>('webhook')
  const [name, setName] = useState('')
  const [settings, setSettings] = useState<Record<string, string>>({})
  const [testResult, setTestResult] = useState('')
  // Which row is being edited, and which has its delivery log open. Editing
  // in place rather than delete-and-recreate: the id is what the delivery
  // log hangs off, and changing a URL should not throw the history away.
  const [editing, setEditing] = useState<number | null>(null)
  const [draft, setDraft] = useState<Record<string, string>>({})
  const [showLog, setShowLog] = useState<number | null>(null)

  const input = (): NotifierInput => ({ type, name, settings })

  const startEdit = (n: Notifier) => {
    setEditing(n.id)
    setDraft({ ...(n.settings ?? {}) })
  }

  const save = useMutation({
    mutationFn: ({ n }: { n: Notifier }) =>
      updateNotifier(n.id, {
        type: n.type,
        name: n.name,
        settings: draft,
        onGrab: n.onGrab,
        onImport: n.onImport,
        onFailed: n.onFailed,
        onHealth: n.onHealth,
        enabled: n.enabled,
      }),
    onSuccess: () => {
      setEditing(null)
      void qc.invalidateQueries({ queryKey: ['notifiers'] })
    },
  })

  const add = useMutation({
    mutationFn: () => addNotifier(input()),
    onSuccess: () => {
      setName('')
      setSettings({})
      setTestResult('')
      void qc.invalidateQueries({ queryKey: ['notifiers'] })
    },
  })
  const test = useMutation({
    mutationFn: () => testNotifier(input()),
    onSuccess: (r) => setTestResult(testPassed(r)),
    onError: (e) => setTestResult(`✗ ${(e as Error).message}`),
  })
  const del = useMutation({
    mutationFn: deleteNotifier,
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['notifiers'] }),
  })

  return (
    <section className="panel" id="notifications">
      <h2>Notifications</h2>
      <p className="muted">
        Webhook and Discord targets get grab/import/failure events. Plex and Jellyfin are
        poked to rescan their libraries after every import. plurx is told the exact folders
        that landed and the TMDB/IMDb ids Curator already knows, so it indexes one folder
        instead of sweeping the library — and never has to guess the title from a filename.
        Media-server deliveries are queued and retried, so a plurx that was restarting when
        an import finished still gets told; <strong>Delivery log</strong> shows what happened
        to each one.
      </p>

      {(notifiers.data?.length ?? 0) > 0 && (
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>Type</th>
              <th>Events</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {notifiers.data!.flatMap((n) => [
              <tr key={n.id}>
                <td>{n.name}</td>
                <td>
                  <span className="pill pill-neutral">{n.type}</span>
                </td>
                <td className="muted">
                  {MEDIA_SERVER.includes(n.type)
                    ? n.type === 'plurx'
                      ? 'on import (targeted scan)'
                      : 'on import (library refresh)'
                    : [n.onGrab && 'grab', n.onImport && 'import', n.onFailed && 'failed', n.onHealth && 'health']
                        .filter(Boolean)
                        .join(', ')}
                </td>
                <td>
                  {editing === n.id ? (
                    <>
                      {TYPE_FIELDS[n.type].map((f) => (
                        <input
                          key={f.key}
                          placeholder={f.label}
                          value={draft[f.key] ?? ''}
                          onChange={(e) => setDraft({ ...draft, [f.key]: e.target.value })}
                        />
                      ))}
                      <button className="btn-accent" onClick={() => save.mutate({ n })}>
                        Save
                      </button>
                      <button onClick={() => setEditing(null)}>Cancel</button>
                    </>
                  ) : (
                    <>
                      <RowTest id={n.id} />
                      {n.type === 'plurx' && <CinemaConnectionFeatures notifier={n} />}
                      <button onClick={() => startEdit(n)}>Edit</button>
                      {/* Every notifier's imports are rows now, so every
                          notifier has a log: a Discord that refused an
                          import says so here. */}
                      <button onClick={() => setShowLog(showLog === n.id ? null : n.id)}>
                        {showLog === n.id ? 'Hide log' : 'Delivery log'}
                      </button>
                      <button onClick={() => del.mutate(n.id)}>Remove</button>
                    </>
                  )}
                </td>
              </tr>,
              showLog === n.id && (
                <tr key={`${n.id}-log`}>
                  <td colSpan={4}>
                    <NotifierDeliveries id={n.id} />
                  </td>
                </tr>
              ),
            ])}
          </tbody>
        </table>
      )}

      <div className="add-controls" style={{ marginTop: 12 }}>
        <select
          value={type}
          onChange={(e) => {
            setType(e.target.value as NotifierType)
            setSettings({})
            setTestResult('')
          }}
        >
          <option value="webhook">Webhook</option>
          <option value="discord">Discord</option>
          <option value="plex">Plex refresh</option>
          <option value="jellyfin">Jellyfin refresh</option>
          <option value="plurx">plurx targeted scan</option>
        </select>
        <input
          placeholder="Name"
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
        {TYPE_FIELDS[type].map((f) => (
          <input
            key={f.key}
            placeholder={f.label}
            value={settings[f.key] ?? ''}
            onChange={(e) => setSettings({ ...settings, [f.key]: e.target.value })}
          />
        ))}
        <button onClick={() => test.mutate()} disabled={test.isPending}>
          Test
        </button>
        <button
          className="btn-accent"
          onClick={() => add.mutate()}
          disabled={add.isPending || !name}
        >
          Add
        </button>
        {testResult && <TestResult text={testResult} className="muted path-text" />}
      </div>
      {add.isError && <div className="banner warning">{String((add.error as Error).message)}</div>}
    </section>
  )
}

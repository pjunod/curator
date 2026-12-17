// A show's "After watching" rule (ADR 0032): keep the last N watched
// episodes or seasons and offload the older watched ones. The rule runs as
// ordinary offloads, so turning it on is confirmed like an Offload.
import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ActionDialog, ActionNotice, focusActionTrigger } from './ActionDialog'
import {
  defaultAfterWatching, deleteAfterWatching, draftFromRule, getAfterWatching, previewAfterWatching, saveAfterWatching,
  watchersLabel, type AfterWatchingDraft, type AfterWatchingWatchers,
  sizeText,
} from './storageIO'
import './StorageActivity.css'

/** Wait for typing to settle before asking for a dry run. */
function useSettled<T>(value: T, ms = 400): T {
  const [settled, setSettled] = useState(value)
  useEffect(() => {
    const t = setTimeout(() => setSettled(value), ms)
    return () => clearTimeout(t)
  }, [value, ms])
  return settled
}

export function names(list: string[]): string {
  const shown = list.map(n => n || 'Unnamed account')
  if (shown.length <= 1) return shown.join('')
  return `${shown.slice(0, -1).join(', ')} and ${shown[shown.length - 1]}`
}

export function AfterWatchingPanel({ itemId, title }: { itemId: number; title: string }) {
  const qc = useQueryClient()
  const view = useQuery({ queryKey: ['after-watching', itemId], queryFn: () => getAfterWatching(itemId), retry: false })
  const [enabled, setEnabled] = useState(false)
  const [draft, setDraft] = useState<AfterWatchingDraft>(defaultAfterWatching)
  const [loadedFor, setLoadedFor] = useState<number | null>(null)
  const [confirming, setConfirming] = useState(false)
  const [previewing, setPreviewing] = useState(false)
  const [notice, setNotice] = useState<{ text: string; warning: boolean; at: number } | null>(null)

  // Take the stored rule once per load; later edits stay the person's.
  useEffect(() => {
    if (!view.data || loadedFor === view.dataUpdatedAt) return
    setLoadedFor(view.dataUpdatedAt)
    setEnabled(!!view.data.rule)
    setDraft(view.data.rule ? draftFromRule(view.data.rule) : defaultAfterWatching())
  }, [view.data, view.dataUpdatedAt, loadedFor])

  const settled = useSettled(draft)
  const valid = Number.isInteger(draft.keep) && draft.keep >= 0 && Number.isInteger(draft.waitDays) && draft.waitDays >= 0 &&
    (draft.watchers !== 'chosen' || draft.chosenUsers.length > 0)
  const preview = useQuery({
    queryKey: ['after-watching-preview', itemId, settled],
    queryFn: () => previewAfterWatching(itemId, settled),
    enabled: enabled && valid,
    retry: false,
  })
  const plan = preview.data
  const saved = view.data?.rule ?? null
  const dirty = enabled !== !!saved || (saved !== null && JSON.stringify(draftFromRule(saved)) !== JSON.stringify(draft))

  const save = useMutation({
    mutationFn: async () => {
      if (!enabled) {
        await deleteAfterWatching(itemId)
        return null
      }
      return saveAfterWatching(itemId, draft)
    },
    onSuccess: (result) => {
      setConfirming(false)
      setNotice({
        text: result ? `After watching is on for ${title}. ${result.plan?.summary ?? ''} The next pass runs within the hour.` : `${title} keeps every episode.`,
        warning: false, at: Date.now(),
      })
      void qc.invalidateQueries({ queryKey: ['after-watching', itemId] })
      void qc.invalidateQueries({ queryKey: ['item-storage-activity', itemId] })
    },
    onError: (e) => {
      setConfirming(false)
      setNotice({ text: `Could not save After watching: ${(e as Error).message}`, warning: true, at: Date.now() })
    },
  })

  const set = (patch: Partial<AfterWatchingDraft>) => setDraft(d => ({ ...d, ...patch }))
  const known = view.data?.knownUsers ?? []
  const unit = draft.mode === 'seasons' ? 'seasons' : 'episodes'

  if (view.isError) return <section className="panel after-watching"><h2>After watching</h2><p role="alert" className="error-text">{view.error.message}</p></section>

  return <section className="panel after-watching" aria-labelledby="after-watching-title">
    <h2 id="after-watching-title">After watching</h2>
    {notice && <ActionNotice warning={notice.warning} revision={notice.at}>{notice.text}</ActionNotice>}
    <div className="segmented" role="group" aria-label="After watching">
      <button aria-pressed={!enabled} onClick={() => setEnabled(false)}>Keep every episode</button>
      <button aria-pressed={enabled} onClick={() => setEnabled(true)}>Keep only the latest watched {unit}</button>
    </div>
    {enabled && <>
      <div className="storage-card">
        <label className="storage-row after-watching-row"><span>Keep the last</span>
          <span className="after-watching-field">
            <input type="number" min={0} value={Number.isNaN(draft.keep) ? '' : draft.keep} style={{ width: 56 }}
              onChange={e => set({ keep: e.target.valueAsNumber })} />
            <select aria-label="Unit" className="after-watching-unit" value={draft.mode} onChange={e => set({ mode: e.target.value as AfterWatchingDraft['mode'] })}>
              <option value="episodes">watched episodes</option>
              <option value="seasons">watched seasons</option>
            </select>
          </span>
        </label>
        <label className="storage-row after-watching-row"><span>Counts as watched when</span>
          <select value={draft.watchers} onChange={e => set({ watchers: e.target.value as AfterWatchingWatchers })}>
            {(Object.keys(watchersLabel) as AfterWatchingWatchers[]).map(w => <option key={w} value={w}>{watchersLabel[w]}</option>)}
          </select>
        </label>
        {draft.watchers === 'chosen' && <fieldset className="storage-row after-watching-row after-watching-people">
          <legend className="sr-only">People whose watching counts</legend>
          <span>People</span>
          <span>{known.length === 0
            ? <span className="muted small">Nobody has watched anything in Cinema yet.</span>
            : known.map(u => <label key={u} className="after-watching-person"><input type="checkbox" checked={draft.chosenUsers.includes(u)}
              onChange={e => set({ chosenUsers: e.target.checked ? [...draft.chosenUsers, u] : draft.chosenUsers.filter(x => x !== u) })} /> {u || 'Unnamed account'}</label>)}</span>
        </fieldset>}
        <label className="storage-row after-watching-row"><span>Wait before removing</span>
          <span className="after-watching-field">
            <input type="number" min={0} value={Number.isNaN(draft.waitDays) ? '' : draft.waitDays} style={{ width: 56 }}
              onChange={e => set({ waitDays: e.target.valueAsNumber })} />
            <span className="muted small">days after watching</span>
          </span>
        </label>
      </div>
      {draft.watchers !== 'anyone' && plan && <p className="muted small after-watching-who">
        {plan.watchers.length > 0 ? `Counts ${names(plan.watchers)}.` : 'Nobody has watched this show yet.'}
        {plan.waitingOn.length > 0 && ` Waiting on ${names(plan.waitingOn)}.`}
      </p>}
    </>}
    <p className="muted small after-watching-note">Unwatched episodes are never removed. Removed episodes stay in your library as offloaded and won't be re-downloaded; Re-acquire brings any back.</p>
    <div className="after-watching-foot">
      <span className="after-watching-summary">
        {enabled
          ? !valid ? <span className="storage-warning">{draft.watchers === 'chosen' && draft.chosenUsers.length === 0 ? 'Choose at least one person.' : 'Enter whole numbers.'}</span>
            : preview.isError ? <span className="storage-warning">{preview.error.message}</span>
              : <>{plan ? plan.summary : 'Working out what this removes…'} {plan?.range && <span className="muted">({plan.range}, watched)</span>}</>
          : saved ? 'Saving turns After watching off.' : 'Nothing is removed after watching.'}
      </span>
      {enabled && <button disabled={!plan || preview.isFetching} onClickCapture={focusActionTrigger} onClick={() => setPreviewing(true)}>Preview {unit}</button>}
      <button className="btn-soft" disabled={!dirty || save.isPending || (enabled && !valid)} onClickCapture={focusActionTrigger}
        onClick={() => enabled ? setConfirming(true) : save.mutate()}>{save.isPending ? 'Saving…' : 'Save'}</button>
    </div>
    {previewing && plan && <ActionDialog title={`After watching · ${title}`} onClose={() => setPreviewing(false)}>
      <p>{plan.summary}. Nothing changes until you save; each pass rechecks what has been watched.</p>
      {plan.targets.length === 0
        ? <p className="muted">Nothing qualifies right now.</p>
        : <ul className="after-watching-targets">{plan.targets.map(t => <li key={`${t.scope}-${t.season ?? ''}-${t.episodeId ?? ''}-${t.label}`}>
          <span>{t.label}</span> <span className="muted small">{t.episodes.length > 1 && t.scope === 'season' ? `${t.episodes.length} episodes · ` : ''}{sizeText(t.bytes)}</span>
        </li>)}</ul>}
    </ActionDialog>}
    {confirming && <ActionDialog title={saved ? `Change After watching for ${title}?` : `Turn on After watching for ${title}?`} onClose={() => setConfirming(false)}>
      <p>Every hour Curator offloads watched {unit} older than the last {draft.keep}. Offloading deletes the files from this server; the {unit} stay in your library as offloaded and Re-acquire brings any back.</p>
      {plan && <p><strong>{plan.summary}.</strong></p>}
      {save.isPending && <p role="status">Saving…</p>}
      <div className="row-actions">
        <button disabled={save.isPending} onClick={() => setConfirming(false)}>Cancel</button>
        <button className="btn-danger" disabled={save.isPending} onClick={() => save.mutate()}>{saved ? 'Save and offload' : 'Turn on and offload'}</button>
      </div>
    </ActionDialog>}
  </section>
}

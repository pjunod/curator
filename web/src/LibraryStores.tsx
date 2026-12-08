// Settings · Library stores (ADR 0032): each store's device, free-space
// floor and concurrent imports. Blank floor or concurrency is automatic; the
// placeholder shows the value in force. Each change saves on its own and
// says so.
import { useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ActionDialog, ActionNotice, focusActionTrigger } from './ActionDialog'
import { deviceKindLabel, getStoreMap, parseSize, updateStoreSettings, type StoreInfo, type StoreSettingsPatch, sizeText } from './storageIO'
import './StorageActivity.css'

const KINDS = ['', 'usb', 'disk', 'raid', 'ssd'] as const

export function patchFrom(s: StoreInfo): StoreSettingsPatch {
  return {
    deviceId: s.deviceDeclared ? s.deviceId : '',
    deviceKind: s.deviceKind,
    freeFloorBytes: s.floorAuto ? null : s.floorBytes,
    importConcurrency: s.concurrencyAuto ? null : s.importConcurrency,
  }
}

function StoreRow({ s, onSave, busy, onDevice }: { s: StoreInfo; busy: boolean; onSave: (p: Partial<StoreSettingsPatch>, what: string) => void; onDevice: (e: React.MouseEvent<HTMLElement>) => void }) {
  const [floor, setFloor] = useState(s.floorAuto ? '' : sizeText(s.floorBytes))
  const [imports, setImports] = useState(s.concurrencyAuto ? '' : String(s.importConcurrency))
  // Enter commits and the blur that follows must not commit the same text
  // again before the store map has caught up.
  const committed = useRef({ floor, imports })
  const commitFloor = () => {
    if (floor === committed.current.floor) return
    committed.current.floor = floor
    const parsed = parseSize(floor)
    if (parsed === 'invalid') return onSave({}, 'invalid floor')
    if ((parsed === null) === s.floorAuto && (parsed === null || parsed === s.floorBytes)) return
    onSave({ freeFloorBytes: parsed }, 'free-space floor')
  }
  const commitImports = () => {
    if (imports === committed.current.imports) return
    committed.current.imports = imports
    const t = imports.trim()
    const n = t === '' ? null : Number(t)
    if (n !== null && (!Number.isInteger(n) || n < 1 || n > 64)) return onSave({}, 'invalid imports')
    if ((n === null) === s.concurrencyAuto && (n === null || n === s.importConcurrency)) return
    onSave({ importConcurrency: n }, 'concurrent imports')
  }
  return <div className="storage-row library-stores-row">
    <span className="storage-ellipsis">
      <button className="storage-link plain" onClickCapture={focusActionTrigger} onClick={onDevice} title={`${s.path} · device ${s.deviceId}`}>{s.name}</button>
    </span>
    <select aria-label={`Device for ${s.name}`} className="after-watching-unit" value={s.deviceKind} disabled={busy}
      onChange={e => onSave({ deviceKind: e.target.value }, 'device')}>
      {KINDS.map(k => <option key={k} value={k}>{deviceKindLabel(k)}</option>)}
    </select>
    <input type="text" aria-label={`Free-space floor for ${s.name}`} value={floor} placeholder={`Auto · ${sizeText(s.floorBytes)}`} style={{ width: 84 }}
      onChange={e => setFloor(e.target.value)} onBlur={commitFloor} onKeyDown={e => { if (e.key === 'Enter') commitFloor() }} />
    <input type="text" inputMode="numeric" aria-label={`Concurrent imports for ${s.name}`} value={imports} placeholder={`Auto · ${s.importConcurrency}`} style={{ width: 44 }}
      onChange={e => setImports(e.target.value)} onBlur={commitImports} onKeyDown={e => { if (e.key === 'Enter') commitImports() }} />
  </div>
}

export function LibraryStores() {
  const qc = useQueryClient()
  const stores = useQuery({ queryKey: ['store-map'], queryFn: getStoreMap, retry: false })
  const [notice, setNotice] = useState<{ text: string; warning: boolean; at: number } | null>(null)
  const [device, setDevice] = useState<StoreInfo | null>(null)
  const [deviceId, setDeviceId] = useState('')
  const save = useMutation({
    mutationFn: ({ s, patch }: { s: StoreInfo; patch: Partial<StoreSettingsPatch>; what: string }) =>
      updateStoreSettings(s.rootId, { ...patchFrom(s), ...patch }),
    onSuccess: (_, { s, what }) => {
      setNotice({ text: `${s.name}: ${what} saved.`, warning: false, at: Date.now() })
      setDevice(null)
      void qc.invalidateQueries({ queryKey: ['store-map'] })
      void qc.invalidateQueries({ queryKey: ['storage-activity'] })
    },
    onError: (e, { s, what }) => setNotice({ text: `${s.name}: could not save ${what}: ${(e as Error).message}`, warning: true, at: Date.now() }),
  })
  const onSave = (s: StoreInfo) => (patch: Partial<StoreSettingsPatch>, what: string) => {
    if (what === 'invalid floor') return setNotice({ text: `${s.name}: enter a size such as 500 GB, or leave it blank for automatic.`, warning: true, at: Date.now() })
    if (what === 'invalid imports') return setNotice({ text: `${s.name}: concurrent imports is a whole number from 1 to 64, or blank for automatic.`, warning: true, at: Date.now() })
    save.mutate({ s, patch, what })
  }
  const list = stores.data?.stores ?? []
  return <div className="library-stores" id="library-stores">
    <p className="muted" style={{ margin: '16px 0 0' }}>Library stores</p>
    {notice && <ActionNotice warning={notice.warning} revision={notice.at}>{notice.text}</ActionNotice>}
    {stores.isError && <p role="alert" className="error-text">{stores.error.message}</p>}
    {list.length > 0 && <div className="storage-card" style={{ marginTop: 6 }}>
      <div className="storage-row library-stores-row muted small"><span>Store</span><span>Device</span><span>Free-space floor</span><span>Concurrent imports</span></div>
      {list.map(s => <StoreRow key={`${s.rootId}-${s.floorBytes}-${s.importConcurrency}-${s.floorAuto}-${s.concurrencyAuto}`} s={s} busy={save.isPending}
        onSave={onSave(s)} onDevice={() => { setDeviceId(s.deviceDeclared ? s.deviceId : ''); setDevice(s) }} />)}
    </div>}
    <p className="muted small" style={{ marginTop: 8 }}>An import waits instead of filling a store below its floor. Stores on one device share its import limit; a USB disk takes one import at a time unless you say otherwise.</p>
    {device && <ActionDialog title={`Device for ${device.name}`} onClose={() => setDevice(null)}>
      <p>Stores with the same device id share one disk: its import limit, and offloads wait while it imports or plays. Leave it blank to use the filesystem ({device.deviceDeclared ? 'currently overridden' : device.deviceId}).</p>
      <label>Device id <input value={deviceId} onChange={e => setDeviceId(e.target.value)} placeholder="e.g. qnap-20t" /></label>
      {save.isError && <p role="alert" className="error-text">{save.error.message}</p>}
      <div className="row-actions">
        <button onClick={() => setDevice(null)}>Cancel</button>
        <button className="btn-accent" disabled={save.isPending} onClick={() => save.mutate({ s: device, patch: { deviceId: deviceId.trim() }, what: 'device id' })}>Save</button>
      </div>
    </ActionDialog>}
  </div>
}

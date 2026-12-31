import { useId, useState } from 'react'
import { RunnerRecoverySettings } from './Recovery'
import { ActionDialog, focusActionTrigger } from '../ActionDialog'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import type { DownloadClientConfig, DownloadClientInput, IndexerInput, IndexerSearchTestResult } from '../api'

// Default ports per client type; prepopulates the port box.
const CLIENT_DEFAULT_PORTS: Record<DownloadClientInput['type'], string> = {
  qbittorrent: '8080',
  transmission: '9091',
  deluge: '8112',
  sabnzbd: '8080',
  nzbget: '6789',
  nzbd: '6789',
  'runner-torrent': '6789',
}
import {
  composeHostPort,
  addDownloadClient,
  addIndexer,
  deleteDownloadClient,
  deleteIndexer,
  fmtBytes,
  getDownloadClients,
  getIndexers,
  testDownloadClient,
  testDownloadClientById,
  testIndexer,
  testIndexerById,
  testIndexerSearch,
  testIndexerSearchById,
  updateDownloadClient,
  updateIndexerBudget,
} from '../api'

// RowTest is the per-row Test button for saved indexers/clients: runs the
// reachability test against the STORED credentials and reports the result.
//
// The failure message is rendered, not tucked into a title attribute. It used
// to be a hover tooltip on a single ✕ glyph, which meant the one piece of
// information the button exists to produce — *why* it failed — was invisible
// unless you knew to hover a 9-pixel target, and unreachable entirely on a
// touch screen.
function RowTest(props: { run: () => Promise<unknown>; label?: string }) {
  const [state, setState] = useState<'idle' | 'busy' | 'ok' | 'error'>('idle')
  const [message, setMessage] = useState('')
  const test = async () => {
    setState('busy')
    setMessage('')
    try {
      await props.run()
      setState('ok')
    } catch (e) {
      setState('error')
      setMessage((e as Error).message || 'failed')
    }
  }
  return (
    <span className="row-test">
      <button onClick={() => void test()} disabled={state === 'busy'}>
        {state === 'busy' ? 'Testing…' : (props.label ?? 'Test')}
      </button>{' '}
      {state === 'ok' && <span className="ok-text">✓ reachable</span>}
      {state === 'error' && <span className="error-text test-error">✕ {message}</span>}
    </span>
  )
}

// SearchTestDialog is an indexer's search test: one real search, with what
// came back. Reachability only proves the indexer answers t=caps; this proves
// the API key may search and that the configured categories return releases.
// It opens as an ActionDialog so the result lands in the viewport however far
// down the indexer list the trigger was.
function SearchTestDialog(props: {
  name: string
  charged: boolean
  run: (query: string) => Promise<IndexerSearchTestResult>
  onClose: () => void
}) {
  const [query, setQuery] = useState('')
  const fieldId = useId()
  const search = useMutation({ mutationFn: () => props.run(query.trim()) })
  const result = search.data
  return (
    <ActionDialog title={`Search test · ${props.name || 'new indexer'}`} onClose={props.onClose}>
      <form className="form-row" onSubmit={(e) => { e.preventDefault(); search.mutate() }}>
        <label htmlFor={fieldId}>Search for</label>
        <input id={fieldId} value={query} placeholder="blank = latest releases" onChange={(e) => setQuery(e.target.value)} />
        <button type="submit" className="btn-accent" disabled={search.isPending}>
          {search.isPending ? 'Searching…' : 'Run search'}
        </button>
      </form>
      <p className="muted">
        Runs one search with this indexer's categories.
        {props.charged && ' It counts against this indexer’s request limit, like a manual search.'}
      </p>
      {search.isPending && <p role="status">Searching…</p>}
      {search.isError && <p role="alert" className="error-text test-error">✕ {search.error.message}</p>}
      {result && (
        <div role="status">
          <p className={result.count > 0 ? 'ok-text' : 'warning-text'}>
            {result.count > 0
              ? `✓ ${result.count} release${result.count === 1 ? '' : 's'} for ${result.query ? `“${result.query}”` : 'the latest releases'}`
              : `The indexer answered, but returned nothing for ${result.query ? `“${result.query}”` : 'the latest releases'}. Check its categories, or try another search.`}
            {' '}<span className="muted">({result.durationMs} ms)</span>
          </p>
          {result.releases.length > 0 && (
            <ul className="search-test-results">
              {result.releases.map((r, i) => (
                <li key={i}>
                  <span className="mono">{r.title}</span>
                  <span className="muted">
                    {[fmtBytes(r.size), r.seeders !== undefined ? `${r.seeders} seeders` : ''].filter(Boolean).join(' · ')}
                  </span>
                </li>
              ))}
            </ul>
          )}
          {result.count > result.releases.length && (
            <p className="muted">Showing the first {result.releases.length}.</p>
          )}
        </div>
      )}
    </ActionDialog>
  )
}

// Indexer + download client management, embedded in the Settings page.
/**
 * isUsenetClient decides the default for "clean up after import".
 *
 * Usenet has no obligation once the download is done, so the payload is scratch
 * space and deleting it is tidying up. A torrent is still seeding, and Curator
 * cannot yet tell "finished seeding" from "seeding happily", so throwing its
 * data away has to stay a deliberate choice. The server applies the same split.
 */
function isUsenetClient(type: string): boolean {
  return type === 'sabnzbd' || type === 'nzbget' || type === 'nzbd'
}

function isNativeRunnerClient(type: string): boolean {
  return type === 'nzbd' || type === 'runner-torrent'
}

export function AcquisitionSettings() {
  const [runnerAdvanced, setRunnerAdvanced] = useState(false)
  const qc = useQueryClient()
  const indexers = useQuery({ queryKey: ['indexers'], queryFn: getIndexers })
  const [budgetEdit, setBudgetEdit] = useState<{id:number; name:string; enabled:boolean; cap:number} | null>(null)
  const [searchTest, setSearchTest] = useState<{id?: number; name: string; limited: boolean} | null>(null)
  const saveBudget = useMutation({
    mutationFn: () => updateIndexerBudget(budgetEdit!.id, budgetEdit!.enabled ? budgetEdit!.cap : 0),
    onSuccess: () => { setBudgetEdit(null); void qc.invalidateQueries({queryKey:['indexers']}) },
  })
  const clients = useQuery({ queryKey: ['downloadclients'], queryFn: getDownloadClients })

  const [idx, setIdx] = useState<IndexerInput>({ name: '', url: '', apiKey: '', protocol: 'torrent' })
  const [idxLimitEnabled, setIdxLimitEnabled] = useState(false)
  const [idxLimit, setIdxLimit] = useState(100)
  const [idxMsg, setIdxMsg] = useState('')
  const [cli, setCli] = useState<DownloadClientInput>({
    type: 'qbittorrent', name: '', url: '', username: '', password: '', category: 'monarr',
  })
  const [cliPort, setCliPort] = useState(CLIENT_DEFAULT_PORTS.qbittorrent)
  const [cliMsg, setCliMsg] = useState('')
  // Remote path mapping (optional): the client's completed folder as IT
  // reports it, and the path Curator sees the same files at.
  const [mapRemote, setMapRemote] = useState('')
  const [mapLocal, setMapLocal] = useState('')
  const cliPayload = (): DownloadClientInput => ({
    ...cli,
    url: composeHostPort(cli.url, cliPort),
    pathMappings:
      mapRemote.trim() && mapLocal.trim()
        ? [{ remote: mapRemote.trim(), local: mapLocal.trim() }]
        : undefined,
  })

  const testIdx = useMutation({
    mutationFn: () => testIndexer(idx),
    onSuccess: () => setIdxMsg('✓ indexer reachable'),
    onError: (e) => setIdxMsg(`✕ ${(e as Error).message}`),
  })
  const saveIdx = useMutation({
    mutationFn: () => addIndexer({ ...idx, enabled: true, dailyRequestCap: idxLimitEnabled ? idxLimit : 0 }),
    onSuccess: () => {
      setIdx({ name: '', url: '', apiKey: '', protocol: idx.protocol })
      setIdxLimitEnabled(false)
      setIdxLimit(100)
      setIdxMsg('')
      void qc.invalidateQueries({ queryKey: ['indexers'] })
    },
    onError: (e) => setIdxMsg(`✕ ${(e as Error).message}`),
  })
  const delIdx = useMutation({
    mutationFn: deleteIndexer,
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['indexers'] }),
  })

  const testCli = useMutation({
    mutationFn: () => testDownloadClient(cliPayload()),
    onSuccess: () => setCliMsg('✓ client reachable'),
    onError: (e) => setCliMsg(`✕ ${(e as Error).message}`),
  })
  const saveCli = useMutation({
    mutationFn: () => addDownloadClient({ ...cliPayload(), enabled: true }),
    onSuccess: () => {
      setCli({ type: cli.type, name: '', url: '', username: '', password: '', category: 'monarr' })
      setCliPort(CLIENT_DEFAULT_PORTS[cli.type])
      setMapRemote('')
      setMapLocal('')
      setCliMsg('')
      void qc.invalidateQueries({ queryKey: ['downloadclients'] })
    },
    onError: (e) => setCliMsg(`✕ ${(e as Error).message}`),
  })
  const delCli = useMutation({
    mutationFn: deleteDownloadClient,
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['downloadclients'] }),
  })
  // Flip one boolean on a saved client, sending the rest back untouched. The
  // masked password round-trips and is preserved server-side, so this never
  // blanks credentials.
  //
  // One mutation rather than one per checkbox: the row has two of them now and
  // a third would otherwise mean a third near-identical copy of this payload,
  // each an opportunity to forget a field and quietly reset it.
  const toggleClient = useMutation({
    mutationFn: ({ c, patch }: { c: DownloadClientConfig; patch: Partial<DownloadClientConfig> }) =>
      updateDownloadClient(c.id, {
        type: c.type, name: c.name, url: c.url,
        username: c.username, password: c.password,
        category: c.category, enabled: c.enabled,
        manualApproval: c.manualApproval, removeCompleted: c.removeCompleted,
        mode: c.mode, pathMappings: c.pathMappings,
        ...patch,
      }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['downloadclients'] }),
  })

  return (
    <>
      {budgetEdit && <ActionDialog title={`Request cap · ${budgetEdit.name}`} onClose={()=>setBudgetEdit(null)}>
        <label className="inline-control"><input type="checkbox" checked={budgetEdit.enabled} onChange={(e)=>setBudgetEdit({...budgetEdit,enabled:e.target.checked})}/> Limit API requests</label>
        {budgetEdit.enabled && <label>Requests per rolling day <input type="number" min="1" step="1" value={budgetEdit.cap} onChange={(e)=>setBudgetEdit({...budgetEdit,cap:Math.max(1,Number(e.target.value))})}/></label>}
        <p className="muted">This limit applies to RSS, automatic search and manual search for this indexer. Provider retry delays and grab limits still apply; existing usage is retained when the limit changes.</p>
        {saveBudget.error && <p role="alert">{saveBudget.error.message}</p>}
        <button disabled={saveBudget.isPending || (budgetEdit.enabled && (!Number.isInteger(budgetEdit.cap) || budgetEdit.cap < 1))} onClick={()=>saveBudget.mutate()}>Save request limit</button>
      </ActionDialog>}
      {searchTest && <SearchTestDialog
        name={searchTest.name}
        charged={searchTest.limited}
        run={(query) => searchTest.id !== undefined ? testIndexerSearchById(searchTest.id, query) : testIndexerSearch(idx, query)}
        onClose={() => setSearchTest(null)}
      />}
      <section className="panel" id="indexers">
        <h2>Indexers</h2>
        <p className="muted">
          Newznab/Torznab endpoints — point these at Prowlarr or Jackett proxies, or directly at
          an indexer's API. Torrent indexers feed qBittorrent; usenet feeds SABnzbd.
        </p>
        <div className="table-scroll">
          <table>
            <tbody>
              {indexers.data?.map((i) => (
                <tr key={i.id}>
                  <td>{i.name}</td>
                  <td className="mono muted path-text">{i.url}</td>
                  <td>
                    <span className="pill pill-neutral">{i.protocol}</span>
                  </td>
                  <td>
                    <RowTest label="Test reachability" run={() => testIndexerById(i.id)} />
                    <button onClick={(event)=>{focusActionTrigger(event);setSearchTest({id:i.id,name:i.name,limited:(i.dailyRequestCap ?? 0)>0})}}>Test search</button>
                    <button onClick={(event)=>{focusActionTrigger(event);saveBudget.reset();const cap=i.dailyRequestCap ?? 0;setBudgetEdit({id:i.id,name:i.name,enabled:cap>0,cap:cap>0?cap:100})}}>Request limit</button>
                  </td>
                  <td>
                    <button onClick={() => delIdx.mutate(i.id)}>Remove</button>
                  </td>
                </tr>
              ))}
              {indexers.data?.length === 0 && (
                <tr>
                  <td className="muted">No indexers yet.</td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
        <div className="form-row">
          <input placeholder="Name" value={idx.name} onChange={(e) => setIdx({ ...idx, name: e.target.value })} />
          <input placeholder="URL (http://prowlarr:9696/1)" value={idx.url} onChange={(e) => setIdx({ ...idx, url: e.target.value })} />
          <input placeholder="API key" value={idx.apiKey} onChange={(e) => setIdx({ ...idx, apiKey: e.target.value })} />
          <label className="inline-control"><input type="checkbox" checked={idxLimitEnabled} onChange={e=>setIdxLimitEnabled(e.target.checked)}/> Limit API requests</label>
          {idxLimitEnabled && <label>Requests per rolling day
            <input type="number" min="1" step="1" value={idxLimit} onChange={e=>setIdxLimit(Math.max(1,Number(e.target.value)))}/>
          </label>}
          <select value={idx.protocol} onChange={(e) => setIdx({ ...idx, protocol: e.target.value as 'torrent' | 'usenet' })}>
            <option value="torrent">torrent</option>
            <option value="usenet">usenet</option>
          </select>
          <button onClick={() => testIdx.mutate()} disabled={testIdx.isPending || !idx.url}>
            Test reachability
          </button>
          <button onClick={(event) => { focusActionTrigger(event); setSearchTest({ name: idx.name, limited: false }) }} disabled={!idx.url}>
            Test search
          </button>
          <button className="btn-accent" onClick={() => saveIdx.mutate()} disabled={saveIdx.isPending || !idx.name || !idx.url || (idxLimitEnabled && (!Number.isInteger(idxLimit) || idxLimit < 1))}>
            Add indexer
          </button>
        </div>
        <p className="muted">The request limit is independent for each indexer and applies to RSS, automatic search and manual search. When off, requests are unlimited apart from provider retry delays and grab limits.</p>
        {idxMsg && <p className={idxMsg.startsWith('✓') ? 'ok-text' : 'error-text'}>{idxMsg}</p>}
      </section>

      <section className="panel" id="downloadclients">
        <h2>Download clients</h2>
        <p className="muted">
          Downloads land wherever the client itself is configured to put finished files
          (NZBGet's DestDir / category folder, qBittorrent's save path, …) — Curator then
          imports from the path the client reports. That path must be visible to Curator; if
          the client runs on another host or container and reports a different path than
          Curator mounts, set a remote path mapping below.
        </p>
        <div className="table-scroll">
          <table>
            <tbody>
              {clients.data?.map((c) => (
                <tr key={c.id}>
                  <td>{c.name}</td>
                  <td>
                    <span className="pill pill-neutral">{c.type}</span>
                  </td>
                  <td className="mono muted path-text">{c.url}</td>
                  <td className="muted">{c.category}</td>
                  <td className="mono muted path-text">
                    {c.pathMappings?.length
                      ? `${c.pathMappings[0].remote} → ${c.pathMappings[0].local}`
                      : ''}
                  </td>
                  <td>
                    <span
                      className={c.mode === 'push' ? 'pill pill-ok' : 'pill pill-neutral'}
                      title={
                        c.mode === 'push'
                          ? 'Live: subscribed to this client\u2019s event stream (the 30s poll still runs underneath)'
                          : 'Polled every 30 seconds'
                      }
                    >
                      {c.mode === 'push' ? 'live' : 'poll'}
                    </span>
                  </td>
                  <td>
                    <label
                      className="approval-toggle"
                      title="Hold this client's completed downloads for manual approval before import"
                    >
                      <input
                        type="checkbox"
                        checked={!!c.manualApproval}
                        onChange={() =>
                          toggleClient.mutate({ c, patch: { manualApproval: !c.manualApproval } })
                        }
                        disabled={toggleClient.isPending}
                      />{' '}
                      Approve imports
                    </label>


                    {isNativeRunnerClient(c.type) ? (
                      <span className="muted">Verified per-file cleanup managed by Curator</span>
                    ) : (
                      <label
                        className="approval-toggle"
                        title={
                          isUsenetClient(c.type)
                            ? 'Delete the payload from this client once Curator has imported it. Without this, every grab leaves a second full copy behind.'
                            : 'Delete the payload once imported. This torrent is still seeding — turning it on throws that away.'
                        }
                      >
                        <input
                          type="checkbox"
                          checked={!!c.removeCompleted}
                          onChange={() =>
                            toggleClient.mutate({ c, patch: { removeCompleted: !c.removeCompleted } })
                          }
                          disabled={toggleClient.isPending}
                        />{' '}
                        Clean up after import
                      </label>
                    )}
                  </td>
                  <td>
                    <RowTest run={() => testDownloadClientById(c.id)} />
                  </td>
                  <td>
                    <button onClick={() => delCli.mutate(c.id)}>Remove</button>
                  </td>
                </tr>
              ))}
              {clients.data?.length === 0 && (
                <tr>
                  <td className="muted">No download clients yet.</td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
        <div className="form-row">
          <select
            value={cli.type}
            onChange={(e) => {
              const type = e.target.value as DownloadClientInput['type']
              setCli({ ...cli, type })
              setCliPort(CLIENT_DEFAULT_PORTS[type])
            }}
          >
            <option value="qbittorrent">qBittorrent</option>
            <option value="transmission">Transmission</option>
            <option value="deluge">Deluge</option>
            <option value="sabnzbd">SABnzbd</option>
            <option value="nzbget">NZBGet</option>
            <option value="nzbd">Runner · Usenet</option>
            <option value="runner-torrent">Runner · native torrent</option>
          </select>
          <input placeholder="Name" value={cli.name} onChange={(e) => setCli({ ...cli, name: e.target.value })} />
          <input
            placeholder="Host (192.168.1.10)"
            value={cli.url}
            onChange={(e) => setCli({ ...cli, url: e.target.value })}
          />
          <input
            placeholder="Port"
            aria-label="Port"
            style={{ width: 80 }}
            value={cliPort}
            onChange={(e) => setCliPort(e.target.value.replace(/[^0-9]/g, ''))}
          />
          {cli.type === 'sabnzbd' ? (
            <input type="password" placeholder="API key" value={cli.password} onChange={(e) => setCli({ ...cli, password: e.target.value })} />
          ) : isNativeRunnerClient(cli.type) ? (
            // nzbd takes either a token or a username/password on the same
            // header. Leave the username blank and the password field is
            // read as a token, which is the credential its docs hand out.
            <>
              <input placeholder="Username (blank if using a token)" value={cli.username} onChange={(e) => setCli({ ...cli, username: e.target.value })} />
              <input type="password" placeholder="Token, or password" value={cli.password} onChange={(e) => setCli({ ...cli, password: e.target.value })} />
            </>
          ) : cli.type === 'deluge' ? (
            <input type="password" placeholder="Web password" value={cli.password} onChange={(e) => setCli({ ...cli, password: e.target.value })} />
          ) : (
            <>
              <input placeholder="Username (blank if no auth)" value={cli.username} onChange={(e) => setCli({ ...cli, username: e.target.value })} />
              <input type="password" placeholder="Password (blank if no auth)" value={cli.password} onChange={(e) => setCli({ ...cli, password: e.target.value })} />
            </>
          )}
          <input placeholder="Category" value={cli.category} onChange={(e) => setCli({ ...cli, category: e.target.value })} style={{ minWidth: 110 }} />
        </div>
        <div className="form-row">
          <input
            placeholder="Remote path the client reports (optional, e.g. /data/completed)"
            aria-label="Remote path"
            value={mapRemote}
            onChange={(e) => setMapRemote(e.target.value)}
            style={{ minWidth: 260 }}
          />
          <span className="muted">→</span>
          <input
            placeholder="Same folder as Curator sees it (e.g. /pool/downloads)"
            aria-label="Local path"
            value={mapLocal}
            onChange={(e) => setMapLocal(e.target.value)}
            style={{ minWidth: 260 }}
          />
          <label className="approval-toggle" title="Hold completed downloads for manual approval before import">
            <input
              type="checkbox"
              checked={!!cli.manualApproval}
              onChange={(e) => setCli({ ...cli, manualApproval: e.target.checked })}
            />{' '}
            Require approval
          </label>
          {isNativeRunnerClient(cli.type) ? (
            <p className="muted">Curator cleans verified imported files from Runner deliveries and keeps unresolved payload files available in Resolve.{cli.type === 'runner-torrent' ? ' Native torrent acquisitions use a separate managed copy; the seed source keeps its own policy. The server must advertise native-torrent-deliveries-v1.' : ''}</p>
          ) : (
            <label
              className="approval-toggle"
              title="Delete the payload from the client once Curator has imported it. Without this, every grab leaves a second full copy behind — and when the download disk and the library are different filesystems, that copy is real bytes rather than a hardlink."
            >
              <input
                type="checkbox"
                checked={cli.removeCompleted ?? isUsenetClient(cli.type)}
                onChange={(e) => setCli({ ...cli, removeCompleted: e.target.checked })}
              />{' '}
              Clean up after import
            </label>
          )}
          {isNativeRunnerClient(cli.type) && (
            <label
              className="approval-toggle"
              title="Live: hold nzbd's event stream open so a finished download is imported the moment it finishes, instead of up to 30s later. The 30s poll keeps running either way — this only removes the wait."
            >
              <input
                type="checkbox"
                checked={cli.mode !== 'poll'}
                onChange={(e) => setCli({ ...cli, mode: e.target.checked ? 'push' : 'poll' })}
              />{' '}
              Live updates
            </label>
          )}
          <button onClick={() => testCli.mutate()} disabled={testCli.isPending || !cli.url}>
            Test
          </button>
          <button className="btn-accent" onClick={() => saveCli.mutate()} disabled={saveCli.isPending || !cli.name || !cli.url}>
            Add client
          </button>
        </div>
        {cliMsg && <p className={cliMsg.startsWith('✓') ? 'ok-text' : 'error-text'}>{cliMsg}</p>}
      {clients.data?.some(c => c.type === 'nzbd' || c.type === 'runner-torrent') && <details onToggle={event => setRunnerAdvanced(event.currentTarget.open)}><summary>Advanced Runner integration</summary>{runnerAdvanced && <RunnerRecoverySettings />}</details>}
      </section>
    </>
  )
}

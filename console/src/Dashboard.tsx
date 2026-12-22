import { useCallback, useState } from 'react'
import { Activity, ArrowDownRight, ArrowRight, Ban, CheckCircle2, CircleHelp, Clock3, Layers3, RotateCw, Search, TriangleAlert } from 'lucide-react'
import { api, duration, label, stamp, type RunList, type RunSummary } from './api'
import { useResource } from './useResource'

type DashboardPage = RunList & { totalAtLeast?: boolean; summaries: RunSummary[]; unavailable: string[] }

export async function loadDashboard(after: string, signal: AbortSignal): Promise<DashboardPage> {
  const page = await api<RunList & { totalAtLeast?: boolean }>(`/incidents?limit=8&after=${encodeURIComponent(after)}`, { signal })
  const summaries: RunSummary[] = [], unavailable: string[] = []
  for (let i = 0; i < page.runIds.length; i += 2) {
    const ids = page.runIds.slice(i, i + 2)
    const results = await Promise.allSettled(ids.map(id => api<RunSummary>(`/incidents/${id}/summary`, { signal })))
    if (signal.aborted) throw signal.reason
    results.forEach((item, index) => {
      if (item.status === 'fulfilled') summaries.push(item.value)
      else unavailable.push(ids[index])
    })
  }
  return { ...page, summaries, unavailable }
}

export function filterRuns(rows: RunSummary[], search: string, status: string, date: string, sort: string) {
  return rows.filter(r => r.runId.includes(search.toLowerCase()) && (!status || r.outcome === status) &&
    (!date || stamp(r.startNs).startsWith(date)))
    .sort((a,b) => sort === 'id' ? a.runId.localeCompare(b.runId)
      : a.startNs.length === b.startNs.length ? b.startNs.localeCompare(a.startNs) : b.startNs.length - a.startNs.length)
}

export function Status({ value }: { value: string }) {
  const tone = value === 'incident.completed' || value === 'COMMITTED' ? 'good'
    : value === 'incident.denied' || value.includes('REJECTED') ? 'warn'
    : value.includes('failed') || value.includes('FAIL') || value === 'ROLLED_BACK' ? 'bad' : 'muted'
  return <span className={`pill ${tone}`}><i />{value === 'UNKNOWN' ? 'Unknown' : label(value).toLowerCase()}</span>
}

export function Dashboard({ navigate }: { navigate: (path: string) => void }) {
  const [cursors, setCursors] = useState([''])
  const [query, setQuery] = useState('')
  const [status, setStatus] = useState('')
  const [date, setDate] = useState('')
  const [sort, setSort] = useState('recent')
  const after = cursors.at(-1)!
  const load = useCallback((signal: AbortSignal) => loadDashboard(after, signal), [after])
  const { data, error, refresh } = useResource(load, 20000)
  const rows = data?.summaries ?? []
  const visible = filterRuns(rows, query, status, date, sort)
  const count = (predicate: (r: RunSummary) => boolean) => rows.filter(predicate).length
  const sum = (field: 'verified' | 'rejected' | 'unknown') => rows.reduce((n,r) => n + r[field],0)
  const cards = [
    { name: 'Total incidents', value: data?.total === undefined ? '—' : `${data.total}${data.totalAtLeast ? '+' : ''}`, Icon: Layers3, tone: 'blue' },
    { name: 'Active / unresolved', value: count(r => r.outcome === 'UNKNOWN'), Icon: Activity, tone: 'blue' },
    { name: 'Completed', value: count(r => r.outcome === 'incident.completed'), Icon: CheckCircle2, tone: 'good' },
    { name: 'Failed executions', value: count(r => r.outcome === 'incident.failed'), Icon: TriangleAlert, tone: 'bad' },
    { name: 'Rejected writes', value: sum('rejected'), Icon: Ban, tone: 'warn' },
    { name: 'Unknown writes', value: sum('unknown'), Icon: CircleHelp, tone: 'muted' },
    { name: 'Verified commits', value: sum('verified'), Icon: ArrowDownRight, tone: 'good' },
  ]
  return <>
    <header className="page-heading">
      <div><h1>Incident overview</h1><p>Inspect execution traces and verify state changes.</p></div>
      <button className="button" onClick={refresh}><RotateCw size={15}/> Refresh</button>
    </header>
    <section className="metrics" aria-label="Incident metrics">
      {cards.map(({ name, value, Icon, tone }) => <div className="metric" key={name}>
        <Icon size={17} className={tone} /><span>{name}</span><strong>{data ? value : '—'}</strong>
      </div>)}
    </section>
    {error && <p className="notice bad" role="alert">{error}{data && ' Showing the last successful refresh.'}</p>}
    <section className="panel incidents">
      <div className="panel-title"><div><h2>Incident runs</h2><p>Status and mutation counts cover this page.</p></div>
        <span className="subtle"><Clock3 size={14}/> {data ? 'Refreshes every 20 s' : 'Waiting for data'}</span></div>
      <div className="toolbar">
        <label className="search"><Search size={16}/><input aria-label="Filter page by run ID" placeholder="Filter run ID" value={query} onChange={e=>setQuery(e.target.value)}/></label>
        <select aria-label="Status" value={status} onChange={e=>setStatus(e.target.value)}><option value="">All statuses</option>
          <option value="incident.completed">Completed</option><option value="incident.failed">Failed</option><option value="incident.denied">Denied</option>
          <option value="incident.cancelled">Cancelled</option><option value="UNKNOWN">Unknown</option></select>
        <input aria-label="Start date UTC" type="date" value={date} onChange={e=>setDate(e.target.value)}/>
        <select aria-label="Sort runs on this page" value={sort} onChange={e=>setSort(e.target.value)}>
          <option value="recent">Newest on page</option><option value="id">Run ID</option></select>
      </div>
      {!data && !error && <p className="empty" role="status">Loading incident runs…</p>}
      {data && <div className="table-scroll"><table><thead><tr><th>Run / Summary</th><th>Outcome</th><th>Start / End (UTC)</th><th>Duration</th><th>Spans / Events</th><th>Verification</th><th><span className="sr-only">Open</span></th></tr></thead>
        <tbody>{visible.map(row => <tr key={row.runId}>
          <td><a href={`/incidents/${row.runId}`} onClick={e=>{ if (!e.metaKey && !e.ctrlKey && !e.shiftKey) {e.preventDefault();navigate(e.currentTarget.pathname)} }} className="mono run-id">{row.runId}</a>
            <small>{row.summary}</small></td>
          <td><Status value={row.outcome}/></td>
          <td className="time-cell"><span>{stamp(row.startNs)}</span><small>{stamp(row.endNs)}</small></td>
          <td>{duration(row.startNs,row.endNs)}</td><td className="mono">{row.spans} / {row.events}</td>
          <td>{row.verified ? <span className="good">{row.verified} verified</span> : row.rejected ? 'Write blocked' : 'Unknown / no verified commit'}</td>
          <td><button className="icon-button" aria-label={`Open ${row.runId}`} onClick={()=>navigate(`/incidents/${row.runId}`)}><ArrowRight size={17}/></button></td>
        </tr>)}</tbody></table>
        {!visible.length && <p className="empty">{rows.length ? 'No runs match the page filters.' : 'No incident summaries available on this page.'}</p>}
        {data.unavailable.length>0 && <p className="notice warn">Some summaries are unavailable. {data.unavailable.map(id=><button className="text-button mono" key={id} onClick={()=>navigate(`/incidents/${id}`)}>{id.slice(0,8)}</button>)}</p>}
      </div>}
      <footer className="pagination"><span>Page {cursors.length} · {visible.length} shown</span><div>
        <button className="button" disabled={cursors.length===1} onClick={()=>setCursors(cursors.slice(0,-1))}>Previous</button>
        <button className="button" disabled={!data?.next} onClick={()=>data?.next && setCursors([...cursors,data.next])}>Next</button>
      </div></footer>
    </section>
  </>
}

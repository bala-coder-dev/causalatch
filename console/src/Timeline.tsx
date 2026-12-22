import { useMemo, useState } from 'react'
import { duration, label, stamp, type GraphNode } from './api'

export function Timeline({ nodes, selected, select, inspect }: {
  nodes:GraphNode[];selected:string;select:(id:string)=>void;inspect:(id:string)=>void
}) {
  const [source,setSource]=useState('')
  const [filter,setFilter]=useState('')
  const [failed,setFailed]=useState(false)
  const [page,setPage]=useState(0)
  const rows=useMemo(()=>nodes.filter(n=>(!source||n.source===source)&&(!failed||n.failed)&&
    `${n.id} ${label(n.kind)}`.toLowerCase().includes(filter.toLowerCase())),[nodes,source,failed,filter])
  const selectedIndex=rows.findIndex(n=>n.id===selected)
  const size=50
  const bounded=Math.min(page,Math.max(0,Math.ceil(rows.length/size)-1))
  const visible=rows.slice(bounded*size,(bounded+1)*size)
  return <section className="panel">
    <div className="panel-title"><div><h2>Execution timeline</h2><p>Event time and backend sequence. Ingestion order is not shown.</p></div></div>
    <div className="toolbar">
      <label className="search"><input aria-label="Filter events" placeholder="Find event type or ID" value={filter} onChange={e=>{setFilter(e.target.value);setPage(0)}}/></label>
      <select aria-label="Timeline source" value={source} onChange={e=>{setSource(e.target.value);setPage(0)}}>
        <option value="">All sources</option><option value="bbolt">Runtime records</option><option value="otel">Telemetry spans</option>
      </select>
      {selectedIndex>=0&&Math.floor(selectedIndex/size)!==bounded&&<button className="button" onClick={()=>setPage(Math.floor(selectedIndex/size))}>Jump to selection</button>}
      <label className="subtle"><input type="checkbox" checked={failed} onChange={e=>{setFailed(e.target.checked);setPage(0)}}/> Failures only</label>
    </div>
    {!visible.length?<p className="empty">No matching timeline events.</p>:
    <div className="table-scroll"><table><thead><tr><th>Event / ID</th><th>Event time (UTC)</th><th>Duration</th><th>Source</th><th>Sequence</th><th><span className="sr-only">Evidence</span></th></tr></thead>
      <tbody>{visible.map(n=><tr key={n.id} className={n.id===selected?'selected-row':''}>
        <td><button className={`text-button ${n.failed?'bad':''}`} aria-pressed={n.id===selected} onClick={()=>select(n.id)}>{label(n.kind)}</button><small className="mono identifier">{n.id}</small></td>
        <td className="time-cell">{stamp(n.startNs)}</td><td>{duration(n.startNs,n.endNs)}</td>
        <td>{n.source==='bbolt'?'bbolt':'OTel'}</td><td>{n.sequence??'—'}</td>
        <td><button className="button" onClick={()=>inspect(n.id)}>Evidence</button></td>
      </tr>)}</tbody></table></div>}
    <footer className="pagination"><span>{rows.length} matching · Page {bounded+1}</span><div>
      <button className="button" disabled={!bounded} onClick={()=>setPage(bounded-1)}>Previous</button>
      <button className="button" disabled={(bounded+1)*size>=rows.length} onClick={()=>setPage(bounded+1)}>Next</button>
    </div></footer>
  </section>
}

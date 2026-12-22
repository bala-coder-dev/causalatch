import { useMemo, useState } from 'react'
import { CheckCircle2, CircleHelp } from 'lucide-react'
import { label, stamp, type Incident, type Stage } from './api'
import { Status } from './Dashboard'

export function StageRow({ stage, time, open, unconfirmed = false }: {stage:Stage;time?:string;open:(id:string)=>void;unconfirmed?:boolean}) {
  const title=unconfirmed?'Verification record (unconfirmed)':stage.name==='authorization' ? stage.decision==='denied' ? 'Authorization denied' : stage.decision==='allowed' ? 'Authorized' : 'Authorization decision' : label(stage.name)
  return <button className="stage" onClick={()=>open(stage.evidence)}>
    <span><strong>{title}</strong><small className="mono">{stage.evidence}</small></span>
    <span><small>{time ? stamp(time) : 'bbolt evidence'}</small>
      {stage.version!==undefined&&<small>Version {stage.version}</small>}
      {stage.deadlineMs!==undefined&&<small>{stage.elapsedMs??0} / {stage.deadlineMs} ms</small>}
      {stage.failed&&<small className="bad">Failure recorded</small>}</span>
  </button>
}

export function Evidence({ incident, selected, select, open }: {incident:Incident;selected:string;select:(id:string)=>void;open:(id:string)=>void}) {
  const [filter,setFilter]=useState('')
  const [page,setPage]=useState(0)
  const [mutationPage,setMutationPage]=useState(0)
  const indexed=useMemo(()=>new Map(incident.graph.nodes.map(n=>[n.id,n])),[incident.graph.nodes])
  const records=useMemo(()=>incident.graph.nodes.filter(n=>n.source==='bbolt'&&
    `${n.id} ${n.kind}`.toLowerCase().includes(filter.toLowerCase())),[incident.graph.nodes,filter])
  const bounded=Math.min(page,Math.max(0,Math.ceil(records.length/50)-1))
  const mutations=incident.explanation.mutations
  const pageOfMutations=Math.min(mutationPage,Math.max(0,Math.ceil(mutations.length/8)-1))
  return <section className="panel evidence">
    <div className="panel-title"><div><h2>Evidence explorer</h2><p>Authoritative bbolt records and mutation stages.</p></div></div>
    <div className="panel-pad">
      {!incident.explanation.mutations.length&&<p className="empty">No authoritative mutation request is present.</p>}
      {mutations.slice(pageOfMutations*8,(pageOfMutations+1)*8).map(m=><article className="mutation" key={m.request}>
        <header><div><h3 className="mono">{m.request}</h3><Status value={m.outcome}/></div>
          <span className={m.verified?'good':'warn'}>{m.verified?<CheckCircle2 size={15}/>:<CircleHelp size={15}/>}
            {m.verified?'Verified commit':m.outcome==='REJECTED_BEFORE_DISPATCH'?'Write blocked':'Verification unknown'}</span></header>
        <div className="stages">{m.stages.map(s=><StageRow key={s.evidence} stage={s} time={indexed.get(s.evidence)?.startNs} open={open} unconfirmed={s.name==='verified'&&!m.verified}/>)}</div>
        {m.missing.length>0&&<p className="notice warn">Missing evidence · {m.missing.map(label).join(', ')}</p>}
      </article>)}
      {mutations.length>8&&<footer className="pagination"><span>{mutations.length} mutation attempts</span><div>
        <button className="button" disabled={!pageOfMutations} onClick={()=>setMutationPage(pageOfMutations-1)}>Previous mutations</button>
        <button className="button" disabled={(pageOfMutations+1)*8>=mutations.length} onClick={()=>setMutationPage(pageOfMutations+1)}>Next mutations</button>
      </div></footer>}
      <div className="toolbar"><label className="search"><input aria-label="Filter bbolt records" placeholder="Filter authoritative records" value={filter} onChange={e=>{setFilter(e.target.value);setPage(0)}}/></label></div>
      {!records.length&&<p className="empty">No matching authoritative records.</p>}
      {records.slice(bounded*50,(bounded+1)*50).map(n=><div className={`evidence-row ${n.id===selected?'selected-row':''}`} key={n.id}>
        <button className="text-button mono" onClick={()=>select(n.id)}>{n.id}</button><span>{label(n.kind)}</span>
        <small>{stamp(n.startNs)} · bbolt</small><button className="button" onClick={()=>open(n.id)}>Graph</button>
      </div>)}
      <footer className="pagination"><span>{records.length} records · Page {bounded+1}</span><div>
        <button className="button" disabled={!bounded} onClick={()=>setPage(bounded-1)}>Previous</button>
        <button className="button" disabled={(bounded+1)*50>=records.length} onClick={()=>setPage(bounded+1)}>Next</button>
      </div></footer>
    </div>
  </section>
}

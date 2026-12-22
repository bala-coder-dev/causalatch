import { useMemo, useState } from 'react'
import { label, type Incident } from './api'
import { Status } from './Dashboard'
import { StageRow } from './Evidence'

export function Explanation({ incident, open, evidence }: {incident:Incident;open:(id:string)=>void;evidence:(id:string)=>void}) {
  const e=incident.explanation
  const [expanded,setExpanded]=useState(false)
  const nodes=useMemo(()=>new Map(incident.graph.nodes.map(n=>[n.id,n])),[incident.graph.nodes])
  const failures=incident.graph.nodes.filter(n=>n.failed)
  const limit=expanded?60:12
  const show=(items:string[],empty:string)=>items.length?items.slice(0,limit).map(id=>
    <button className="link-row" key={id} onClick={()=>open(id)}><span>{label(nodes.get(id)?.kind??'unresolved reference')}</span><code>{id}</code></button>
  ):<p>{empty}</p>
  return <section className="panel explanation">
    <div className="panel-title"><div><h2>Evidence-backed explanation</h2><p>{e.summary}</p></div><Status value={e.outcome}/></div>
    <div className="panel-pad explain-grid">
      <article><h3>Outcome provenance</h3><p>{label(e.confidence)} · {e.complete?'Terminal evidence available':'Reconstruction incomplete'}</p>
        {e.terminalEvidence&&<button className="link-row" onClick={()=>open(e.terminalEvidence!)}>Inspect terminal evidence</button>}
        {e.mutations.slice(0,limit).map(m=><div className="outcome-row" key={m.request}><Status value={m.outcome}/><button className="text-button" onClick={()=>evidence(m.request)}>View mutation stages</button></div>)}
      </article>
      <article><h3>Deadline decisions</h3>{e.deadlineDecisions.length
        ? e.deadlineDecisions.slice(0,limit).map(s=><StageRow key={s.evidence} stage={s} time={nodes.get(s.evidence)?.startNs} open={open}/>)
        : <p>No deadline decision evidence.</p>}</article>
      <article><h3>Retries and failures</h3>
        <p>{e.retries.length} recorded retries · {failures.length} failure-marked events</p>
        {show([...new Set([...e.retries,...failures.map(n=>n.id)])],'No retry or failure evidence.')}</article>
      <article><h3>Recorded dependencies</h3><p>Runtime waits and producer-supplied span links have separate provenance.</p>
        {e.dependencies.slice(0,limit).map(d=><button key={d.id} className="link-row" onClick={()=>open(d.id)}><span>{label(d.kind)} · {label(d.source)}</span><code>{d.from} → {d.to}</code></button>)}
        {!e.dependencies.length&&<p>No resolved dependencies.</p>}
      </article>
      <article className="issue-section"><h3>Evidence issues</h3>
        {!e.issues.length?<p>No issues reported for this snapshot.</p>:e.issues.slice(0,limit).map((issue,i)=>
          <div className="issue" key={`${issue.code}:${issue.node}:${issue.related}:${i}`}>
            <span className="warn">{label(issue.code)}</span>
            {issue.node&&<button className="text-button mono" onClick={()=>open(issue.node!)}>{issue.node}</button>}
            {issue.related&&<code>{issue.related}</code>}
          </div>)}
      </article>
      {Math.max(failures.length+e.retries.length,e.issues.length,e.dependencies.length,e.deadlineDecisions.length,e.mutations.length)>12&&
        <button className="button" onClick={()=>setExpanded(!expanded)}>{expanded?'Show fewer supporting records':'Show up to 60 supporting records per section'}</button>}
    </div>
  </section>
}

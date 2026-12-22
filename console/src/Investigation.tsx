import { useCallback, useState } from 'react'
import { ArrowLeft, Copy, RotateCw } from 'lucide-react'
import { api, duration, label, stamp, type Incident } from './api'
import { CausalGraph } from './Graph'
import { Status } from './Dashboard'
import { Timeline } from './Timeline'
import { Evidence } from './Evidence'
import { useResource } from './useResource'

export function Inspector({ incident, selected, select }: { incident: Incident; selected: string; select: (id:string)=>void }) {
  const node=incident.graph.nodes.find(n=>n.id===selected)
  const edge=incident.graph.edges.find(e=>e.id===selected)
  const relationships=node ? incident.graph.edges.filter(e=>e.from===selected||e.to===selected) : []
  return <section className="panel inspector" aria-label="Selection details">
    <div className="panel-title"><h2>{edge?'Edge details':'Node details'}</h2></div>
    <div className="inspector-body">
    {!node&&!edge&&<p>Select a graph node or edge to inspect its evidence.</p>}
    {node&&<>
      <h3>{label(node.kind)}</h3><code className="identifier">{node.id}</code>
      <dl><dt>Source</dt><dd>{node.source==='bbolt'?'bbolt runtime record':'OpenTelemetry span'}</dd>
        <dt>Event time</dt><dd>{stamp(node.startNs)}</dd><dt>Duration</dt><dd>{duration(node.startNs,node.endNs)}</dd>
        <dt>Status</dt><dd>{node.failed?'Failure recorded':'No failure flag'}</dd>
        {node.sequence!==undefined&&<><dt>Sequence</dt><dd>{node.sequence}</dd></>}</dl>
      <h3>Relationships</h3>
      {relationships.slice(0,30).map(e=><button className="link-row" key={e.id} onClick={()=>select(e.id)}>
        <span>{label(e.kind)}{e.kind.endsWith('_parent')&&e.to===node.id?' · parent':''}</span><code>{e.from===node.id?e.to:e.from}</code>
      </button>)}
      {relationships.length>30&&<p>Showing 30 of {relationships.length} relationships.</p>}
      {!relationships.length&&<p>No resolved relationships.</p>}
    </>}
    {edge&&<>
      <h3>{label(edge.kind)}</h3><code className="identifier">{edge.id}</code>
      <dl><dt>Provenance</dt><dd>{label(edge.source)}</dd></dl>
      <button className="link-row" onClick={()=>select(edge.from)}><span>From</span><code>{edge.from}</code></button>
      <button className="link-row" onClick={()=>select(edge.to)}><span>To</span><code>{edge.to}</code></button>
      {edge.kind==='correlation'&&<p>Producer-reported association. It does not independently establish causation or a commit.</p>}
    </>}
    </div>
  </section>
}

export function Investigation({ id, location, navigate }: {id:string;location:string;navigate:(path:string,replace?:boolean)=>void}) {
  const load=useCallback((signal:AbortSignal)=>api<Incident>(`/incidents/${id}`,{signal}),[id])
  const {data,error,refresh}=useResource(load)
  const [copy,setCopy]=useState('')
  const params=new URLSearchParams(location.split('?')[1])
  const selected=params.get('selection')??''
  const requestedView=params.get('view')
  const view=requestedView==='timeline'||requestedView==='evidence'?requestedView:'graph'
  const go=(nextView:string,value:string)=>{
    const query=new URLSearchParams(params)
    query.set('view',nextView)
    if (value) query.set('selection',value)
    else query.delete('selection')
    navigate(`/incidents/${id}?${query}`,true)
  }
  const select=(value:string)=>go(view,value)
  return <>
    <button className="text-button back" onClick={()=>navigate('/')}><ArrowLeft size={15}/> All incidents</button>
    <header className="page-heading"><div><h1>Investigation</h1><div className="id-row"><code>{id}</code>
      <button className="icon-button" aria-label="Copy incident ID" onClick={()=>navigator.clipboard.writeText(id).then(()=>setCopy('Copied')).catch(()=>setCopy('Clipboard unavailable'))}><Copy size={14}/></button>
      <span className="subtle" role="status">{copy}</span></div></div>
      <button className="button" onClick={refresh}><RotateCw size={15}/> Refresh</button></header>
    {error&&<p role="alert" className="notice bad">{error}{data&&' Showing the last successful refresh.'}</p>}
    {!data&&!error&&<p className="panel empty" role="status">Loading incident…</p>}
    {data&&<>
      <section className="panel summary-strip"><Status value={data.explanation.outcome}/><span>{data.explanation.summary}</span>
        <span>Runtime <strong>{data.explanation.runtimeEvidence}</strong></span><span>Telemetry <strong>{data.explanation.telemetryEvidence}</strong></span>
        <span>{data.explanation.issues.length} evidence issues</span></section>
      <nav className="views" aria-label="Investigation views">{['graph','timeline','evidence'].map(tab=>
        <button className={view===tab?'view active':'view'} aria-current={view===tab?'page':undefined} key={tab}
          onClick={()=>go(tab,selected)}>{label(tab)}</button>)}</nav>
      <div className="workspace">
        {view==='graph'&&<CausalGraph graph={data.graph} selected={selected} select={select}/>}
        {view==='timeline'&&<Timeline nodes={data.graph.nodes} selected={selected} select={select} inspect={value=>go('evidence',value)}/>}
        {view==='evidence'&&<Evidence incident={data} selected={selected} select={select} open={value=>go('graph',value)}/>}
        <Inspector incident={data} selected={selected} select={select}/></div>
    </>}
  </>
}

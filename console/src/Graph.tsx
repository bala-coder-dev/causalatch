import { useMemo, useRef, useState, type KeyboardEvent, type PointerEvent } from 'react'
import { Crosshair, GitBranch, Minus, Plus } from 'lucide-react'
import { label, type Edge, type GraphNode, type Incident } from './api'

export const edgeColors: Record<string, string> = {
  runtime_parent: '#7ba8ef', runtime_wait: '#f4ba76', span_parent: '#909bb5',
  span_link: '#c4a3ed', correlation: '#5ad4ba', mutation_evidence: '#5de0ae',
}
const dashed = new Set(['runtime_wait','span_link','correlation'])
const MAX_NODES=120
const MAX_EDGES=320

// Wait edges point from the blocked operation toward what it waits for.
export function reachable(start: string, edges: Edge[], direction: 'upstream' | 'downstream') {
  const next = new Map<string,string[]>()
  for (const edge of edges) {
    if (edge.kind === 'correlation' || edge.kind === 'span_link') continue
    const reverse = (direction === 'upstream') !== (edge.kind === 'runtime_wait')
    const [from,to] = reverse ? [edge.to,edge.from] : [edge.from,edge.to]
    const list=next.get(from)
    if (list) list.push(to)
    else next.set(from,[to])
  }
  const visited=new Set([start]), pending=[start]
  for (let i=0;i<pending.length;i++) for (const id of next.get(pending[i]) ?? []) {
    if (!visited.has(id)) {visited.add(id);pending.push(id)}
  }
  return visited
}

function layout(nodes: GraphNode[], edges: Edge[]) {
  const ids=new Set(nodes.map(n=>n.id))
  const parents=new Map(edges.filter(e=>e.kind.endsWith('_parent') && ids.has(e.from)).map(e=>[e.to,e.from]))
  const columns=new Map<number,number>()
  const positions=new Map<string,{x:number,y:number}>()
  for (const item of nodes) {
    let remaining=item.id, depth=0
    while (parents.has(remaining) && depth<15) {remaining=parents.get(remaining)!;depth++}
    const row=columns.get(depth)??0
    columns.set(depth,row+1)
    positions.set(item.id,{x:96+depth*150,y:55+row*76})
  }
  return {positions,width:Math.max(650,...[...positions.values()].map(p=>p.x+100)),
    height:Math.max(315,...[...positions.values()].map(p=>p.y+58))}
}

function keyboard(e: KeyboardEvent<SVGGElement>, select: () => void) {
  if (e.key==='Enter'||e.key===' ') { e.preventDefault(); select() }
}

export function CausalGraph({ graph, selected, select }: {
  graph: Incident['graph']; selected: string; select: (id: string) => void
}) {
  const [source,setSource]=useState('bbolt')
  const [kind,setKind]=useState('')
  const [focus,setFocus]=useState<'all'|'upstream'|'downstream'>('all')
  const [zoom,setZoom]=useState(1)
  const [offset,setOffset]=useState({x:0,y:0})
  const dragging=useRef<{x:number;y:number;startX:number;startY:number;ratio:number}|null>(null)
  const svg=useRef<SVGSVGElement>(null)
  const selectedNode=graph.nodes.find(node=>node.id===selected)
  const selectedEdge=graph.edges.find(edge=>edge.id===selected)
  const rendered=useMemo(()=>{
    const chain=focus!=='all'&&selectedNode ? reachable(selected,graph.edges,focus) : null
    const shown=graph.nodes.filter(n=>(n.id===selected||n.id===selectedEdge?.from||n.id===selectedEdge?.to)||
      ((!source||n.source===source)&&(!chain||chain.has(n.id))))
    const mandatory=shown.filter(n=>n.id===selected||n.id===selectedEdge?.from||n.id===selectedEdge?.to)
    const window=shown.length<=MAX_NODES ? shown : [...mandatory,...shown.filter(n=>!mandatory.includes(n))].slice(0,MAX_NODES)
    const ids=new Set(window.map(n=>n.id))
    const edges=graph.edges.filter(e=>ids.has(e.from)&&ids.has(e.to))
    const filtered=edges.filter(e=>!kind||e.kind===kind||e.id===selected)
    const prioritized=filtered.sort((a,b)=>Number(b.id===selected)-Number(a.id===selected))
    return {shown:window, edges:prioritized.slice(0,MAX_EDGES), remaining:shown.length-window.length,
      hiddenEdges:Math.max(0,filtered.length-MAX_EDGES), ...layout(window,edges)}
  },[graph,source,kind,focus,selected,selectedNode,selectedEdge])
  const missing=useMemo(()=>new Set(graph.issues.filter(i=>i.code.startsWith('missing_')).map(i=>i.node)),[graph.issues])
  function grab(e:PointerEvent<SVGSVGElement>) {
    if ((e.target as Element).closest('[role="button"]'))return
    const width=svg.current?.getBoundingClientRect().width??rendered.width
    dragging.current={x:e.clientX,y:e.clientY,startX:offset.x,startY:offset.y,ratio:rendered.width/width}
    e.currentTarget.setPointerCapture(e.pointerId)
  }
  function move(e:PointerEvent<SVGSVGElement>) {
    const d=dragging.current
    if (d) setOffset({x:d.startX+(e.clientX-d.x)*d.ratio,y:d.startY+(e.clientY-d.y)*d.ratio})
  }
  return <section className="panel graph">
    <div className="panel-title"><div><h2><GitBranch size={16}/> Causal graph</h2><p>{rendered.shown.length} visible nodes · {rendered.edges.length} visible edges</p></div>
      <div className="zoom">
        <button className="icon-button" aria-label="Zoom out" onClick={()=>setZoom(Math.max(.5,zoom-.2))}><Minus size={15}/></button>
        <button className="icon-button" aria-label="Reset graph view" onClick={()=>{setZoom(1);setOffset({x:0,y:0})}}><Crosshair size={15}/></button>
        <button className="icon-button" aria-label="Zoom in" onClick={()=>setZoom(Math.min(3,zoom+.2))}><Plus size={15}/></button>
      </div></div>
    <div className="toolbar graph-toolbar">
      <select aria-label="Graph source" value={source} onChange={e=>setSource(e.target.value)}>
        <option value="bbolt">Runtime evidence</option><option value="otel">Telemetry spans</option><option value="">All sources</option>
      </select>
      <select aria-label="Graph edge type" value={kind} onChange={e=>setKind(e.target.value)}>
        <option value="">All edge types</option>{Object.keys(edgeColors).map(k=><option value={k} key={k}>{label(k)}</option>)}
      </select>
      <select aria-label="Causal focus" value={focus} onChange={e=>setFocus(e.target.value as typeof focus)}>
        <option value="all">Full view</option><option value="upstream" disabled={!selectedNode}>Upstream</option><option value="downstream" disabled={!selectedNode}>Downstream</option>
      </select>
    </div>
    {(rendered.remaining>0||rendered.hiddenEdges>0)&&<p className="graph-limit">{rendered.remaining} nodes and {rendered.hiddenEdges} edges outside the render window. Select an event from the timeline to bring it into view.</p>}
    {!rendered.shown.length ? <p className="empty">No nodes for the selected graph filters.</p> :
      <svg ref={svg} className="graph-svg" aria-label="Incident causal graph" viewBox={`0 0 ${rendered.width} ${rendered.height}`}
        onPointerDown={grab} onPointerMove={move} onPointerUp={()=>{dragging.current=null}} onPointerCancel={()=>{dragging.current=null}}>
        <defs>{Object.entries(edgeColors).map(([name,color])=><marker key={name} id={`arrow-${name}`} markerWidth="7" markerHeight="7" refX="6" refY="3.5" orient="auto"><path d="M0 0 L7 3.5 L0 7 Z" fill={color}/></marker>)}</defs>
        <g transform={`translate(${offset.x} ${offset.y}) scale(${zoom})`}>
          {rendered.edges.map(e=>{
            const a=rendered.positions.get(e.from)!, b=rendered.positions.get(e.to)!
            const sign=b.x>=a.x?1:-1, x=a.x+65*sign, end=b.x-65*sign
            const mid=(x+end)/2
            const path=a.x===b.x ? `M ${a.x+65} ${a.y} C ${a.x+100} ${a.y},${b.x+100} ${b.y},${b.x+65} ${b.y}`
              : `M ${x} ${a.y} C ${mid} ${a.y}, ${mid} ${b.y}, ${end} ${b.y}`
            return <g role="button" tabIndex={0} key={e.id} aria-label={`${label(e.kind)} from ${e.from} to ${e.to}`}
              onClick={()=>select(e.id)} onKeyDown={ev=>keyboard(ev,()=>select(e.id))}>
              <path d={path} fill="none" stroke="transparent" strokeWidth="13"/>
              <path d={path} fill="none" stroke={edgeColors[e.kind]??'#72849b'} strokeWidth={selected===e.id?3:1.35}
                strokeDasharray={dashed.has(e.kind)?'5 4':undefined} markerEnd={edgeColors[e.kind]?`url(#arrow-${e.kind})`:undefined}/>
            </g>
          })}
          {rendered.shown.map(n=>{
            const p=rendered.positions.get(n.id)!
            const name=n.source==='bbolt'?n.id.replace(/^record:/,''):n.kind
            return <g key={n.id} className={`graph-node ${n.id===selected?'selected':''} ${n.failed?'failed':''}`}
              role="button" tabIndex={0} aria-label={`Node ${n.id}`} aria-pressed={n.id===selected} transform={`translate(${p.x} ${p.y})`}
              onClick={()=>select(n.id)} onKeyDown={e=>keyboard(e,()=>select(n.id))}>
              <title>{n.id}</title><rect x="-65" y="-21" width="130" height="42" rx="7"/>
              <text x="-55" y="-1">{name.slice(0,17) || 'Uncataloged span'}</text>
              <text className="node-kind" x="-55" y="13">{n.source==='bbolt'?'Runtime record':'OTel span'}{missing.has(n.id)?' · missing ref':''}</text>
            </g>
          })}
        </g>
      </svg>}
    <div className="legend">{Object.entries(edgeColors).map(([name,color])=><span key={name}><i style={{backgroundColor:color}}/>{label(name)}</span>)}</div>
  </section>
}

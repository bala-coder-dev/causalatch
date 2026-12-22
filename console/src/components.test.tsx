import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { CausalGraph, reachable } from './Graph'
import { Timeline } from './Timeline'
import { Evidence } from './Evidence'
import { Dashboard, filterRuns } from './Dashboard'
import { App } from './App'
import { type Incident, type RunSummary } from './api'

const id='record:write-request'
const node={id,kind:'mutation.requested',startNs:'1797908552721000000',endNs:'1797908552721000000',source:'bbolt'}
const dependency={...node,id:'record:shared-mcp',kind:'dependency'}
const edge={id:'edge1',kind:'runtime_wait',source:'bbolt',from:id,to:dependency.id}
const incident:Incident={runId:'0123456789abcdef0123456789abcdef',graph:{nodes:[node,dependency],edges:[edge],issues:[]},
  explanation:{summary:'Runtime evidence is incomplete.',outcome:'UNKNOWN',complete:false,confidence:'unknown',runtimeEvidence:'present',
    telemetryEvidence:'missing',retries:[],deadlineDecisions:[],dependencies:[edge],issues:[],
    mutations:[{request:id,outcome:'UNKNOWN',verified:false,missing:['committed'],stages:[{name:'requested',evidence:id}]}]}}
const row:RunSummary={runId:incident.runId,summary:'Fixture',outcome:'UNKNOWN',complete:false,startNs:node.startNs,endNs:node.endNs,spans:0,events:2,verified:0,rejected:0,unknown:1}
afterEach(()=>{cleanup();vi.unstubAllGlobals();window.history.replaceState(null,'','/')})

describe('investigation console',()=>{
  it('renders typed graph edges and forwards node and edge selections',()=>{
    const select=vi.fn()
    render(<CausalGraph graph={incident.graph} selected="" select={select}/>)
    fireEvent.click(screen.getByRole('button',{name:`Node ${id}`}))
    fireEvent.click(screen.getByRole('button',{name:/runtime wait from/}))
    expect(select.mock.calls).toEqual([[id],[edge.id]])
    expect([...reachable(id,[edge],'upstream')]).toEqual([id,dependency.id])
    expect([...reachable(dependency.id,[edge],'downstream')]).toEqual([dependency.id,id])
  })
  it('limits the graph render window for 10,000 events',()=>{
    const nodes=Array.from({length:10000},(_,i)=>({...node,id:`record:n${i}`}))
    render(<CausalGraph graph={{nodes,edges:[],issues:[]}} selected="record:n9999" select={()=>{}}/>)
    expect(screen.getAllByRole('button',{name:/^Node /})).toHaveLength(120)
    expect(screen.getByRole('button',{name:'Node record:n9999'})).toBeTruthy()
  })
  it('filters timeline rows and forwards selection to evidence',()=>{
    const select=vi.fn(), inspect=vi.fn()
    render(<Timeline nodes={incident.graph.nodes} selected="" select={select} inspect={inspect}/>)
    fireEvent.change(screen.getByRole('textbox',{name:'Filter events'}),{target:{value:'requested'}})
    expect(screen.queryByRole('button',{name:'dependency'})).toBeNull()
    fireEvent.click(screen.getByRole('button',{name:'mutation requested'}))
    fireEvent.click(screen.getByRole('button',{name:'Evidence'}))
    expect(select).toHaveBeenCalledWith(id)
    expect(inspect).toHaveBeenCalledWith(id)
  })
  it('keeps unverified mutations unknown and exposes only recorded stages',()=>{
    render(<Evidence incident={incident} selected={id} select={()=>{}} open={()=>{}}/>)
    expect(screen.getByText('Verification unknown')).toBeTruthy()
    expect(screen.queryByRole('button',{name:/^committed/i})).toBeNull()
    expect(screen.getByText(/Missing evidence/)).toBeTruthy()
  })
  it('sorts and filters real summary fields',()=>{
    expect(filterRuns([row], '0123','UNKNOWN','','recent')).toEqual([row])
    expect(filterRuns([row], '','incident.completed','','recent')).toEqual([])
  })
  it('displays dashboard loading and a safe API error',async()=>{
    let finish:(value:Response)=>void=()=>{}
    vi.stubGlobal('fetch',vi.fn(()=>new Promise(resolve=>{finish=resolve})))
    render(<Dashboard navigate={()=>{}}/>)
    expect(screen.getByRole('status').textContent).toContain('Loading')
    finish(new Response('sensitive body',{status:503}))
    const alert=await screen.findByRole('alert')
    expect(alert.textContent).not.toContain('sensitive body')
  })
  it('resolves deep links using the incident endpoint',async()=>{
    window.history.replaceState(null,'',`/incidents/${incident.runId}?view=evidence&selection=${encodeURIComponent(id)}`)
    vi.stubGlobal('fetch',vi.fn((url:string)=>Promise.resolve(url.endsWith('/session')
      ?new Response(null,{status:204}):new Response(JSON.stringify(incident),{status:200}))))
    render(<App/>)
    expect(await screen.findByRole('heading',{name:'Evidence explorer'})).toBeTruthy()
    expect(screen.getByRole('heading',{name:'Node details'})).toBeTruthy()
  })
})

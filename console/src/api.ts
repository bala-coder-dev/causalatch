export interface GraphNode {
  id: string
  kind: string
  source: string
  startNs: string
  endNs: string
  sequence?: number
  failed?: boolean
}

export interface Edge {
  id: string
  from: string
  to: string
  kind: string
  source: string
}

export interface Issue {
  code: string
  node?: string
  related?: string
}

export interface Stage {
  name: string
  evidence: string
  decision?: string
  failed?: boolean
  version?: number
  elapsedMs?: number
  deadlineMs?: number
}

export interface Mutation {
  request: string
  outcome: string
  stages: Stage[]
  verified: boolean
  missing: string[]
}

export interface Explanation {
  summary: string
  outcome: string
  complete: boolean
  confidence: string
  runtimeEvidence: string
  telemetryEvidence: string
  terminalEvidence?: string
  retries: string[]
  deadlineDecisions: Stage[]
  dependencies: Edge[]
  mutations: Mutation[]
  issues: Issue[]
}

export interface Incident {
  runId: string
  ticketVersion?: number
  graph: { nodes: GraphNode[]; edges: Edge[]; issues: Issue[] }
  explanation: Explanation
}

export interface RunList { runIds: string[]; next?: string; total?: number }
export interface RunSummary {
  runId: string
  summary: string
  outcome: string
  complete: boolean
  startNs: string
  endNs: string
  spans: number
  events: number
  verified: number
  rejected: number
  unknown: number
}

export const runPattern = /^[0-9a-f]{32}$/

export class RequestError extends Error {
  constructor(readonly status: number) {
    super(status === 401 ? 'Sign in to view investigation data.'
      : status === 404 ? 'This incident could not be found.'
      : status === 429 ? 'Too many attempts. Try again shortly.'
      : status === 422 ? 'This incident exceeds the server evidence limit.'
      : 'The investigation service is temporarily unavailable.')
  }
}

export async function api<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch('/api/v1' + path, { credentials: 'same-origin', cache: 'no-store', ...init })
  guard(response,path)
  if (response.status === 204) return undefined as T
  return response.json() as Promise<T>
}

function guard(response: Response, path: string) {
  if (response.status===401&&path!=='/session') window.dispatchEvent(new Event('console-session-ended'))
  if (!response.ok) throw new RequestError(response.status)
}

export function incidentLoader(id:string) {
  let etag: string | null = null
  let snapshot: Incident | undefined
  const path=`/incidents/${id}`
  return async (signal:AbortSignal):Promise<Incident>=>{
    const response=await fetch('/api/v1'+path,{credentials:'same-origin',cache:'no-store',signal,
      headers:etag?{'If-None-Match':etag}:undefined})
    if(response.status===304&&snapshot)return snapshot
    guard(response,path)
    snapshot=await response.json() as Incident
    etag=response.headers.get('ETag')
    return snapshot
  }
}

export function label(value: string) {
  return value.replace(/^incident\./, '').replace(/[_.-]+/g, ' ') || 'Uncataloged operation'
}

export function stamp(ns: string) {
  if (!ns || ns === '0') return 'Unavailable'
  return new Date(Number(BigInt(ns) / 1_000_000n)).toISOString().replace('T', ' ').replace('Z', ' UTC')
}

export function duration(start: string, end: string) {
  if (!start || !end || start === '0') return '—'
  const ns = BigInt(end) - BigInt(start)
  if (ns < 0n) return '—'
  if (ns === 0n) return 'Point event'
  const ms = Number(ns) / 1e6
  return ms >= 1000 ? `${(ms / 1000).toFixed(2)} s` : `${ms.toFixed(ms >= 10 ? 0 : 2)} ms`
}

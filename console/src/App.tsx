import { useEffect, useState } from 'react'
import { api, type RunList } from './api'

export function App() {
  const [runs, setRuns] = useState<RunList>()
  const [error, setError] = useState('')
  useEffect(() => {
    const controller = new AbortController()
    api<RunList>('/incidents', { signal: controller.signal })
      .then(setRuns).catch((e: Error) => { if (!controller.signal.aborted) setError(e.message) })
    return () => controller.abort()
  }, [])
  return <main><h1>CausaLatch</h1>{error ? <p role="alert">{error}</p> : runs
    ? <ul>{runs.runIds.map(id => <li key={id}>{id}</li>)}</ul>
    : <p role="status">Loading incidents…</p>}</main>
}

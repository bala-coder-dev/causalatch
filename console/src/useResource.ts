import { useCallback, useEffect, useState } from 'react'
import { RequestError } from './api'

export function useResource<T>(load: (signal: AbortSignal) => Promise<T>, interval = 0) {
  const [attempt, setAttempt] = useState(0)
  const refresh = useCallback(() => setAttempt(n => n + 1), [])
  const [value, setValue] = useState<{ load: typeof load; data?: T; error?: string; unauthorized?: boolean }>()
  useEffect(() => {
    const controller = new AbortController()
    let timer: ReturnType<typeof setTimeout>
    async function fetchNext() {
      try {
        const data = await load(controller.signal)
        if (!controller.signal.aborted) setValue({ load, data })
      } catch (e) {
        if (!controller.signal.aborted) {
          const unauthorized = e instanceof RequestError && e.status === 401
          setValue(previous => ({ load, data: !unauthorized && previous?.load === load ? previous.data : undefined,
            error: e instanceof RequestError ? e.message : 'Unable to load investigation data.', unauthorized }))
        }
      } finally {
        if (interval && !controller.signal.aborted) {
          const tick=()=>{
            if (document.visibilityState !== 'hidden') void fetchNext()
            else timer=setTimeout(tick,interval)
          }
          timer=setTimeout(tick,interval)
        }
      }
    }
    void fetchNext()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [load, interval, attempt])
  const current = value?.load === load ? value : undefined
  return { ...current, refresh }
}

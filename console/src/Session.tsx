import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from 'react'
import { Boxes, LockKeyhole } from 'lucide-react'
import { api, RequestError } from './api'

export function Session({ children }: { children: (signOut: () => void) => ReactNode }) {
  const [signedIn,setSignedIn]=useState<boolean|null>(null)
  const [username,setUsername]=useState('')
  const [password,setPassword]=useState('')
  const [error,setError]=useState('')
  const [busy,setBusy]=useState(false)
  const [check,setCheck]=useState(0)
  useEffect(()=>{
    const controller=new AbortController()
    api<void>('/session',{signal:controller.signal}).then(()=>setSignedIn(true)).catch(e=>{
      if(controller.signal.aborted)return
      if (!(e instanceof RequestError&&e.status===401))setError('The session service is unavailable.')
      setSignedIn(false)
    })
    const expired=()=>{setSignedIn(false);setError('Your session ended. Sign in again.')}
    window.addEventListener('console-session-ended',expired)
    return ()=>{controller.abort();window.removeEventListener('console-session-ended',expired)}
  },[check])
  async function submit(event:FormEvent) {
    event.preventDefault()
    if(busy)return
    setBusy(true);setError('')
    try{
      await api<void>('/session',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({username,password})})
      setSignedIn(true)
    } catch(e) {
      setError(e instanceof RequestError&&e.status===401?'Invalid username or password.':e instanceof RequestError?e.message:'Unable to sign in.')
    }finally{setBusy(false);setPassword('')}
  }
  const signOut=useCallback(()=>{
    void api<void>('/session',{method:'DELETE'}).then(()=>{setError('');setSignedIn(false)}).catch(()=>setError('Sign-out failed. Please retry.'))
  },[])
  if(signedIn===null)return <main className="auth-shell"><p role="status">Checking session…</p></main>
  if(signedIn)return <>{error&&<p className="notice bad" role="alert">{error}</p>}{children(signOut)}</>
  return <main className="auth-shell"><form onSubmit={submit} className="panel auth-card">
    <span className="mark"><Boxes size={24}/></span><h1>CausaLatch</h1><p>Sign in to the incident console.</p>
    <label htmlFor="console-username">Username</label>
    <input id="console-username" autoComplete="username" maxLength={64} required value={username} onChange={e=>setUsername(e.target.value)}/>
    <label htmlFor="console-password">Password</label>
    <input id="console-password" type="password" autoComplete="current-password" required value={password} onChange={e=>setPassword(e.target.value)}/>
    {error&&<p role="alert" className="notice bad">{error}</p>}
    <button className="button primary" disabled={busy}><LockKeyhole size={15}/>{busy?'Signing in…':'Sign in'}</button>
    <button type="button" className="text-button" onClick={()=>{setError('');setCheck(n=>n+1)}}>Check session</button>
  </form></main>
}

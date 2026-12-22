import { useEffect, useState, type FormEvent } from 'react'
import { Activity, Boxes, ChevronRight, LogOut, Search, ShieldCheck } from 'lucide-react'
import { Investigation } from './Investigation'
import { Dashboard } from './Dashboard'
import { Session } from './Session'
import { runPattern } from './api'

export function useLocation() {
  const [location, setLocation] = useState(window.location.pathname + window.location.search)
  useEffect(() => {
    const change = () => setLocation(window.location.pathname + window.location.search)
    window.addEventListener('popstate',change)
    return () => window.removeEventListener('popstate',change)
  }, [])
  function navigate(path: string, replace = false) {
    if (replace) window.history.replaceState(null,'',path)
    else window.history.pushState(null,'',path)
    setLocation(path)
  }
  return { location, navigate }
}

export function App() { return <Session>{signOut=><Console signOut={signOut}/>}</Session> }

function Console({ signOut }: {signOut:()=>void}) {
  const { location, navigate } = useLocation()
  const [run, setRun] = useState('')
  const [error, setError] = useState('')
  function search(e: FormEvent) {
    e.preventDefault()
    const id=run.trim().toLowerCase()
    if (!runPattern.test(id)) {setError('Enter a 32-character run ID.'); return}
    setError('')
    navigate(`/incidents/${id}`)
  }
  const active=location.split('?')[0].match(/^\/incidents\/([0-9a-f]{32})$/)?.[1]
  return <div className="shell">
    <aside className="rail">
      <a className="brand" href="/" onClick={e=>{e.preventDefault();navigate('/')}}><span className="mark"><Boxes size={20}/></span><strong>CausaLatch</strong></a>
      <nav aria-label="Main"><button onClick={()=>navigate('/')} className="nav-active"><Activity size={18}/><span>Incidents</span></button></nav>
      <div className="rail-footer"><ShieldCheck size={17}/><span>Read-only investigation</span></div>
    </aside>
    <div className="shell-content">
      <header className="topbar">
        <div className="crumb">Workspace <ChevronRight size={14}/> <strong>Incidents</strong>{active && <><ChevronRight size={14}/><span className="mono">{active.slice(0,8)}</span></>}</div>
        <div className="header-actions"><form onSubmit={search} className="global-search">
          <Search size={15}/><input aria-label="Go to run ID" placeholder="Go to run ID" value={run} onChange={e=>setRun(e.target.value)}/>
          <button className="key" aria-label="Open run">↵</button>
        </form><button className="icon-button" onClick={signOut} aria-label="Sign out"><LogOut size={16}/></button></div>
      </header>
      <main>{error&&<p role="alert" className="notice warn">{error}</p>}
        {active ? <Investigation key={active} id={active} location={location} navigate={navigate}/> : <Dashboard navigate={navigate}/>}
      </main>
    </div>
  </div>
}

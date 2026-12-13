import { useCallback, useEffect, useState } from 'react'
import { get, post, setCsrf, type User } from './api'
import { Link, MeContext, navigate, usePath, can } from './ui'
import { Setup, Login } from './pages/Auth'
import { Dashboard } from './pages/Dashboard'
import { Tenants } from './pages/Tenants'
import { Repos } from './pages/Repos'
import { Resources } from './pages/Resources'
import { Policies } from './pages/Policies'
import { Jobs, JobDetail } from './pages/Jobs'
import { Backups } from './pages/Backups'
import { Settings } from './pages/Settings'
import { RestoreReview } from './pages/RestoreReview'

type Boot = { state: 'loading' } | { state: 'setup' } | { state: 'login' } | { state: 'in'; user: User }

const nav: { to: string; label: string; min?: 'admin' }[] = [
  { to: '/', label: 'Dashboard' },
  { to: '/jobs', label: 'Jobs' },
  { to: '/backups', label: 'Backups' },
  { to: '/policies', label: 'Policies' },
  { to: '/resources', label: 'Resources' },
  { to: '/tenants', label: 'Tenants' },
  { to: '/repos', label: 'Repositories' },
  { to: '/settings', label: 'Settings' },
]

export function App() {
  const [boot, setBoot] = useState<Boot>({ state: 'loading' })
  const [version, setVersion] = useState('')
  const path = usePath()

  const load = useCallback(async () => {
    try {
      const s = await get<{ needsSetup: boolean; version: string }>('/setup/status')
      setVersion(s.version)
      if (s.needsSetup) return setBoot({ state: 'setup' })
      const me = await get<{ user: User; csrf: string }>('/auth/me')
      setCsrf(me.csrf)
      setBoot({ state: 'in', user: me.user })
    } catch {
      setBoot({ state: 'login' })
    }
  }, [])

  useEffect(() => {
    load()
    const out = () => setBoot({ state: 'login' })
    window.addEventListener('librearca:signed-out', out)
    return () => window.removeEventListener('librearca:signed-out', out)
  }, [load])

  if (boot.state === 'loading') return <div className="center muted">Loading…</div>
  if (boot.state === 'setup') return <Setup onDone={load} />
  if (boot.state === 'login') return <Login onDone={load} />

  const user = boot.user
  const p = path.split('?')[0]

  let page
  if (p === '/' || p === '') page = <Dashboard />
  else if (p === '/jobs') page = <Jobs />
  else if (p.startsWith('/jobs/')) page = <JobDetail id={Number(p.split('/')[2])} />
  else if (p === '/backups') page = <Backups />
  else if (p === '/policies') page = <Policies />
  else if (p === '/resources') page = <Resources />
  else if (p === '/tenants') page = <Tenants />
  else if (p === '/repos') page = <Repos />
  else if (p.startsWith('/settings')) page = <Settings />
  else if (p === '/restore') page = <RestoreReview />
  else page = <div className="page"><h1>Not found</h1><Link to="/">Back to the dashboard</Link></div>

  return (
    <MeContext.Provider value={{ user, reload: load }}>
      <div className="shell">
        <aside className="side">
          <div className="brand">
            <span className="logo">▣</span> LibreArca
          </div>
          <nav>
            {nav
              .filter((n) => !n.min || can(user, n.min))
              .map((n) => (
                <Link key={n.to} to={n.to} className={(n.to === '/' ? p === '/' : p.startsWith(n.to)) ? 'active' : ''}>
                  {n.label}
                </Link>
              ))}
          </nav>
          <div className="side-foot">
            <div className="muted small">
              {user.username} · {user.role}
            </div>
            <button
              className="ghost small"
              onClick={async () => {
                await post('/auth/logout').catch(() => {})
                navigate('/')
                setBoot({ state: 'login' })
              }}
            >
              Sign out
            </button>
            <div className="muted small">v{version}</div>
          </div>
        </aside>
        <main className="main">{page}</main>
      </div>
    </MeContext.Provider>
  )
}

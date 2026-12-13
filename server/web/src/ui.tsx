import { createContext, useCallback, useContext, useEffect, useState, type ReactNode } from 'react'
import type { User } from './api'

// ---- tiny router (history API; the server falls back to index.html) ----

export function usePath(): string {
  const [p, setP] = useState(window.location.pathname + window.location.search)
  useEffect(() => {
    const on = () => setP(window.location.pathname + window.location.search)
    window.addEventListener('popstate', on)
    window.addEventListener('librearca:nav', on)
    return () => {
      window.removeEventListener('popstate', on)
      window.removeEventListener('librearca:nav', on)
    }
  }, [])
  return p
}

export function navigate(to: string) {
  window.history.pushState(null, '', to)
  window.dispatchEvent(new Event('librearca:nav'))
  window.scrollTo(0, 0)
}

export function Link({ to, children, className }: { to: string; children: ReactNode; className?: string }) {
  return (
    <a
      href={to}
      className={className}
      onClick={(e) => {
        if (e.metaKey || e.ctrlKey || e.button !== 0) return
        e.preventDefault()
        navigate(to)
      }}
    >
      {children}
    </a>
  )
}

export function query(name: string): string {
  return new URLSearchParams(window.location.search).get(name) || ''
}

// ---- session ----

export const MeContext = createContext<{ user: User | null; reload: () => void }>({ user: null, reload: () => {} })
export const useMe = () => useContext(MeContext)

const rank = { viewer: 0, operator: 1, admin: 2 }
export function can(user: User | null, min: 'viewer' | 'operator' | 'admin') {
  return !!user && rank[user.role] >= rank[min]
}

// ---- data loading ----

export function useLoad<T>(fn: () => Promise<T>, deps: unknown[] = [], pollMs = 0) {
  const [data, setData] = useState<T | null>(null)
  const [error, setError] = useState('')
  const [n, setN] = useState(0)
  const reload = useCallback(() => setN((x) => x + 1), [])

  useEffect(() => {
    let live = true
    const run = () =>
      fn()
        .then((d) => live && (setData(d), setError('')))
        .catch((e) => live && setError(e.message))
    run()
    const t = pollMs ? setInterval(run, pollMs) : undefined
    return () => {
      live = false
      if (t) clearInterval(t)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, n])

  return { data, error, reload, setData }
}

// ---- toasts ----

type Toast = { id: number; kind: 'ok' | 'err'; text: string }
const ToastCtx = createContext<(kind: 'ok' | 'err', text: string) => void>(() => {})
export const useToast = () => useContext(ToastCtx)

export function ToastHost({ children }: { children: ReactNode }) {
  const [list, setList] = useState<Toast[]>([])
  const push = useCallback((kind: 'ok' | 'err', text: string) => {
    const id = Date.now() + Math.random()
    setList((l) => [...l, { id, kind, text }])
    setTimeout(() => setList((l) => l.filter((t) => t.id !== id)), kind === 'err' ? 9000 : 4000)
  }, [])
  return (
    <ToastCtx.Provider value={push}>
      {children}
      <div className="toasts">
        {list.map((t) => (
          <div key={t.id} className={'toast ' + t.kind} onClick={() => setList((l) => l.filter((x) => x.id !== t.id))}>
            {t.text}
          </div>
        ))}
      </div>
    </ToastCtx.Provider>
  )
}

// run wraps an action with a busy flag and error toast.
export function useAction() {
  const toast = useToast()
  const [busy, setBusy] = useState(false)
  const run = async (fn: () => Promise<unknown>, ok?: string) => {
    setBusy(true)
    try {
      await fn()
      if (ok) toast('ok', ok)
      return true
    } catch (e: any) {
      toast('err', e.message || String(e))
      return false
    } finally {
      setBusy(false)
    }
  }
  return { busy, run }
}

// ---- small components ----

export function Page({ title, actions, children }: { title: string; actions?: ReactNode; children: ReactNode }) {
  useEffect(() => {
    document.title = title + ' · LibreArca'
  }, [title])
  return (
    <div className="page">
      <div className="page-head">
        <h1>{title}</h1>
        <div className="actions">{actions}</div>
      </div>
      {children}
    </div>
  )
}

export function Card({ title, actions, children }: { title?: ReactNode; actions?: ReactNode; children: ReactNode }) {
  return (
    <section className="card">
      {(title || actions) && (
        <div className="card-head">
          <h2>{title}</h2>
          <div className="actions">{actions}</div>
        </div>
      )}
      {children}
    </section>
  )
}

export function Badge({ state }: { state: string }) {
  const cls =
    {
      succeeded: 'green', ok: 'green', green: 'green', connected: 'green',
      running: 'blue', queued: 'grey', new: 'grey',
      failed: 'red', error: 'red', red: 'red', interrupted: 'yellow', cancelled: 'grey',
      yellow: 'yellow', partial: 'yellow', archive: 'grey',
    }[state] || 'grey'
  return <span className={'badge ' + cls}>{state}</span>
}

export function Field({ label, hint, children }: { label: string; hint?: ReactNode; children: ReactNode }) {
  return (
    <label className="field">
      <span className="label">{label}</span>
      {children}
      {hint && <span className="hint">{hint}</span>}
    </label>
  )
}

export function Modal({ title, onClose, children }: { title: string; onClose: () => void; children: ReactNode }) {
  useEffect(() => {
    const k = (e: KeyboardEvent) => e.key === 'Escape' && onClose()
    window.addEventListener('keydown', k)
    return () => window.removeEventListener('keydown', k)
  }, [onClose])
  return (
    <div className="modal-bg" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="modal" role="dialog" aria-label={title}>
        <div className="card-head">
          <h2>{title}</h2>
          <button className="ghost" onClick={onClose} aria-label="Close">
            ✕
          </button>
        </div>
        {children}
      </div>
    </div>
  )
}

// Confirm asks the user to type a word before a destructive action.
export function Confirm({
  title, text, word, onConfirm, onClose, busy,
}: { title: string; text: ReactNode; word: string; onConfirm: () => void; onClose: () => void; busy?: boolean }) {
  const [v, setV] = useState('')
  return (
    <Modal title={title} onClose={onClose}>
      <div className="stack">
        <div>{text}</div>
        <Field label={`Type ${word} to confirm`}>
          <input value={v} onChange={(e) => setV(e.target.value)} autoFocus />
        </Field>
        <div className="row end">
          <button className="ghost" onClick={onClose}>Cancel</button>
          <button className="danger" disabled={v !== word || busy} onClick={onConfirm}>{title}</button>
        </div>
      </div>
    </Modal>
  )
}

export function ErrorBox({ error }: { error: string }) {
  if (!error) return null
  return <div className="error-box">{error}</div>
}

export function Empty({ children }: { children: ReactNode }) {
  return <div className="empty">{children}</div>
}

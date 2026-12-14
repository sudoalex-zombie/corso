// Thin API client. The CSRF token comes back on every signed-in response.
let csrf = ''

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

export async function api<T = any>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {}
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  if (method !== 'GET' && csrf) headers['X-CSRF-Token'] = csrf

  const res = await fetch('/api/v1' + path, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
    credentials: 'same-origin',
  })

  const t = res.headers.get('X-CSRF-Token')
  if (t) csrf = t

  const text = await res.text()
  let data: any = null
  try {
    data = text ? JSON.parse(text) : null
  } catch {
    data = text
  }

  if (!res.ok) {
    if (res.status === 401 && !path.startsWith('/auth/login') && !path.startsWith('/setup')) {
      window.dispatchEvent(new Event('librearca:signed-out'))
    }
    throw new ApiError(res.status, (data && data.error) || res.statusText)
  }
  return data as T
}

export const get = <T = any>(p: string) => api<T>('GET', p)
export const post = <T = any>(p: string, b?: unknown) => api<T>('POST', p, b ?? {})
export const put = <T = any>(p: string, b?: unknown) => api<T>('PUT', p, b ?? {})
export const del = <T = any>(p: string) => api<T>('DELETE', p)

export function setCsrf(t: string) {
  csrf = t
}

// download posts (or gets) and saves the response as a file.
export async function download(method: string, path: string, body?: unknown) {
  const headers: Record<string, string> = { 'Content-Type': 'application/json' }
  if (method !== 'GET' && csrf) headers['X-CSRF-Token'] = csrf
  const res = await fetch('/api/v1' + path, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!res.ok) {
    let msg = res.statusText
    try {
      msg = (await res.json()).error
    } catch {
      /* not json */
    }
    throw new ApiError(res.status, msg)
  }
  const cd = res.headers.get('Content-Disposition') || ''
  const m = /filename="([^"]+)"/.exec(cd)
  const blob = await res.blob()
  const a = document.createElement('a')
  a.href = URL.createObjectURL(blob)
  a.download = m ? m[1] : 'download'
  a.click()
  setTimeout(() => URL.revokeObjectURL(a.href), 5000)
}

// ---- types (mirror the Go JSON) ----

export interface User { id: number; username: string; role: 'admin' | 'operator' | 'viewer'; createdAt: string }

export interface Tenant {
  id: number; name: string; azureTenantId: string; clientId: string
  secretSetAt: string; secretExpires: string; createdAt: string
  secretSet: boolean; secretHint: string; hasPrevSecret: boolean
  daysToExpiry: number | null; resourceCounts: Record<string, number>
}

export interface Repo {
  id: number; tenantId: number; name: string; kind: 's3' | 'filesystem'
  endpoint: string; bucket: string; prefix: string; region: string
  disableTls: boolean; skipVerify: boolean; path: string
  corsoRepoId: string; maintUser: string; maintHost: string
  archive: boolean; status: string; statusDetail: string; createdAt: string
  accessKeyHint: string; secretKeySet: boolean; passphraseSet: boolean
  backupCount: number; backupBytes: number; lastMaintained: string
}

export interface Resource {
  id: number; tenantId: number; kind: string; graphId: string; name: string
  email: string; url: string; lastSeen: string; excluded: boolean; gone: boolean
}

export interface Policy {
  id: number; name: string; repoId: number; service: string; dataTypes: string
  mode: 'all' | 'list'; resourceIds: string; schedule: string; enabled: boolean
  createdAt: string; nextRun?: string; lastRun?: string; lastState?: string; resourceCount?: number
}

export interface Job {
  id: number; kind: string; policyId: number | null; repoId: number | null
  tenantId: number | null; resourceId: number | null; label: string; trigger: string
  state: string; queuedAt: string; startedAt: string; finishedAt: string
  exitCode: number | null; backupId: string; items: number; bytes: number
  errors: number; skipped: number; summary: string; debug: boolean; pinned: boolean
}

export interface Backup {
  repoId: number; backupId: string; service: string; resource: string
  startedAt: string; status: string; bytes: number; items: number; errors: number
}

export interface HealthItem { level: 'green' | 'yellow' | 'red'; what: string; detail: string; link?: string }
export interface Health { status: 'green' | 'yellow' | 'red'; items: HealthItem[] | null }

export interface TestMode { enabled: boolean; allowlist: number[]; restoreTargets: number[]; blackout: string }

// ---- formatting ----

export function bytes(n: number): string {
  if (!n) return '0 B'
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let i = 0
  let v = n
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(v < 10 && i > 0 ? 2 : v < 100 && i > 0 ? 1 : 0)} ${u[i]}`
}

export function when(s?: string): string {
  if (!s) return ''
  const d = new Date(s)
  if (isNaN(d.getTime())) return s
  return d.toLocaleString()
}

export function ago(s?: string): string {
  if (!s) return 'never'
  const d = (Date.now() - new Date(s).getTime()) / 1000
  if (d < 0) {
    const f = -d
    if (f < 3600) return `in ${Math.round(f / 60)} min`
    if (f < 86400 * 2) return `in ${Math.round(f / 3600)} h`
    return `in ${Math.round(f / 86400)} days`
  }
  if (d < 90) return 'just now'
  if (d < 3600) return `${Math.round(d / 60)} min ago`
  if (d < 86400 * 2) return `${Math.round(d / 3600)} h ago`
  return `${Math.round(d / 86400)} days ago`
}

export function duration(a?: string, b?: string): string {
  if (!a) return ''
  const s = ((b ? new Date(b) : new Date()).getTime() - new Date(a).getTime()) / 1000
  if (s < 60) return `${Math.round(s)}s`
  if (s < 3600) return `${Math.floor(s / 60)}m ${Math.round(s % 60)}s`
  return `${Math.floor(s / 3600)}h ${Math.round((s % 3600) / 60)}m`
}

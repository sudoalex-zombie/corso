import { useState } from 'react'
import { del, get, post, put, ago, type Policy, type Repo, type Resource } from '../api'
import { Badge, Confirm, Empty, ErrorBox, Field, Link, Modal, Page, can, navigate, useAction, useLoad, useMe } from '../ui'

export const services: Record<string, { label: string; kind: string; data: string[] }> = {
  exchange: { label: 'Exchange mail, calendars, contacts', kind: 'user', data: ['email', 'contacts', 'events'] },
  onedrive: { label: 'OneDrive files', kind: 'user', data: [] },
  sharepoint: { label: 'SharePoint sites', kind: 'site', data: ['libraries', 'lists', 'pages'] },
  groups: { label: 'Groups and Teams (channels, messages, files)', kind: 'group', data: ['libraries', 'messages', 'conversations'] },
}

const presets = [
  { label: 'Every night at 1:00', cron: '0 1 * * *' },
  { label: 'Every night at 22:00', cron: '0 22 * * *' },
  { label: 'Every 6 hours', cron: '0 */6 * * *' },
  { label: 'Weekdays at 20:00', cron: '0 20 * * 1-5' },
  { label: 'Sundays at 2:00', cron: '0 2 * * 0' },
  { label: 'Manual only', cron: '' },
]

export function Policies() {
  const { user } = useMe()
  const { data, error, reload } = useLoad(() => get<Policy[]>('/policies'), [], 15000)
  const { data: repos } = useLoad(() => get<Repo[]>('/repos'))
  const [edit, setEdit] = useState<Policy | 'new' | null>(null)
  const [remove, setRemove] = useState<Policy | null>(null)
  const { busy, run } = useAction()

  return (
    <Page title="Policies" actions={can(user, 'admin') && <button className="primary" onClick={() => setEdit('new')}>Add policy</button>}>
      <p className="muted">
        A policy says what to back up, where to, and when. Each resource runs as its own job, so one failure doesn't stop the rest.
      </p>
      <ErrorBox error={error} />
      {data && data.length === 0 && <Empty>No policies yet.</Empty>}
      {data && data.length > 0 && (
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>What</th>
              <th>Repository</th>
              <th>Schedule</th>
              <th>Last run</th>
              <th>Next run</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {data.map((p) => (
              <tr key={p.id} className={p.enabled ? '' : 'dim'}>
                <td>
                  <Link to={`/jobs?policy=${p.id}`}>{p.name}</Link>
                  {!p.enabled && <span className="muted small"> (disabled)</span>}
                </td>
                <td>
                  {services[p.service]?.label || p.service}
                  <div className="muted small">
                    {p.mode === 'all' ? 'all' : 'selected'} · {p.resourceCount ?? 0} resources{p.dataTypes ? ' · ' + p.dataTypes : ''}
                  </div>
                </td>
                <td>{repos?.find((r) => r.id === p.repoId)?.name || p.repoId}</td>
                <td><code>{p.schedule || 'manual'}</code></td>
                <td>
                  {p.lastState && <Badge state={p.lastState} />} <span className="small muted">{ago(p.lastRun)}</span>
                </td>
                <td className="small">{p.nextRun ? ago(p.nextRun) : ''}</td>
                <td className="nowrap">
                  {can(user, 'operator') && (
                    <button
                      disabled={busy}
                      onClick={() =>
                        run(async () => {
                          const r = await post(`/policies/${p.id}/run`, {})
                          navigate(r.jobIds?.length === 1 ? `/jobs/${r.jobIds[0]}` : `/jobs?policy=${p.id}`)
                        }, 'Queued')
                      }
                    >
                      Run now
                    </button>
                  )}
                  {can(user, 'admin') && <button onClick={() => setEdit(p)}>Edit</button>}
                  {can(user, 'admin') && <button className="ghost danger-text" onClick={() => setRemove(p)}>Delete</button>}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {edit && repos && <PolicyForm policy={edit === 'new' ? null : edit} repos={repos} onClose={() => setEdit(null)} onSaved={() => (setEdit(null), reload())} />}
      {remove && (
        <Confirm
          title="Delete policy"
          word={remove.name}
          busy={busy}
          text="Existing backups stay in the repository."
          onClose={() => setRemove(null)}
          onConfirm={() => run(() => del(`/policies/${remove.id}`), 'Policy deleted').then((ok) => ok && (setRemove(null), reload()))}
        />
      )}
    </Page>
  )
}

function PolicyForm({ policy, repos, onClose, onSaved }: { policy: Policy | null; repos: Repo[]; onClose: () => void; onSaved: () => void }) {
  const usable = repos.filter((r) => !r.archive)
  const [f, setF] = useState({
    name: policy?.name || '',
    repoId: policy?.repoId || usable[0]?.id || 0,
    service: policy?.service || 'exchange',
    dataTypes: policy?.dataTypes || '',
    mode: policy?.mode || 'list',
    schedule: policy?.schedule ?? '0 1 * * *',
    enabled: policy?.enabled ?? true,
  })
  const [picked, setPicked] = useState<number[]>(() => {
    try {
      return JSON.parse(policy?.resourceIds || '[]')
    } catch {
      return []
    }
  })
  const [q, setQ] = useState('')
  const repo = repos.find((r) => r.id === f.repoId)
  const kind = services[f.service].kind
  const { data: resources } = useLoad(
    () => (repo ? get<Resource[]>(`/tenants/${repo.tenantId}/resources?kind=${kind}`) : Promise.resolve([])),
    [repo?.tenantId, kind],
  )
  const { busy, run } = useAction()
  const set = (k: string, v: any) => setF({ ...f, [k]: v })
  const types = f.dataTypes ? f.dataTypes.split(',') : []
  // Empty dataTypes means every data type.
  const allTypes = services[f.service].data
  const toggleType = (t: string) => {
    const cur = types.length ? types : allTypes
    const next = cur.includes(t) ? cur.filter((x) => x !== t) : [...cur, t]
    set('dataTypes', next.length === allTypes.length || next.length === 0 ? '' : next.join(','))
  }

  const shown = (resources || []).filter(
    (r) => !q || r.name.toLowerCase().includes(q.toLowerCase()) || (r.email || r.url).toLowerCase().includes(q.toLowerCase()),
  )

  return (
    <Modal title={policy ? `Edit ${policy.name}` : 'Add policy'} onClose={onClose}>
      <div className="stack">
        {usable.length === 0 && <div className="error-box">Add a repository first (an archive repository can't take new backups).</div>}
        <div className="row">
          <Field label="Name"><input value={f.name} onChange={(e) => set('name', e.target.value)} /></Field>
          <Field label="Repository">
            <select value={f.repoId} onChange={(e) => set('repoId', Number(e.target.value))}>
              {usable.map((r) => <option key={r.id} value={r.id}>{r.name}</option>)}
            </select>
          </Field>
        </div>
        <Field label="What to back up">
          <select value={f.service} onChange={(e) => setF({ ...f, service: e.target.value, dataTypes: '' })}>
            {Object.entries(services).map(([k, s]) => <option key={k} value={k}>{s.label}</option>)}
          </select>
        </Field>
        {services[f.service].data.length > 0 && (
          <div className="row">
            <span className="label">Data</span>
            {services[f.service].data.map((t) => (
              <label key={t} className="check">
                <input type="checkbox" checked={types.length === 0 || types.includes(t)} onChange={() => toggleType(t)} /> {t}
              </label>
            ))}
          </div>
        )}
        <div className="row">
          <label className="check"><input type="radio" checked={f.mode === 'all'} onChange={() => set('mode', 'all')} /> Everyone (new users and sites are picked up automatically)</label>
          <label className="check"><input type="radio" checked={f.mode === 'list'} onChange={() => set('mode', 'list')} /> Only the ones I pick</label>
        </div>
        {f.mode === 'list' && (
          <div className="picker">
            <input placeholder="Search" value={q} onChange={(e) => setQ(e.target.value)} />
            <div className="picker-list">
              {shown.length === 0 && <div className="muted small">Nothing discovered yet for this tenant. Run discovery on the Tenants page.</div>}
              {shown.map((r) => (
                <label key={r.id} className="check">
                  <input
                    type="checkbox"
                    checked={picked.includes(r.id)}
                    onChange={(e) => setPicked(e.target.checked ? [...picked, r.id] : picked.filter((x) => x !== r.id))}
                  />
                  {r.name} <span className="muted small">{r.email || r.url}</span>
                </label>
              ))}
            </div>
            <div className="muted small">{picked.length} picked</div>
          </div>
        )}
        <Field label="Schedule" hint="Cron format, server local time: minute hour day month weekday.">
          <div className="row">
            <select value={presets.find((p) => p.cron === f.schedule)?.cron ?? 'custom'} onChange={(e) => e.target.value !== 'custom' && set('schedule', e.target.value)}>
              {presets.map((p) => <option key={p.label} value={p.cron}>{p.label}</option>)}
              <option value="custom">Custom</option>
            </select>
            <input value={f.schedule} onChange={(e) => set('schedule', e.target.value)} placeholder="manual" />
          </div>
        </Field>
        <label className="check"><input type="checkbox" checked={f.enabled} onChange={(e) => set('enabled', e.target.checked)} /> Enabled</label>
        <div className="row end">
          <button
            className="primary"
            disabled={busy}
            onClick={() => {
              const body = { ...f, resourceIds: JSON.stringify(f.mode === 'list' ? picked : []) }
              run(() => (policy ? put(`/policies/${policy.id}`, body) : post('/policies', body)), 'Policy saved').then((ok) => ok && onSaved())
            }}
          >
            Save
          </button>
        </div>
      </div>
    </Modal>
  )
}

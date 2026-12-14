import { useState } from 'react'
import { get, put, ago, type Resource, type Tenant } from '../api'
import { Empty, ErrorBox, Page, can, query, useAction, useLoad, useMe } from '../ui'

export function Resources() {
  const { user } = useMe()
  const { data: tenants } = useLoad(() => get<Tenant[]>('/tenants'))
  const [tenant, setTenant] = useState<number>(Number(query('tenant')) || 0)
  const [kind, setKind] = useState('')
  const [q, setQ] = useState('')
  const tid = tenant || tenants?.[0]?.id || 0
  const { data, error, reload } = useLoad(
    () => (tid ? get<Resource[]>(`/tenants/${tid}/resources?kind=${kind}&q=${encodeURIComponent(q)}`) : Promise.resolve([])),
    [tid, kind, q],
  )
  const { busy, run } = useAction()

  return (
    <Page title="Resources">
      <p className="muted">Users, SharePoint sites and Microsoft 365 groups (Teams) found by discovery. Excluded resources are skipped by "all" policies.</p>
      <div className="row filters">
        <select value={tid} onChange={(e) => setTenant(Number(e.target.value))}>
          {tenants?.map((t) => <option key={t.id} value={t.id}>{t.name}</option>)}
        </select>
        <select value={kind} onChange={(e) => setKind(e.target.value)}>
          <option value="">All kinds</option>
          <option value="user">Users (mail, OneDrive)</option>
          <option value="site">SharePoint sites</option>
          <option value="group">Groups and Teams</option>
        </select>
        <input placeholder="Search name or email" value={q} onChange={(e) => setQ(e.target.value)} />
      </div>
      <ErrorBox error={error} />
      {data && data.length === 0 && <Empty>Nothing found. Run discovery from the Tenants page.</Empty>}
      {data && data.length > 0 && (
        <table>
          <thead>
            <tr>
              <th>ID</th>
              <th>Name</th>
              <th>Kind</th>
              <th>Email or URL</th>
              <th>Last seen</th>
              <th>Included</th>
            </tr>
          </thead>
          <tbody>
            {data.map((r) => (
              <tr key={r.id} className={r.excluded || r.gone ? 'dim' : ''}>
                <td className="muted">{r.id}</td>
                <td>{r.name}{r.gone && <span className="badge grey" title="Discovery no longer finds this account; it is not backed up"> gone</span>}</td>
                <td>{r.kind}</td>
                <td className="small">{r.email || r.url}</td>
                <td className="small muted">{ago(r.lastSeen)}</td>
                <td>
                  <input
                    type="checkbox"
                    checked={!r.excluded}
                    disabled={busy || !can(user, 'operator')}
                    onChange={(e) => run(() => put(`/resources/${r.id}`, { excluded: !e.target.checked })).then(reload)}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </Page>
  )
}

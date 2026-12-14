import { useState } from 'react'
import { del, get, post, put, when, type Tenant } from '../api'
import { Badge, Card, Confirm, Empty, ErrorBox, Field, Link, Modal, Page, can, useAction, useLoad, useMe } from '../ui'

export function Tenants() {
  const { user } = useMe()
  const { data, error, reload } = useLoad(() => get<Tenant[]>('/tenants'))
  const [edit, setEdit] = useState<Tenant | 'new' | null>(null)
  const [remove, setRemove] = useState<Tenant | null>(null)
  const { busy, run } = useAction()

  return (
    <Page title="Tenants" actions={can(user, 'admin') && <button className="primary" onClick={() => setEdit('new')}>Add tenant</button>}>
      <p className="muted">
        A tenant is one Microsoft 365 organization and the Entra app registration LibreArca signs in with. The client secret is
        stored encrypted and is never shown again after saving.
      </p>
      <ErrorBox error={error} />
      {data && data.length === 0 && <Empty>No tenants yet.</Empty>}
      {data?.map((t) => (
        <Card
          key={t.id}
          title={t.name}
          actions={
            <>
              {can(user, 'operator') && (
                <button disabled={busy} onClick={() => run(() => post(`/tenants/${t.id}/discover`), 'Discovery queued. Check Jobs for progress.')}>
                  Discover users and sites
                </button>
              )}
              {can(user, 'admin') && <button onClick={() => setEdit(t)}>Edit or rotate secret</button>}
              {can(user, 'admin') && <button className="ghost danger-text" onClick={() => setRemove(t)}>Delete</button>}
            </>
          }
        >
          <dl className="grid2">
            <dt>Tenant ID</dt>
            <dd><code>{t.azureTenantId}</code></dd>
            <dt>App (client) ID</dt>
            <dd><code>{t.clientId}</code></dd>
            <dt>Client secret</dt>
            <dd>
              {t.secretSet ? <code>{t.secretHint}</code> : <Badge state="error" />} set {when(t.secretSetAt)}
              {t.hasPrevSecret && <span className="muted"> · previous secret kept until the next successful backup</span>}
            </dd>
            <dt>Secret expires</dt>
            <dd>
              {t.secretExpires || <span className="muted">not set (add the date from Entra so you get reminders)</span>}
              {t.daysToExpiry != null && (
                <span className={t.daysToExpiry < 0 ? 'bad' : t.daysToExpiry <= 30 ? 'warn' : 'muted'}>
                  {' '}
                  ({t.daysToExpiry < 0 ? 'expired' : `${t.daysToExpiry} days left`})
                </span>
              )}
            </dd>
            <dt>Discovered</dt>
            <dd>
              {Object.keys(t.resourceCounts || {}).length === 0 ? (
                <span className="muted">nothing yet: run discovery</span>
              ) : (
                <Link to={`/resources?tenant=${t.id}`}>
                  {Object.entries(t.resourceCounts).map(([k, n]) => `${n} ${k}s`).join(', ')}
                </Link>
              )}
            </dd>
          </dl>
        </Card>
      ))}
      {edit && <TenantForm tenant={edit === 'new' ? null : edit} onClose={() => setEdit(null)} onSaved={() => (setEdit(null), reload())} />}
      {remove && (
        <Confirm
          title="Delete tenant"
          word={remove.name}
          busy={busy}
          text={<>This removes the tenant and its discovered resources from LibreArca. Backups already in a repository are not touched.</>}
          onClose={() => setRemove(null)}
          onConfirm={() => run(() => del(`/tenants/${remove.id}`), 'Tenant deleted').then((ok) => ok && (setRemove(null), reload()))}
        />
      )}
    </Page>
  )
}

function TenantForm({ tenant, onClose, onSaved }: { tenant: Tenant | null; onClose: () => void; onSaved: () => void }) {
  const [f, setF] = useState({
    name: tenant?.name || '',
    azureTenantId: tenant?.azureTenantId || '',
    clientId: tenant?.clientId || '',
    clientSecret: '',
    secretExpires: tenant?.secretExpires || '',
    rotate: true,
  })
  const [test, setTest] = useState<any>(null)
  const { busy, run } = useAction()
  const set = (k: string, v: any) => setF({ ...f, [k]: v })
  const { data: perms } = useLoad(() => get<{ required: string[]; teams: string[]; restore: string[] }>('/permissions'))

  return (
    <Modal title={tenant ? `Edit ${tenant.name}` : 'Add tenant'} onClose={onClose}>
      <div className="stack">
        <Field label="Display name">
          <input value={f.name} onChange={(e) => set('name', e.target.value)} />
        </Field>
        <Field label="Directory (tenant) ID">
          <input value={f.azureTenantId} onChange={(e) => set('azureTenantId', e.target.value)} />
        </Field>
        <Field label="Application (client) ID">
          <input value={f.clientId} onChange={(e) => set('clientId', e.target.value)} />
        </Field>
        <Field
          label={tenant ? 'New client secret (leave empty to keep the current one)' : 'Client secret value'}
          hint="Paste the secret Value, not the Secret ID."
        >
          <input type="password" value={f.clientSecret} onChange={(e) => set('clientSecret', e.target.value)} autoComplete="off" />
        </Field>
        {tenant && f.clientSecret && (
          <label className="check">
            <input type="checkbox" checked={f.rotate} onChange={(e) => set('rotate', e.target.checked)} />
            Keep the old secret as a fallback until the new one has worked once
          </label>
        )}
        <Field label="Secret expires on" hint="Shown in Entra next to the secret. LibreArca reminds you 30 days before.">
          <input type="date" value={f.secretExpires} onChange={(e) => set('secretExpires', e.target.value)} />
        </Field>

        {test && (
          <div className={test.ok ? 'ok-box' : 'error-box'}>
            <div>{test.message}</div>
            {test.missingRoles?.length > 0 && <div>Missing for backups: {test.missingRoles.join(', ')}</div>}
            {test.ok && test.missingTeams?.length > 0 && <div className="muted">Groups and Teams backups also need: {test.missingTeams.join(', ')}</div>}
            {test.ok && test.readOnly && <div className="muted">Read-only app: backups and export to files work. Restoring into the tenant stays off.</div>}
          </div>
        )}

        <details>
          <summary className="muted">Required Microsoft Graph application permissions</summary>
          <div className="small muted stack">
            <div><strong>Backups and export (read-only is enough):</strong> {perms?.required.join(', ')}</div>
            <div><strong>Also for Groups and Teams:</strong> {perms?.teams.join(', ')}</div>
            <div><strong>Only to restore into the tenant (optional):</strong> {perms?.restore.join(', ')}</div>
            <div>Grant admin consent after adding them.</div>
          </div>
        </details>

        <div className="row end">
          <button
            disabled={busy}
            onClick={() => run(async () => setTest(await post('/tenants/test', { ...f, id: tenant?.id || 0 })))}
          >
            Test sign-in
          </button>
          <button
            className="primary"
            disabled={busy}
            onClick={() =>
              run(() => (tenant ? put(`/tenants/${tenant.id}`, f) : post('/tenants', f)), 'Tenant saved').then((ok) => ok && onSaved())
            }
          >
            Save
          </button>
        </div>
      </div>
    </Modal>
  )
}

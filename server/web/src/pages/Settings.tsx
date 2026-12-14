import { Fragment, useEffect, useState } from 'react'
import QRCode from 'qrcode'
import { del, download, get, post, put, bytes, when, type Resource, type Tenant, type TestMode, type User } from '../api'
import { Card, Empty, ErrorBox, Field, Link, Modal, Page, can, useAction, useLoad, useMe, usePath } from '../ui'

interface SettingsView {
  general: Record<string, string>
  testMode: TestMode
  server: { listen: string; tlsMode: string; tlsCert: string; tlsKey: string; pending: boolean }
  bundlePasswordSet: boolean
  healthTokenHint: string
  paused: boolean
  restoredFrom: string
  installId: string
  version: string
  paths: Record<string, string>
}

const tabs = [
  ['general', 'General'],
  ['testmode', 'Test mode'],
  ['backup', 'Config backup'],
  ['server', 'Server'],
  ['users', 'Users'],
  ['account', 'My account'],
  ['changes', 'Change log'],
] as const

export function Settings() {
  const { user } = useMe()
  const path = usePath()
  const tab = path.split('?')[0].split('/')[2] || 'general'
  const { data, error, reload } = useLoad(() => get<SettingsView>('/settings'))
  const admin = can(user, 'admin')

  return (
    <Page title="Settings">
      <div className="tabs">
        {tabs
          .filter(([k]) => admin || k === 'account' || k === 'changes')
          .map(([k, label]) => (
            <Link key={k} to={`/settings/${k}`} className={tab === k ? 'active' : ''}>
              {label}
            </Link>
          ))}
      </div>
      <ErrorBox error={error} />
      {data && tab === 'general' && <General s={data} reload={reload} />}
      {data && tab === 'testmode' && <TestModeTab s={data} reload={reload} />}
      {data && tab === 'backup' && <ConfigBackup s={data} reload={reload} />}
      {data && tab === 'server' && <ServerTab s={data} reload={reload} />}
      {tab === 'users' && <Users />}
      {tab === 'account' && <Account />}
      {tab === 'changes' && <Changes />}
    </Page>
  )
}

const generalFields: { key: string; label: string; hint: string }[] = [
  { key: 'jobs.concurrency_per_repo', label: 'Backups at once per repository', hint: '1 to 4. More is faster but uses more memory and Graph quota.' },
  { key: 'engine.fetch_parallelism', label: 'Fetch parallelism', hint: 'Passed to the engine as --fetch-parallelism. Leave empty for the default; lower it if Microsoft throttles you.' },
  { key: 'logs.retention_days', label: 'Keep job logs for (days)', hint: 'Pinned logs are kept forever.' },
  { key: 'exports.retention_days', label: 'Keep downloads (exports) on the server for (days)', hint: '' },
  { key: 'schedule.maintenance', label: 'Repository maintenance schedule', hint: 'Cron, or off. Frees space from deleted backups.' },
  { key: 'schedule.discovery', label: 'Discovery schedule', hint: 'Finds new users, sites and Teams.' },
  { key: 'schedule.bundle', label: 'Nightly config backup schedule', hint: 'Cron, or off.' },
  { key: 'bundle.keep_local', label: 'Config backups to keep on this server', hint: '' },
  { key: 'bundle.keep_s3', label: 'Config backups to keep in S3', hint: '' },
  { key: 'secret.warn_days', label: 'Warn before the app secret expires (days)', hint: '' },
]

function General({ s, reload }: { s: SettingsView; reload: () => void }) {
  const [f, setF] = useState(s.general)
  const [token, setToken] = useState('')
  const { busy, run } = useAction()
  const changed = Object.keys(f).filter((k) => f[k] !== s.general[k])

  return (
    <>
      <Card title="Jobs and schedules">
        <div className="stack">
          {generalFields.map((g) => (
            <Field key={g.key} label={g.label} hint={g.hint}>
              <input value={f[g.key] ?? ''} onChange={(e) => setF({ ...f, [g.key]: e.target.value })} />
            </Field>
          ))}
          <div className="row end">
            <button
              className="primary"
              disabled={busy || changed.length === 0}
              onClick={() => run(() => put('/settings/general', Object.fromEntries(changed.map((k) => [k, f[k]]))), 'Saved').then(reload)}
            >
              Save changes
            </button>
          </div>
        </div>
      </Card>
      <Card title="Monitoring">
        <p className="muted">
          Point Uptime Kuma, your RMM or any HTTP monitor at <code>/api/v1/health/summary</code> with the header{' '}
          <code>Authorization: Bearer &lt;token&gt;</code>. It returns 200 for green or yellow and 503 for red.
        </p>
        <p>
          Current token: <code>{s.healthTokenHint || 'none'}</code>
        </p>
        {token && (
          <div className="ok-box">
            New token (shown once): <code>{token}</code>
          </div>
        )}
        <button
          disabled={busy}
          onClick={() =>
            run(async () => {
              const r = await put('/settings/general', { 'health.token': 'rotate' })
              setToken(r.healthToken)
              reload()
            })
          }
        >
          {s.healthTokenHint ? 'Rotate token' : 'Create token'}
        </button>
      </Card>
    </>
  )
}

function TestModeTab({ s, reload }: { s: SettingsView; reload: () => void }) {
  const [tm, setTm] = useState<TestMode>({ ...s.testMode, allowlist: s.testMode.allowlist || [], restoreTargets: s.testMode.restoreTargets || [] })
  const { data: tenants } = useLoad(() => get<Tenant[]>('/tenants'))
  const [all, setAll] = useState<Resource[]>([])
  const { busy, run } = useAction()

  useEffect(() => {
    if (!tenants) return
    Promise.all(tenants.map((t) => get<Resource[]>(`/tenants/${t.id}/resources`))).then((x) => setAll(x.flat()))
  }, [tenants])

  const picker = (ids: number[], set: (v: number[]) => void) => (
    <div className="picker-list">
      {all.length === 0 && <div className="muted small">No resources discovered yet.</div>}
      {all.map((r) => (
        <label key={r.id} className="check">
          <input type="checkbox" checked={ids.includes(r.id)} onChange={(e) => set(e.target.checked ? [...ids, r.id] : ids.filter((x) => x !== r.id))} />
          {r.name} <span className="muted small">{r.kind} · {r.email || r.url}</span>
        </label>
      ))}
    </div>
  )

  return (
    <Card title="Test mode">
      <div className="stack">
        <p className="muted">
          Guardrails for testing against a production tenant. While on: backups only run for the resources you allow, policies set to
          "everyone" are refused, restores only go to the restore targets below (always into a new folder), and no backup starts during
          the blackout window, so tests never overlap the old server's jobs.
        </p>
        <label className="check">
          <input type="checkbox" checked={tm.enabled} onChange={(e) => setTm({ ...tm, enabled: e.target.checked })} /> Test mode on
        </label>
        <Field label="Blackout window" hint="HH:MM-HH:MM in server time, for example 22:00-04:00. Leave empty for none.">
          <input value={tm.blackout} onChange={(e) => setTm({ ...tm, blackout: e.target.value })} />
        </Field>
        <span className="label">Resources that may be backed up ({tm.allowlist.length})</span>
        {picker(tm.allowlist, (v) => setTm({ ...tm, allowlist: v }))}
        <span className="label">Restore targets ({tm.restoreTargets.length})</span>
        {picker(tm.restoreTargets, (v) => setTm({ ...tm, restoreTargets: v }))}
        <div className="row end">
          <button className="primary" disabled={busy} onClick={() => run(() => put('/settings/testmode', tm), 'Test mode saved').then(reload)}>
            Save
          </button>
        </div>
      </div>
    </Card>
  )
}

interface BundleList {
  bundles: { name: string; where: string; size: number; modified: string }[] | null
  lastLocal: string
  lastS3: string
  lastError: string
  passwordSet: boolean
  s3Error?: string
}

function ConfigBackup({ s, reload }: { s: SettingsView; reload: () => void }) {
  const { data, reload: reloadList } = useLoad(() => get<BundleList>('/config/bundles'))
  const [pw, setPw] = useState('')
  const [pw2, setPw2] = useState('')
  const { busy, run } = useAction()

  return (
    <>
      <Card title="Config backup password">
        <div className="stack">
          <p className="muted">
            Config backups hold everything needed to rebuild this server on a new VM: settings, tenants, repositories and their secrets,
            all encrypted with this password. Keep it in your password manager. Without it a config backup can't be opened.
          </p>
          <p>{s.bundlePasswordSet ? 'A password is set.' : <strong className="warn">No password set yet: nightly config backups are off.</strong>}</p>
          <div className="row">
            <Field label="New password"><input type="password" value={pw} onChange={(e) => setPw(e.target.value)} autoComplete="new-password" /></Field>
            <Field label="Again"><input type="password" value={pw2} onChange={(e) => setPw2(e.target.value)} autoComplete="new-password" /></Field>
          </div>
          <div className="row end">
            <button
              className="primary"
              disabled={busy || pw.length < 12 || pw !== pw2}
              onClick={() => run(() => put('/config/bundle-password', { password: pw }), 'Password saved').then(() => (setPw(''), setPw2(''), reload()))}
            >
              Save password
            </button>
          </div>
        </div>
      </Card>
      <Card
        title="Config backups"
        actions={
          <>
            <button disabled={busy || !s.bundlePasswordSet} onClick={() => run(() => download('POST', '/config/bundle', {}), 'Downloaded')}>
              Download now
            </button>
            <button disabled={busy || !s.bundlePasswordSet} onClick={() => run(() => post('/config/bundle/s3'), 'Uploaded to S3').then(reloadList)}>
              Upload to S3 now
            </button>
          </>
        }
      >
        {data && (
          <>
            <p className="muted small">
              Last saved locally {when(data.lastLocal) || 'never'} · last uploaded to S3 {when(data.lastS3) || 'never'}
            </p>
            {data.lastError && <div className="error-box">Last upload failed: {data.lastError}</div>}
            {data.s3Error && <p className="muted small">S3: {data.s3Error}</p>}
            {data.bundles?.length ? (
              <table>
                <thead>
                  <tr><th>File</th><th>Where</th><th>Size</th><th>Saved</th></tr>
                </thead>
                <tbody>
                  {data.bundles.map((b) => (
                    <tr key={b.where + b.name}><td><code className="small">{b.name}</code></td><td>{b.where}</td><td>{bytes(b.size)}</td><td>{when(b.modified)}</td></tr>
                  ))}
                </tbody>
              </table>
            ) : (
              <Empty>No config backups yet.</Empty>
            )}
            <p className="muted small">
              To move to a new VM: run the installer there with <code>--restore FILE</code> (or <code>--restore-from-s3</code>), sign in,
              review, and click Enable.
            </p>
          </>
        )}
      </Card>
    </>
  )
}

function ServerTab({ s, reload }: { s: SettingsView; reload: () => void }) {
  const [f, setF] = useState(s.server)
  const { busy, run } = useAction()

  return (
    <>
      <Card title="Web server">
        <div className="stack">
          <p className="muted">These take effect after a restart. Saving writes them to the server's environment file.</p>
          {s.server.pending && <div className="warn-box">Saved changes are waiting for a restart.</div>}
          <Field label="Listen address" hint=":8443 listens on every interface.">
            <input value={f.listen} onChange={(e) => setF({ ...f, listen: e.target.value })} />
          </Field>
          <Field label="HTTPS">
            <select value={f.tlsMode} onChange={(e) => setF({ ...f, tlsMode: e.target.value })}>
              <option value="self-signed">Self-signed certificate (default)</option>
              <option value="files">My own certificate files</option>
              <option value="off">Off (only behind a reverse proxy)</option>
            </select>
          </Field>
          {f.tlsMode === 'files' && (
            <div className="row">
              <Field label="Certificate file"><input value={f.tlsCert} onChange={(e) => setF({ ...f, tlsCert: e.target.value })} /></Field>
              <Field label="Key file"><input value={f.tlsKey} onChange={(e) => setF({ ...f, tlsKey: e.target.value })} /></Field>
            </div>
          )}
          <div className="row end">
            <button disabled={busy} onClick={() => run(() => put('/settings/server', f), 'Saved. Apply and restart to use it.').then(reload)}>Save</button>
            <button
              className="primary"
              disabled={busy}
              onClick={() =>
                run(async () => {
                  await post('/settings/server/apply')
                  setTimeout(() => window.location.reload(), 6000)
                }, 'Restarting… the page reloads in a few seconds')
              }
            >
              Apply and restart
            </button>
          </div>
        </div>
      </Card>
      <Card title="About this server">
        <dl className="grid2">
          <dt>Version</dt><dd>{s.version}</dd>
          <dt>Install ID</dt><dd><code>{s.installId}</code></dd>
          {Object.entries(s.paths).map(([k, v]) => (
            <Fragment key={k}><dt>{k}</dt><dd><code>{v}</code></dd></Fragment>
          ))}
        </dl>
        <button onClick={() => download('GET', '/diagnostics')}>Download diagnostics zip</button>
        <p className="muted small">The diagnostics zip has versions, settings, recent jobs and logs with secrets removed. Attach it to bug reports.</p>
      </Card>
    </>
  )
}

function Users() {
  const { user } = useMe()
  const { data, error, reload } = useLoad(() => get<User[]>('/users'))
  const [adding, setAdding] = useState(false)
  const { busy, run } = useAction()
  return (
    <Card title="Users" actions={<button className="primary" onClick={() => setAdding(true)}>Add user</button>}>
      <ErrorBox error={error} />
      <p className="muted small">Viewers can look. Operators can also run jobs and discovery. Admins can change settings and secrets, and must use an authenticator app.</p>
      <table>
        <thead><tr><th>Username</th><th>Role</th><th>Created</th><th></th></tr></thead>
        <tbody>
          {data?.map((u) => (
            <tr key={u.id}>
              <td>{u.username}</td><td>{u.role}</td><td>{when(u.createdAt)}</td>
              <td>{u.id !== user?.id && <button className="ghost danger-text small" disabled={busy} onClick={() => run(() => del(`/users/${u.id}`), 'User removed').then(reload)}>Remove</button>}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {adding && <AddUser onClose={() => setAdding(false)} onSaved={() => (setAdding(false), reload())} />}
    </Card>
  )
}

function AddUser({ onClose, onSaved }: { onClose: () => void; onSaved: () => void }) {
  const [f, setF] = useState({ username: '', password: '', role: 'operator' })
  const [enroll, setEnroll] = useState<{ totpSecret: string; totpUrl: string } | null>(null)
  const [qr, setQr] = useState('')
  const [code, setCode] = useState('')
  const { busy, run } = useAction()
  useEffect(() => {
    if (enroll) QRCode.toDataURL(enroll.totpUrl, { margin: 1, width: 180 }).then(setQr)
  }, [enroll])

  return (
    <Modal title="Add user" onClose={onClose}>
      <div className="stack">
        <Field label="Username"><input value={f.username} onChange={(e) => setF({ ...f, username: e.target.value })} disabled={!!enroll} /></Field>
        <Field label="Password" hint="At least 12 characters."><input type="password" value={f.password} onChange={(e) => setF({ ...f, password: e.target.value })} disabled={!!enroll} /></Field>
        <Field label="Role">
          <select value={f.role} onChange={(e) => setF({ ...f, role: e.target.value })} disabled={!!enroll}>
            <option value="viewer">Viewer</option>
            <option value="operator">Operator</option>
            <option value="admin">Admin</option>
          </select>
        </Field>
        {enroll && (
          <>
            <p>Have the new admin scan this with their authenticator app, then enter a code.</p>
            {qr && <img src={qr} alt="QR code" width={180} height={180} />}
            <Field label="Code"><input value={code} onChange={(e) => setCode(e.target.value)} /></Field>
          </>
        )}
        <div className="row end">
          <button
            className="primary"
            disabled={busy}
            onClick={() =>
              run(async () => {
                const r = await post('/users', enroll ? { ...f, totpSecret: enroll.totpSecret, totpCode: code } : f)
                if (r.enroll) setEnroll(r)
                else onSaved()
              })
            }
          >
            {enroll ? 'Create user' : 'Continue'}
          </button>
        </div>
      </div>
    </Modal>
  )
}

function Account() {
  const [f, setF] = useState({ current: '', new: '', again: '' })
  const { busy, run } = useAction()
  return (
    <Card title="Change my password">
      <div className="stack">
        <Field label="Current password"><input type="password" value={f.current} onChange={(e) => setF({ ...f, current: e.target.value })} /></Field>
        <Field label="New password"><input type="password" value={f.new} onChange={(e) => setF({ ...f, new: e.target.value })} /></Field>
        <Field label="New password again"><input type="password" value={f.again} onChange={(e) => setF({ ...f, again: e.target.value })} /></Field>
        <div className="row end">
          <button
            className="primary"
            disabled={busy || f.new.length < 12 || f.new !== f.again}
            onClick={() => run(() => post('/auth/password', { current: f.current, new: f.new }), 'Password changed').then(() => setF({ current: '', new: '', again: '' }))}
          >
            Change password
          </button>
        </div>
      </div>
    </Card>
  )
}

function Changes() {
  const { data, error } = useLoad(() => get<{ at: string; who: string; what: string }[]>('/settings/changes'))
  return (
    <Card title="Change log">
      <ErrorBox error={error} />
      {data?.length ? (
        <table>
          <thead><tr><th>When</th><th>Who</th><th>What</th></tr></thead>
          <tbody>
            {data.map((c, i) => <tr key={i}><td className="nowrap">{when(c.at)}</td><td>{c.who}</td><td>{c.what}</td></tr>)}
          </tbody>
        </table>
      ) : (
        <Empty>No changes recorded yet.</Empty>
      )}
    </Card>
  )
}
